package cmds

import (
	"path/filepath"
	"testing"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/label"
	"github.com/chrismatix/grog/internal/model"

	"github.com/stretchr/testify/require"
)

func TestMatchesInputPatterns(t *testing.T) {
	originalConfig := config.Global
	t.Cleanup(func() { config.Global = originalConfig })
	// The workspace is empty, so every case also covers a file that was deleted.
	config.Global.WorkspaceRoot = t.TempDir()
	inputs := []string{"Cargo.toml", "./build.rs", "../shared/config.toml", "src/**/*.rs", "**/*.toml"}
	excludeInputs := []string{"src/generated/**"}
	for _, testCase := range []struct {
		name     string
		changed  string
		expected bool
	}{
		{"literal input under the package", "tools/Cargo.toml", true},
		{"literal input written with a leading dot", "tools/build.rs", true},
		{"literal input outside the package", "shared/config.toml", true},
		{"same file name outside the package", "Cargo.toml", false},
		{"file matched by a glob", "tools/src/lib/main.rs", true},
		{"file matched by a glob but excluded", "tools/src/generated/types.rs", false},
		{"unrelated file", "tools/README.md", false},
		{"recursive glob does not reach a sibling package", "other/settings.toml", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			changedFile := filepath.Join(config.Global.WorkspaceRoot, testCase.changed)
			require.Equal(t, testCase.expected, matchesInputPatterns("tools", inputs, excludeInputs, changedFile))
		})
	}
}

func TestResolverTargets(t *testing.T) {
	resolverLabel := label.TL("", "cargo")
	registered := &model.Target{Label: label.TL("crates/a", "sources"), DependencyResolvers: []label.TargetLabel{resolverLabel}}
	synthesized := &model.Target{Label: label.TL("crates/b", "_cargo_package"), DependencyResolvers: []label.TargetLabel{resolverLabel}}
	other := &model.Target{Label: label.TL("crates/c", "build")}
	nodes := model.BuildNodeMapFromNodes(registered, synthesized, other)
	require.ElementsMatch(t, []*model.Target{registered, synthesized}, resolverTargets(nodes, resolverLabel))
}
