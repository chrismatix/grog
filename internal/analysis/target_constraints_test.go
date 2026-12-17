package analysis

import (
	"os"
	"strings"
	"testing"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/console"
	"github.com/chrismatix/grog/internal/output"

	"github.com/stretchr/testify/assert"

	"github.com/chrismatix/grog/internal/label"
	"github.com/chrismatix/grog/internal/model"

	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func setupWorkspaceRoot(t *testing.T) (string, func()) {
	t.Helper()
	// Create a temporary directory to simulate the workspace root
	workspaceRoot, err := os.MkdirTemp("", "workspace")
	if err != nil {
		t.Fatalf("Failed to create temporary workspace root: %v", err)
	}

	// Set the workspace_root config value
	//viper.Set("workspace_root", workspaceRoot)
	config.Global.WorkspaceRoot = workspaceRoot

	cleanup := func() {
		_ = os.RemoveAll(workspaceRoot)
		viper.Reset()
	}

	return workspaceRoot, cleanup
}

func mustParseOutputs(outputs []string) []model.Output {
	parsedOutputs, err := output.ParseOutputs(outputs)
	if err != nil {
		panic(err)
	}
	return parsedOutputs
}

func TestCheckPathConstraints(t *testing.T) {
	tests := []struct {
		name               string
		targetMap          model.BuildNodeMap
		expectWarningCount int
		expectErrorCount   int
	}{
		{
			name: "valid target without warnings or errors",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:        label.TL("", "target1"),
					Inputs:       []string{"src/file.go"},
					Dependencies: []label.TargetLabel{label.TL("", "dep1")},
					Outputs:      mustParseOutputs([]string{"bin/output1"}),
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   0,
		},
		{
			name: "target without inputs or dependencies does NOT generate warnings",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label: label.TL("", "target1"),
				},
			},
			expectWarningCount: 1,
			expectErrorCount:   0,
		},
		{
			name: "target with only a fingerprint does not generate a warning",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:       label.TL("", "target1"),
					Fingerprint: map[string]string{"version": "1.0.0"},
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   0,
		},
		{
			name: "target inputs include an absolute path",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"/abs/path/file.go"},
					Outputs: mustParseOutputs([]string{"bin/output1"}), // Added output to prevent warning
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   1,
		},
		{
			name: "target inputs escape package path",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"../../outside/package/file.go"},
					Outputs: mustParseOutputs([]string{"bin/output1"}), // Added output to prevent warning
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   1,
		},
		{
			name: "target outputs outside repository",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"src/file.go"},
					Outputs: mustParseOutputs([]string{"/outside/repo/output"}),
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   1,
		},
		{
			name: "target with both warnings and errors",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"/abs/path/file.go", "../../outside/package/file.go"},
					Outputs: mustParseOutputs([]string{"bin/output1"}),
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   2,
		},
		{
			name: "target with outputs that are relative and inside the workspace",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"src/file.go"},
					Outputs: mustParseOutputs([]string{"bin/output1", "bin/output2"}),
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   0,
		},
		{
			name: "target with outputs that tries to escape workspace",
			targetMap: model.BuildNodeMap{
				label.TL("", "target1"): &model.Target{
					Label:   label.TL("", "target1"),
					Inputs:  []string{"src/file.go"},
					Outputs: mustParseOutputs([]string{"../output1"}),
				},
			},
			expectWarningCount: 0,
			expectErrorCount:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup workspace root
			workspaceRoot, cleanup := setupWorkspaceRoot(t)
			defer cleanup()

			// Given
			observedZapCore, observedLogs := observer.New(zap.WarnLevel)
			observedLogger := zap.New(observedZapCore).Sugar()
			logger := console.NewFromSugared(observedLogger, zapcore.WarnLevel)
			// Execute the function under test
			errs := CheckTargetConstraints(logger, tt.targetMap)

			// Check logged warnings count
			if observedLogs.Len() != tt.expectWarningCount {
				t.Errorf("expected %d warnings, got %d", tt.expectWarningCount, observedLogs.Len())
			}

			// Check returned errors count
			errorCount := len(errs)
			if errorCount != tt.expectErrorCount {
				t.Errorf("expected %d errors, got %d %s", tt.expectErrorCount, errorCount, errs)
			}

			// Cleanup
			err := os.RemoveAll(workspaceRoot)
			if err != nil {
				t.Fatalf("could not clear workspace root after test")
			}
		})
	}
}

func TestCheckInputPathsRelative(t *testing.T) {
	tests := []struct {
		name             string
		target           *model.Target
		expectErrorCount int
	}{
		{
			name:             "inputs are relative and inside package",
			target:           &model.Target{Label: label.TL("", "target1"), Inputs: []string{"src/file.go", "src/subdir/file2.go"}},
			expectErrorCount: 0,
		},
		{
			name:             "inputs contain an absolute path",
			target:           &model.Target{Label: label.TL("", "target1"), Inputs: []string{"/absolute/path/to/file.go"}},
			expectErrorCount: 1,
		},
		{
			name:             "inputs try to escape package",
			target:           &model.Target{Label: label.TL("", "target1"), Inputs: []string{"../../outside/package/file.go"}},
			expectErrorCount: 1,
		},
		{
			name:             "mixed valid and invalid inputs",
			target:           &model.Target{Label: label.TL("", "target1"), Inputs: []string{"src/file.go", "/abs/path.go", "../../escape/file.go"}},
			expectErrorCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := checkInputPathsRelative(tt.target)

			errorCount := len(errs)

			if errorCount != tt.expectErrorCount {
				t.Errorf("expected %d errors, got %d", tt.expectErrorCount, errorCount)
			}
		})
	}
}

func TestPathTriesToEscapePackage(t *testing.T) {
	tests := []struct {
		name       string
		relPath    string
		escapesPkg bool
	}{
		{
			name:       "valid relative path",
			relPath:    "src/file.go",
			escapesPkg: false,
		},
		{
			name:       "path trying to escape package",
			relPath:    "../../outside/package/file.go",
			escapesPkg: true,
		},
		{
			name:       "clean relative path with mixed dots",
			relPath:    "./src/../src/file.go",
			escapesPkg: false,
		},
		{
			name:       "edge case - exactly '..'",
			relPath:    "..",
			escapesPkg: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := pathTriesToEscape(tt.relPath)
			if result != tt.escapesPkg {
				t.Errorf("pathTriesToEscape(%s) = %v; want %v", tt.relPath, result, tt.escapesPkg)
			}
		})
	}
}

func TestIsWithinWorkspace(t *testing.T) {
	workspaceRoot := t.TempDir()
	tests := []struct {
		name          string
		workspaceRoot string
		packagePath   string
		relPath       string
		expectWithin  bool
		expectError   bool
	}{
		{
			name:          "within workspace",
			workspaceRoot: workspaceRoot,
			packagePath:   "pkg",
			relPath:       "file.go",
			expectWithin:  true,
			expectError:   false,
		},
		{
			name:          "escaping workspace",
			workspaceRoot: workspaceRoot,
			packagePath:   "pkg",
			relPath:       "../file.go",
			expectWithin:  true,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			within, err := isWithinWorkspace(tt.workspaceRoot, tt.packagePath, tt.relPath)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectWithin, within)
			}
		})
	}
}

func TestCheckTargetConstraintsDependencyRules(t *testing.T) {
	tests := []struct {
		name                    string
		targetMap               model.BuildNodeMap
		expectedErrorSubstrings []string
	}{
		{
			name: "non-test target cannot depend on test target",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:        label.TL("app", "server"),
					Dependencies: []label.TargetLabel{label.TL("tests", "server_test")},
				},
				label.TL("tests", "server_test"): &model.Target{
					Label:   label.TL("tests", "server_test"),
					Command: "echo test",
				},
			},
			expectedErrorSubstrings: []string{"//app:server depends on //tests:server_test which is a test target"},
		},
		{
			name: "non-test target cannot depend on test target via alias",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:        label.TL("app", "server"),
					Dependencies: []label.TargetLabel{label.TL("tests", "server_test_alias")},
				},
				label.TL("tests", "server_test_alias"): &model.Alias{
					Label:  label.TL("tests", "server_test_alias"),
					Actual: label.TL("tests", "server_test"),
				},
				label.TL("tests", "server_test"): &model.Target{
					Label:   label.TL("tests", "server_test"),
					Command: "echo test",
				},
			},
			expectedErrorSubstrings: []string{"//app:server depends on //tests:server_test which is a test target"},
		},
		{
			name: "non-test and non-testonly target cannot depend on testonly target",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:        label.TL("app", "server"),
					Dependencies: []label.TargetLabel{label.TL("test-utils", "fake_db")},
				},
				label.TL("test-utils", "fake_db"): &model.Target{
					Label: label.TL("test-utils", "fake_db"),
					Tags:  []string{model.TagTestOnly},
				},
			},
			expectedErrorSubstrings: []string{"//app:server depends on //test-utils:fake_db which is tagged \"testonly\""},
		},
		{
			name: "non-test and non-testonly target cannot depend on testonly target via alias",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:        label.TL("app", "server"),
					Dependencies: []label.TargetLabel{label.TL("test-utils", "fake_db_alias")},
				},
				label.TL("test-utils", "fake_db_alias"): &model.Alias{
					Label:  label.TL("test-utils", "fake_db_alias"),
					Actual: label.TL("test-utils", "fake_db"),
				},
				label.TL("test-utils", "fake_db"): &model.Target{
					Label: label.TL("test-utils", "fake_db"),
					Tags:  []string{model.TagTestOnly},
				},
			},
			expectedErrorSubstrings: []string{"//app:server depends on //test-utils:fake_db which is tagged \"testonly\""},
		},
		{
			name: "test target can depend on testonly target",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server_test"): &model.Target{
					Label:        label.TL("app", "server_test"),
					Command:      "echo test",
					Dependencies: []label.TargetLabel{label.TL("test-utils", "fake_db")},
				},
				label.TL("test-utils", "fake_db"): &model.Target{
					Label: label.TL("test-utils", "fake_db"),
					Tags:  []string{model.TagTestOnly},
				},
			},
		},
		{
			name: "testonly target can depend on testonly target",
			targetMap: model.BuildNodeMap{
				label.TL("test-utils", "fixtures"): &model.Target{
					Label:        label.TL("test-utils", "fixtures"),
					Dependencies: []label.TargetLabel{label.TL("test-utils", "fake_db")},
					Tags:         []string{model.TagTestOnly},
				},
				label.TL("test-utils", "fake_db"): &model.Target{
					Label: label.TL("test-utils", "fake_db"),
					Tags:  []string{model.TagTestOnly},
				},
			},
		},
		{
			name: "target can run in an environment that depends on a target",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:       label.TL("app", "server"),
					Command:     "make",
					Environment: new(label.TL("envs", "linux")),
				},
				label.TL("envs", "linux"): &model.Environment{
					Label:        label.TL("envs", "linux"),
					Provider:     model.DockerProvider,
					Dependencies: []label.TargetLabel{label.TL("envs", "image")},
				},
				label.TL("envs", "image"): &model.Target{
					Label:   label.TL("envs", "image"),
					Command: "docker build .",
					Inputs:  []string{"Dockerfile"},
				},
			},
		},
		{
			name: "target environment must be an environment",
			targetMap: model.BuildNodeMap{
				label.TL("app", "server"): &model.Target{
					Label:       label.TL("app", "server"),
					Command:     "make",
					Inputs:      []string{"Makefile"},
					Environment: new(label.TL("envs", "image")),
				},
				label.TL("envs", "image"): &model.Target{
					Label:   label.TL("envs", "image"),
					Command: "docker build .",
					Inputs:  []string{"Dockerfile"},
				},
			},
			expectedErrorSubstrings: []string{"target //app:server uses //envs:image as its environment, but it is a target"},
		},
		{
			name: "environment cannot depend on a resource",
			targetMap: model.BuildNodeMap{
				label.TL("envs", "linux"): &model.Environment{
					Label:        label.TL("envs", "linux"),
					Provider:     "./provider.sh",
					Dependencies: []label.TargetLabel{label.TL("envs", "registry")},
				},
				label.TL("envs", "registry"): &model.Resource{
					Label: label.TL("envs", "registry"),
					Up:    "true",
				},
			},
			expectedErrorSubstrings: []string{"environment //envs:linux depends on //envs:registry, but environments may only depend on targets"},
		},
		{
			name: "environment cannot depend on a test target",
			targetMap: model.BuildNodeMap{
				label.TL("envs", "linux"): &model.Environment{
					Label:        label.TL("envs", "linux"),
					Provider:     "./provider.sh",
					Dependencies: []label.TargetLabel{label.TL("envs", "image_test")},
				},
				label.TL("envs", "image_test"): &model.Target{
					Label:   label.TL("envs", "image_test"),
					Command: "echo test",
				},
			},
			expectedErrorSubstrings: []string{"//envs:linux depends on //envs:image_test which is a test target"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			observedZapCore, _ := observer.New(zap.WarnLevel)
			observedLogger := zap.New(observedZapCore).Sugar()
			logger := console.NewFromSugared(observedLogger, zapcore.WarnLevel)

			errs := CheckTargetConstraints(logger, testCase.targetMap)
			assert.Len(t, errs, len(testCase.expectedErrorSubstrings))

			for _, expectedErrorSubstring := range testCase.expectedErrorSubstrings {
				hasExpectedError := false
				for _, checkError := range errs {
					if strings.Contains(checkError.Error(), expectedErrorSubstring) {
						hasExpectedError = true
						break
					}
				}
				assert.True(t, hasExpectedError, "expected error containing %q", expectedErrorSubstring)
			}
		})
	}
}
