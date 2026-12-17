package loading

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/model"

	"go.starlark.net/lib/json"
	"go.starlark.net/lib/math"
	"go.starlark.net/lib/time"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// StarlarkLoader implements the Loader interface for Starlark files.
type StarlarkLoader struct{}

func (sl StarlarkLoader) Matches(fileName string) bool {
	return fileName == "BUILD.star" || fileName == "BUILD.bzl"
}

// starlarkPackageCollector holds the collected targets, aliases, resources, and environments.
type starlarkPackageCollector struct {
	dependencyResolvers []*DependencyResolverDTO
	targets             []*TargetDTO
	aliases             []*AliasDTO
	resources           []*ResourceDTO
	environments        []*EnvironmentDTO
	defaultPlatforms    []string

	defaultVisibility     []string
	forbiddenDependencies []string
}

// moduleLoadContext tracks loaded modules and in-progress loads for cycle detection.
type moduleLoadContext struct {
	// cache stores already-loaded modules
	cache map[string]starlark.StringDict
	// loading tracks modules currently being loaded to detect cycles
	loading map[string]bool
}

// Load reads the file at the specified filePath and evaluates it as Starlark code.
func (sl StarlarkLoader) Load(ctx context.Context, filePath string) (PackageDTO, bool, error) {
	collector := &starlarkPackageCollector{
		targets:      make([]*TargetDTO, 0),
		aliases:      make([]*AliasDTO, 0),
		resources:    make([]*ResourceDTO, 0),
		environments: make([]*EnvironmentDTO, 0),
	}

	// Create module load context for caching and cycle detection
	loadContext := &moduleLoadContext{
		cache:   make(map[string]starlark.StringDict),
		loading: make(map[string]bool),
	}

	// Create predeclared functions and values
	predeclared := starlark.StringDict{
		"target":              starlark.NewBuiltin("target", collector.targetBuiltin),
		"alias":               starlark.NewBuiltin("alias", collector.aliasBuiltin),
		"resource":            starlark.NewBuiltin("resource", collector.resourceBuiltin),
		"dependency_resolver": starlark.NewBuiltin("dependency_resolver", collector.dependencyResolverBuiltin),
		"environment":         starlark.NewBuiltin("environment", collector.environmentBuiltin),
		"package":             starlark.NewBuiltin("package", collector.packageBuiltin),
		"json":                json.Module,
		"math":                math.Module,
		"time":                time.Module,
	}
	addLoaderEnvToStarlark(predeclared)
	for key, value := range config.Global.EnvironmentVariables {
		predeclared[key] = starlark.String(value)
	}

	thread := &starlark.Thread{
		Name: filePath,
		Load: func(thread *starlark.Thread, module string) (starlark.StringDict, error) {
			return sl.loadModule(thread, module, filePath, collector, loadContext)
		},
	}

	// Execute the Starlark file
	_, err := starlark.ExecFileOptions(&syntax.FileOptions{}, thread, filePath, nil, predeclared)
	if err != nil {
		return PackageDTO{}, false, fmt.Errorf("failed to evaluate Starlark file %s: %w", filePath, err)
	}

	packageDTO := PackageDTO{
		Targets:               collector.targets,
		Aliases:               collector.aliases,
		Resources:             collector.resources,
		DependencyResolvers:   collector.dependencyResolvers,
		Environments:          collector.environments,
		DefaultPlatforms:      collector.defaultPlatforms,
		DefaultVisibility:     collector.defaultVisibility,
		ForbiddenDependencies: collector.forbiddenDependencies,
	}

	return packageDTO, true, nil
}

// loadModule implements the load() function for importing other Starlark files
// with caching and cycle detection.
func (sl StarlarkLoader) loadModule(thread *starlark.Thread, module string, currentFile string, collector *starlarkPackageCollector, loadContext *moduleLoadContext) (starlark.StringDict, error) {
	// Resolve module path relative to workspace root or current file
	var modulePath string

	if len(module) > 2 && module[:2] == "//" {
		// Absolute path from workspace root
		relativePath := module[2:]
		modulePath = filepath.Join(config.Global.WorkspaceRoot, relativePath)
	} else {
		// Relative path from current file
		currentDirectory := filepath.Dir(currentFile)
		modulePath = filepath.Join(currentDirectory, module)
	}

	// Clean the path to normalize it for cache lookups
	modulePath = filepath.Clean(modulePath)

	// Check cache first - if already loaded, return cached result
	if cached, ok := loadContext.cache[modulePath]; ok {
		return cached, nil
	}

	// Check if currently being loaded - this indicates a cycle
	if loadContext.loading[modulePath] {
		return nil, fmt.Errorf("cycle detected: module %s is already being loaded", module)
	}

	// Check if file exists
	if _, err := os.Stat(modulePath); os.IsNotExist(err) {
		return nil, fmt.Errorf("module not found: %s (resolved to %s)", module, modulePath)
	}

	// Mark as currently loading to detect cycles
	loadContext.loading[modulePath] = true
	defer func() {
		// Remove from loading set when done
		delete(loadContext.loading, modulePath)
	}()

	// Create predeclared functions for the loaded module
	predeclared := starlark.StringDict{
		"target":              starlark.NewBuiltin("target", collector.targetBuiltin),
		"alias":               starlark.NewBuiltin("alias", collector.aliasBuiltin),
		"resource":            starlark.NewBuiltin("resource", collector.resourceBuiltin),
		"dependency_resolver": starlark.NewBuiltin("dependency_resolver", collector.dependencyResolverBuiltin),
		"environment":         starlark.NewBuiltin("environment", collector.environmentBuiltin),
		"package":             starlark.NewBuiltin("package", collector.packageBuiltin),
		"json":                json.Module,
		"math":                math.Module,
		"time":                time.Module,
	}
	addLoaderEnvToStarlark(predeclared)
	for key, value := range config.Global.EnvironmentVariables {
		predeclared[key] = starlark.String(value)
	}

	// Create a new thread for the module with the same load function
	moduleThread := &starlark.Thread{
		Name: modulePath,
		Load: func(threadInner *starlark.Thread, moduleInner string) (starlark.StringDict, error) {
			return sl.loadModule(threadInner, moduleInner, modulePath, collector, loadContext)
		},
	}

	// Execute the module
	globals, err := starlark.ExecFileOptions(&syntax.FileOptions{}, moduleThread, modulePath, nil, predeclared)
	if err != nil {
		return nil, fmt.Errorf("failed to load module %s: %w", module, err)
	}

	// Cache the result before returning
	loadContext.cache[modulePath] = globals

	return globals, nil
}

// targetBuiltin implements the target() function in Starlark.
func (c *starlarkPackageCollector) targetBuiltin(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var command string
	var dependencyResolvers *starlark.List
	var dependencies *starlark.List
	var inputs *starlark.List
	var excludeInputs *starlark.List
	var outputs *starlark.List
	var binOutput string
	var binaryRequiresPush bool
	var outputChecks *starlark.List
	var tags *starlark.List
	var fingerprint *starlark.Dict
	var platforms *starlark.List
	var envVars *starlark.Dict
	var timeout string
	var concurrencyGroup string
	var ociPush *starlark.Dict
	var visibility *starlark.List

	// Parse keyword arguments
	if err := starlark.UnpackArgs("target", args, kwargs,
		"name", &name,
		"command?", &command,
		"dependency_resolvers?", &dependencyResolvers,
		"dependencies?", &dependencies,
		"inputs?", &inputs,
		"exclude_inputs?", &excludeInputs,
		"outputs?", &outputs,
		"bin_output?", &binOutput,
		"binary_requires_push?", &binaryRequiresPush,
		"output_checks?", &outputChecks,
		"tags?", &tags,
		"fingerprint?", &fingerprint,
		"platforms?", &platforms,
		"environment_variables?", &envVars,
		"timeout?", &timeout,
		"concurrency_group?", &concurrencyGroup,
		"oci_push?", &ociPush,
		"visibility?", &visibility,
	); err != nil {
		return nil, err
	}

	target := &TargetDTO{
		Name:               name,
		Command:            command,
		BinOutput:          binOutput,
		BinaryRequiresPush: binaryRequiresPush,
		Timeout:            timeout,
		ConcurrencyGroup:   concurrencyGroup,
	}

	stringListArguments := []struct {
		argumentName string
		list         *starlark.List
		destination  *[]string
	}{
		{"dependency_resolvers", dependencyResolvers, &target.DependencyResolvers},
		{"dependencies", dependencies, &target.Dependencies},
		{"inputs", inputs, &target.Inputs},
		{"exclude_inputs", excludeInputs, &target.ExcludeInputs},
		{"outputs", outputs, &target.Outputs},
		{"tags", tags, &target.Tags},
		{"platforms", platforms, &target.Platforms},
		{"visibility", visibility, &target.Visibility},
	}
	for _, argument := range stringListArguments {
		if argument.list == nil {
			continue
		}
		values, err := starlarkListToStringSlice(argument.list)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", argument.argumentName, err)
		}
		*argument.destination = values
	}

	if outputChecks != nil {
		checks, err := starlarkListToOutputChecks(outputChecks)
		if err != nil {
			return nil, fmt.Errorf("output_checks: %w", err)
		}
		target.OutputChecks = checks
	}

	if fingerprint != nil {
		fp, err := starlarkDictToStringMap(fingerprint)
		if err != nil {
			return nil, fmt.Errorf("fingerprint: %w", err)
		}
		target.Fingerprint = fp
	}

	if envVars != nil {
		ev, err := starlarkDictToStringMap(envVars)
		if err != nil {
			return nil, fmt.Errorf("environment_variables: %w", err)
		}
		target.EnvironmentVariables = ev
	}

	if ociPush != nil {
		push, err := starlarkDictToOciPush(ociPush)
		if err != nil {
			return nil, fmt.Errorf("oci_push: %w", err)
		}
		target.OciPush = push
	}

	c.targets = append(c.targets, target)
	return starlark.None, nil
}

// aliasBuiltin implements the alias() function in Starlark.
func (c *starlarkPackageCollector) aliasBuiltin(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var actual string

	if err := starlark.UnpackArgs("alias", args, kwargs,
		"name", &name,
		"actual", &actual,
	); err != nil {
		return nil, err
	}

	alias := &AliasDTO{
		Name:   name,
		Actual: actual,
	}

	c.aliases = append(c.aliases, alias)
	return starlark.None, nil
}

// resourceBuiltin implements the resource() function in Starlark.
func (c *starlarkPackageCollector) resourceBuiltin(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var up string
	var down string
	var ready string
	var timeout string
	var exports *starlark.Dict
	var dependencies *starlark.List

	if err := starlark.UnpackArgs("resource", args, kwargs,
		"name", &name,
		"up", &up,
		"down?", &down,
		"ready?", &ready,
		"timeout?", &timeout,
		"exports?", &exports,
		"dependencies?", &dependencies,
	); err != nil {
		return nil, err
	}

	resource := &ResourceDTO{
		Name:    name,
		Up:      up,
		Down:    down,
		Ready:   ready,
		Timeout: timeout,
	}

	if exports != nil {
		exportMap, err := starlarkDictToStringMap(exports)
		if err != nil {
			return nil, fmt.Errorf("exports: %w", err)
		}
		resource.Exports = exportMap
	}

	if dependencies != nil {
		deps, err := starlarkListToStringSlice(dependencies)
		if err != nil {
			return nil, fmt.Errorf("dependencies: %w", err)
		}
		resource.Dependencies = deps
	}

	c.resources = append(c.resources, resource)
	return starlark.None, nil
}

// environmentBuiltin implements the environment() function in Starlark.
func (c *starlarkPackageCollector) environmentBuiltin(thread *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var envType string
	var dependencies *starlark.List
	var ociImage string

	if err := starlark.UnpackArgs("environment", args, kwargs,
		"name", &name,
		"type", &envType,
		"dependencies?", &dependencies,
		"oci_image?", &ociImage,
	); err != nil {
		return nil, err
	}

	env := &EnvironmentDTO{
		Name:     name,
		Type:     envType,
		OCIImage: ociImage,
	}

	// Convert dependencies
	if dependencies != nil {
		deps, err := starlarkListToStringSlice(dependencies)
		if err != nil {
			return nil, fmt.Errorf("dependencies: %w", err)
		}
		env.Dependencies = deps
	}

	c.environments = append(c.environments, env)
	return starlark.None, nil
}

// Helper functions to convert Starlark types to Go types

func platformTagsStarlarkList() *starlark.List {
	values := make([]starlark.Value, 0, len(config.Global.PlatformTags))
	for _, tag := range config.Global.PlatformTags {
		values = append(values, starlark.String(tag))
	}
	list := starlark.NewList(values)
	list.Freeze()
	return list
}

func starlarkListToStringSlice(list *starlark.List) ([]string, error) {
	result := make([]string, 0, list.Len())
	iter := list.Iterate()
	defer iter.Done()
	var val starlark.Value
	for iter.Next(&val) {
		str, ok := val.(starlark.String)
		if !ok {
			return nil, fmt.Errorf("expected string, got %s", val.Type()) //nolint:nilaway // Iterate assigns val before Next reports true.
		}
		result = append(result, string(str))
	}
	return result, nil
}

// starlarkDictToOciPush converts an oci_push dict where each value is either
// a single destination string or a list of strings. The DTO normalises
// scalars to a single-element list so downstream code only deals with []string.
func starlarkDictToOciPush(dict *starlark.Dict) (map[string]ociPushDestinations, error) {
	result := make(map[string]ociPushDestinations, dict.Len())
	for _, item := range dict.Items() {
		key, ok := item[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("oci_push key must be string, got %s", item[0].Type())
		}
		switch v := item[1].(type) {
		case starlark.String:
			result[string(key)] = ociPushDestinations{string(v)}
		case *starlark.List:
			dst, err := starlarkListToStringSlice(v)
			if err != nil {
				return nil, fmt.Errorf("oci_push[%q]: %w", string(key), err)
			}
			result[string(key)] = dst
		default:
			return nil, fmt.Errorf("oci_push[%q] must be string or list of strings, got %s", string(key), v.Type())
		}
	}
	return result, nil
}

func starlarkDictToStringMap(dict *starlark.Dict) (map[string]string, error) {
	result := make(map[string]string)
	for _, item := range dict.Items() {
		key, ok := item[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("dict key must be string, got %s", item[0].Type())
		}
		val, ok := item[1].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("dict value must be string, got %s", item[1].Type())
		}
		result[string(key)] = string(val)
	}
	return result, nil
}

func starlarkListToOutputChecks(list *starlark.List) ([]model.OutputCheck, error) {
	result := make([]model.OutputCheck, 0, list.Len())
	iter := list.Iterate()
	defer iter.Done()
	var val starlark.Value
	for iter.Next(&val) {
		// Output checks can be dicts or structs
		var command, expectedOutput string

		if dict, ok := val.(*starlark.Dict); ok {
			// Handle dict format
			cmdVal, found, err := dict.Get(starlark.String("command"))
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("output_check missing 'command' field")
			}
			cmdStr, ok := cmdVal.(starlark.String)
			if !ok {
				return nil, fmt.Errorf("output_check 'command' must be string")
			}
			command = string(cmdStr)

			expVal, found, _ := dict.Get(starlark.String("expected_output"))
			if found {
				if expStr, ok := expVal.(starlark.String); ok {
					expectedOutput = string(expStr)
				}
			}
		} else if structVal, ok := val.(*starlarkstruct.Struct); ok {
			// Handle struct format
			cmdVal, err := structVal.Attr("command")
			if err != nil {
				return nil, fmt.Errorf("output_check missing 'command' field")
			}
			cmdStr, ok := cmdVal.(starlark.String)
			if !ok {
				return nil, fmt.Errorf("output_check 'command' must be string")
			}
			command = string(cmdStr)

			expVal, err := structVal.Attr("expected_output")
			if err == nil {
				if expStr, ok := expVal.(starlark.String); ok {
					expectedOutput = string(expStr)
				}
			}
		} else {
			return nil, fmt.Errorf("output_check must be dict or struct, got %s", val.Type()) //nolint:nilaway // Iterate assigns val before Next reports true.
		}

		result = append(result, model.OutputCheck{
			Command:        command,
			ExpectedOutput: expectedOutput,
		})
	}
	return result, nil
}

// resolvedEnvironmentVariablesFilePath returns the absolute path to the
// configured environment variables file. If EnvironmentVariablesFile is empty,
// it returns an empty string. Relative paths are resolved against WorkspaceRoot.
func resolvedEnvironmentVariablesFilePath() string {
	environmentVariablesFilePath := config.Global.EnvironmentVariablesFile
	if environmentVariablesFilePath == "" {
		return ""
	}
	if !filepath.IsAbs(environmentVariablesFilePath) {
		environmentVariablesFilePath = filepath.Join(config.Global.WorkspaceRoot, environmentVariablesFilePath)
	}
	return filepath.ToSlash(filepath.Clean(environmentVariablesFilePath))
}

func (collector *starlarkPackageCollector) dependencyResolverBuiltin(thread *starlark.Thread, function *starlark.Builtin, arguments starlark.Tuple, keywordArguments []starlark.Tuple) (starlark.Value, error) {
	resolver := &DependencyResolverDTO{}
	var inputs *starlark.List
	var excludeInputs *starlark.List
	if parseError := starlark.UnpackArgs("dependency_resolver", arguments, keywordArguments,
		"name", &resolver.Name, "command", &resolver.Command, "inputs?", &inputs, "exclude_inputs?", &excludeInputs,
		"timeout?", &resolver.Timeout, "generated_target_name?", &resolver.GeneratedTargetName,
	); parseError != nil {
		return nil, parseError
	}
	if inputs != nil {
		resolvedInputs, parseError := starlarkListToStringSlice(inputs)
		if parseError != nil {
			return nil, fmt.Errorf("inputs: %w", parseError)
		}
		resolver.Inputs = resolvedInputs
	}
	if excludeInputs != nil {
		resolvedExcludeInputs, parseError := starlarkListToStringSlice(excludeInputs)
		if parseError != nil {
			return nil, fmt.Errorf("exclude_inputs: %w", parseError)
		}
		resolver.ExcludeInputs = resolvedExcludeInputs
	}
	collector.dependencyResolvers = append(collector.dependencyResolvers, resolver)
	return starlark.None, nil
}

// packageBuiltin implements package(), which sets the package-level defaults like Bazel's.
func (collector *starlarkPackageCollector) packageBuiltin(thread *starlark.Thread, function *starlark.Builtin, arguments starlark.Tuple, keywordArguments []starlark.Tuple) (starlark.Value, error) {
	var defaultVisibility *starlark.List
	var forbiddenDependencies *starlark.List
	if parseError := starlark.UnpackArgs("package", arguments, keywordArguments,
		"default_visibility?", &defaultVisibility, "forbidden_dependencies?", &forbiddenDependencies,
	); parseError != nil {
		return nil, parseError
	}
	if defaultVisibility != nil {
		values, parseError := starlarkListToStringSlice(defaultVisibility)
		if parseError != nil {
			return nil, fmt.Errorf("default_visibility: %w", parseError)
		}
		collector.defaultVisibility = values
	}
	if forbiddenDependencies != nil {
		values, parseError := starlarkListToStringSlice(forbiddenDependencies)
		if parseError != nil {
			return nil, fmt.Errorf("forbidden_dependencies: %w", parseError)
		}
		collector.forbiddenDependencies = values
	}
	return starlark.None, nil
}
