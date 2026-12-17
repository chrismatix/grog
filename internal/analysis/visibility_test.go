package analysis

import (
	"testing"

	"github.com/chrismatix/grog/internal/label"
	"github.com/chrismatix/grog/internal/model"

	"github.com/stretchr/testify/require"
)

func patterns(t *testing.T, packagePath string, values ...string) []label.TargetPattern {
	t.Helper()
	parsed := []label.TargetPattern{}
	for _, value := range values {
		pattern, err := label.ParseTargetPattern(packagePath, value)
		require.NoError(t, err)
		parsed = append(parsed, pattern)
	}
	return parsed
}

// visibilityTestPackages returns //backend/api:server depending on //lib:util,
// plus an empty //backend package that tests can attach rules to.
func visibilityTestPackages() (backend, api, lib *model.Package) {
	util := &model.Target{Label: label.TL("lib", "util")}
	server := &model.Target{Label: label.TL("backend/api", "server"), Dependencies: []label.TargetLabel{util.Label}}
	backend = &model.Package{Path: "backend"}
	api = &model.Package{Path: "backend/api", Targets: map[label.TargetLabel]*model.Target{server.Label: server}}
	lib = &model.Package{Path: "lib", Targets: map[label.TargetLabel]*model.Target{util.Label: util}}
	return backend, api, lib
}

func TestCheckVisibility(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		configure     func(t *testing.T, backend, api, lib *model.Package)
		expectedError string
	}{
		{
			name:      "public by default",
			configure: func(*testing.T, *model.Package, *model.Package, *model.Package) {},
		},
		{
			name: "visibility allows the dependent",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				lib.Targets[label.TL("lib", "util")].Visibility = patterns(t, "lib", "//backend/...")
			},
		},
		{
			name: "visibility denies the dependent",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				lib.Targets[label.TL("lib", "util")].Visibility = patterns(t, "lib", "//frontend/...", "//cli:main")
			},
			expectedError: "//backend/api:server depends on //lib:util, but //lib:util is only visible to //frontend/... //cli:main",
		},
		{
			name: "private denies other packages",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				lib.Targets[label.TL("lib", "util")].Visibility = patterns(t, "lib")
			},
			expectedError: "//backend/api:server depends on //lib:util, but //lib:util is private to //lib",
		},
		{
			name: "private allows the same package",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				secret := &model.Target{Label: label.TL("lib", "secret"), Visibility: patterns(t, "lib")}
				user := &model.Target{Label: label.TL("lib", "user"), Dependencies: []label.TargetLabel{secret.Label}}
				lib.Targets[secret.Label] = secret
				lib.Targets[user.Label] = user
			},
		},
		{
			name: "package default applies",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				lib.DefaultVisibility = patterns(t, "lib", "//lib/...")
			},
			expectedError: "//backend/api:server depends on //lib:util, but //lib:util is only visible to //lib/...",
		},
		{
			name: "target visibility overrides the package default",
			configure: func(t *testing.T, _, _, lib *model.Package) {
				lib.DefaultVisibility = patterns(t, "lib")
				lib.Targets[label.TL("lib", "util")].Visibility = patterns(t, "lib", "//...")
			},
		},
		{
			name: "forbidden dependency in the dependent's package",
			configure: func(t *testing.T, _, api, _ *model.Package) {
				api.ForbiddenDependencies = patterns(t, "backend/api", "//lib/...")
			},
			expectedError: "//backend/api:server depends on //lib:util, but //backend/api forbids dependencies on //lib/...",
		},
		{
			name: "forbidden dependency in a parent package",
			configure: func(t *testing.T, backend, _, _ *model.Package) {
				backend.ForbiddenDependencies = patterns(t, "backend", "//controlunit/...", "//lib:util")
			},
			expectedError: "//backend/api:server depends on //lib:util, but //backend forbids dependencies on //lib:util",
		},
		{
			name: "forbidden dependency that does not match",
			configure: func(t *testing.T, backend, _, _ *model.Package) {
				backend.ForbiddenDependencies = patterns(t, "backend", "//controlunit/...")
			},
		},
		{
			name: "alias dependent",
			configure: func(t *testing.T, backend, _, lib *model.Package) {
				lib.Targets[label.TL("lib", "util")].Visibility = patterns(t, "lib", "//backend/api:all")
				alias := &model.Alias{Label: label.TL("backend", "util"), Actual: label.TL("lib", "util")}
				backend.Aliases = map[label.TargetLabel]*model.Alias{alias.Label: alias}
			},
			expectedError: "//backend:util depends on //lib:util, but //lib:util is only visible to //backend/api:all",
		},
		{
			name: "inferred edge",
			configure: func(t *testing.T, _, api, lib *model.Package) {
				lib.DefaultVisibility = patterns(t, "lib")
				api.Targets[label.TL("backend/api", "server")].InferredDependencies = map[label.TargetLabel]label.TargetLabel{
					label.TL("lib", "util"): label.TL("", "uv"),
				}
			},
			expectedError: "//backend/api:server depends on //lib:util (inferred by //:uv), but //lib:util is private to //lib",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			backend, api, lib := visibilityTestPackages()
			testCase.configure(t, backend, api, lib)
			err := CheckVisibility([]*model.Package{backend, api, lib})
			if testCase.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, testCase.expectedError)
		})
	}
}

func TestCheckVisibilityReportsEveryViolation(t *testing.T) {
	backend, api, lib := visibilityTestPackages()
	lib.DefaultVisibility = []label.TargetPattern{}
	backend.ForbiddenDependencies = patterns(t, "backend", "//lib/...")

	err := CheckVisibility([]*model.Package{backend, api, lib})
	require.EqualError(t, err, "//backend/api:server depends on //lib:util, but //lib:util is private to //lib\n"+
		"//backend/api:server depends on //lib:util, but //backend forbids dependencies on //lib/...")
}
