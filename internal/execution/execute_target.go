package execution

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/console"
	"github.com/chrismatix/grog/internal/logs"
	"github.com/chrismatix/grog/internal/model"
	"github.com/chrismatix/grog/internal/shell"
)

//go:embed run_sh.sh.tmpl
var binTemplate string

// templateData is the data expected by the run_sh.sh.tmpl.
type templateData struct {
	BinToolMap              BinToolMap
	OutputIdentifierMap     OutputIdentifierMap
	TransitiveOutputs       []string
	TransitiveTaggedOutputs TransitiveTaggedOutputs
	UserCommand             string
}

// extraArgsKey is the context key for extra command arguments passed via "--"
// on the grog test command line. These are forwarded to the target's shell
// command as positional parameters ($@).
type extraArgsKey struct{}

// WithExtraArgs returns a child context carrying extra command-line arguments
// that will be forwarded to every target command as shell positional parameters.
func WithExtraArgs(ctx context.Context, args []string) context.Context {
	return context.WithValue(ctx, extraArgsKey{}, args)
}

// ExtraArgsFromContext returns the extra command-line arguments stored in ctx,
// or nil if none are set.
func ExtraArgsFromContext(ctx context.Context) []string {
	args, _ := ctx.Value(extraArgsKey{}).([]string)
	return args
}

// BinToolMap Maps target label to tool a binary path.
type BinToolMap map[string]string

// OutputIdentifierMap maps a target label (and its shorthands) to the list of
// output identifiers produced by that dependency. File and directory outputs
// resolve to absolute paths while other output types retain their identifiers.
// The order matches the dependency's output definition order and includes bin
// outputs as the final element if present.
type OutputIdentifierMap map[string][]string

// TransitiveTaggedOutputs maps a tag name to the deduplicated list of output
// identifiers from all transitive ancestors that carry that tag. This enables
// shell commands to query outputs by semantic role (e.g. "find-links") rather
// than by individual target labels.
type TransitiveTaggedOutputs map[string][]string

func executeTarget(
	ctx context.Context,
	target *model.Target,
	binToolPaths BinToolMap,
	outputIdentifiers OutputIdentifierMap,
	transitiveOutputs []string,
	taggedOutputs TransitiveTaggedOutputs,
	resourceEnvironment []string,
	environment *environmentStart,
	streamLogs bool,
) error {
	if target.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, target.Timeout)
		defer cancel()
	}

	cmdOut, err := runTargetCommand(ctx, target, binToolPaths, outputIdentifiers, transitiveOutputs, taggedOutputs, resourceEnvironment, environment, target.Command, streamLogs)

	if err != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timeout after %s", target.Timeout)
			}
			// bubble up cancellation error
			return ctx.Err()
		}

		if exitError, isExitError := errors.AsType[*exec.ExitError](err); isExitError {
			if environment != nil && exitError.ExitCode() == environmentFailureExitCode {
				return fmt.Errorf("environment %s failed (exit code %d): %s",
					environment.environment.Label, environmentFailureExitCode, strings.TrimSpace(string(cmdOut)))
			}
			return &CommandError{
				TargetLabel: target.Label,
				ExitCode:    exitError.ExitCode(),
				Output:      string(cmdOut),
			}
		}
		return fmt.Errorf("target %s failed: %w - output: %s", target.Label, err, string(cmdOut))
	}
	return nil
}

// runTargetCommand runs a single shell command in the context of a target,
// on the host or, when environment is set, through its provider.
func runTargetCommand(
	ctx context.Context,
	target *model.Target,
	binToolPaths BinToolMap,
	outputIdentifiers OutputIdentifierMap,
	transitiveOutputs []string,
	taggedOutputs TransitiveTaggedOutputs,
	resourceEnvironment []string,
	environment *environmentStart,
	command string,
	streamLogs bool,
) ([]byte, error) {
	templatedCommand, err := getCommand(binToolPaths, outputIdentifiers, transitiveOutputs, taggedOutputs, command)
	if err != nil {
		return nil, err
	}

	var shellCommand *exec.Cmd
	var cleanup func()
	if environment != nil {
		argv := append([]string{"sh", "-c", templatedCommand, "sh"}, ExtraArgsFromContext(ctx)...)
		commandEnvironment := append(targetEnvironmentVariables(ctx, target), resourceEnvironment...)
		shellCommand, cleanup, err = environment.execCommand(ctx, target, argv, commandEnvironment)
	} else {
		shellCommand, cleanup, err = shell.NewCommand(ctx, templatedCommand, ExtraArgsFromContext(ctx)...)
		if err == nil {
			shellCommand.Env = append(GetExtendedTargetEnv(ctx, target), resourceEnvironment...)
			shellCommand.Dir = config.GetPathAbsoluteToWorkspaceRoot(target.Label.Package)
		}
	}
	if err != nil {
		return nil, err
	}
	defer cleanup()

	targetLogs := logs.NewTargetLogFile(*target)
	logWriter, err := targetLogs.Open()
	if err != nil {
		return nil, err
	}

	var buffer bytes.Buffer
	var teaWriter *console.TeaWriter

	if program := console.GetTeaProgram(ctx); program != nil {
		toggle := console.GetStreamLogsToggle(ctx)
		if toggle != nil {
			teaWriter = console.NewTeaWriter(program)
			toggleWriter := console.NewStreamToggleWriter(teaWriter, toggle)
			multiOut := io.MultiWriter(logWriter, toggleWriter, &buffer)
			shellCommand.Stdout = multiOut
			shellCommand.Stderr = multiOut
		} else if streamLogs {
			teaWriter = console.NewTeaWriter(program)
			multiOut := io.MultiWriter(logWriter, teaWriter, &buffer)
			shellCommand.Stdout = multiOut
			shellCommand.Stderr = multiOut
		} else {
			multiOut := io.MultiWriter(logWriter, &buffer)
			shellCommand.Stdout = multiOut
			shellCommand.Stderr = multiOut
		}
	} else {
		multiOut := io.MultiWriter(logWriter, &buffer)
		shellCommand.Stdout = multiOut
		shellCommand.Stderr = multiOut
	}

	cmdErr := shellCommand.Run()
	// Emit any buffered partial line now that the stream has closed.
	if teaWriter != nil {
		teaWriter.Flush()
	}
	return buffer.Bytes(), errors.Join(cmdErr, logWriter.Close())
}

func GetExtendedTargetEnv(ctx context.Context, target *model.Target) []string {
	return append(os.Environ(), targetEnvironmentVariables(ctx, target)...)
}

// targetEnvironmentVariables returns the variables grog sets for a target's
// command on top of the host environment.
func targetEnvironmentVariables(ctx context.Context, target *model.Target) []string {
	gitHash, err := config.GetGitHash()
	if err != nil {
		console.GetLogger(ctx).Debugf("failed to get git hash: %v", err)
	}

	var env []string
	for k, v := range config.Global.EnvironmentVariables {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	for k, v := range target.EnvironmentVariables {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	return append(env,
		"GROG_TARGET="+target.Label.String(),
		"GROG_OS="+config.Global.OS,
		"GROG_ARCH="+config.Global.Arch,
		"GROG_PLATFORM="+config.Global.GetPlatform(),
		"GROG_PLATFORM_TAGS="+strings.Join(config.Global.PlatformTags, ","),
		"GROG_PACKAGE="+target.Label.Package,
		"GROG_WORKSPACE_ROOT="+filepath.ToSlash(config.Global.WorkspaceRoot),
		"GROG_GIT_HASH="+gitHash,
	)
}

func getCommand(toolMap BinToolMap, outputMap OutputIdentifierMap, transitiveOutputs []string, taggedOutputs TransitiveTaggedOutputs, command string) (string, error) {
	tmpl, err := template.New("binCommand").Parse(binTemplate)
	if err != nil {
		return "", fmt.Errorf("failed to parse run template: %w", err)
	}

	userCommand := shell.WithDefaultFlags(command)

	data := templateData{
		BinToolMap:              toolMap,
		OutputIdentifierMap:     outputMap,
		TransitiveOutputs:       transitiveOutputs,
		TransitiveTaggedOutputs: taggedOutputs,
		UserCommand:             userCommand,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute bin function template: %w", err)
	}

	return buf.String(), nil
}
