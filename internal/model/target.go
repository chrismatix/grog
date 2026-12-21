package model

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/label"
)

var _ BuildNode = &Target{}

const (
	TagNoCache            = "no-cache"
	TagNoCacheFetch       = "no-cache-fetch"
	TagNoRemoteCache      = "no-remote-cache"
	TagMultiplatformCache = "multiplatform-cache"
	TagTestOnly           = "testonly"
)

// Target defines a build step that depends on Dependencies (other targets)
// and Inputs (files) and produces Outputs.
type Target struct {
	DependencyResolvers []label.TargetLabel `json:"dependency_resolvers,omitempty"`
	Label               label.TargetLabel   `json:"label"`
	// The file in which this target was defined
	SourceFilePath string `json:"-"`

	Command              string              `json:"command"`
	Dependencies         []label.TargetLabel `json:"dependencies,omitempty"`
	Inputs               []string            `json:"inputs,omitempty"`
	ExcludeInputs        []string            `json:"exclude_inputs,omitempty"`
	Outputs              []Output            `json:"outputs,omitempty"`
	OciPush              map[string][]string `json:"oci_push,omitempty" yaml:"oci_push,omitempty" pkl:"oci_push"`
	Platforms            []string            `json:"platforms,omitempty" yaml:"platforms,omitempty" pkl:"platforms"`
	Tags                 []string            `json:"tags,omitempty"`
	Fingerprint          map[string]string   `json:"fingerprint,omitempty"`
	EnvironmentVariables map[string]string   `json:"environment_variables,omitempty"`
	OutputChecks         []OutputCheck       `json:"output_checks,omitempty"`
	Timeout              time.Duration       `json:"timeout,omitempty"`

	// ConcurrencyGroup is the optional name of a group this target participates
	// in. Targets sharing a group compete for the group's capacity (default 1
	// means fully serialized). Group capacities are configured in grog.toml.
	ConcurrencyGroup string `json:"concurrency_group,omitempty"`

	// Visibility lists who may depend on this target. Nil falls back to the
	// package's DefaultVisibility; an empty list means private.
	Visibility []label.TargetPattern `json:"-"`
	// InferredDependencies maps each inferred dependency to the resolver that reported it.
	InferredDependencies map[label.TargetLabel]label.TargetLabel `json:"-"`

	// UnresolvedInputs are the inputs as specified by the user (no glob resolving)
	UnresolvedInputs []string `json:"-"`
	// BinOutput is always a path to a binary file
	BinOutput Output `json:"bin_output"`
	// BinaryRequiresPush makes `grog run` of this binary target fail unless --push is set.
	BinaryRequiresPush bool `json:"binary_requires_push,omitempty"`
	// Whether this target is selected for execution.
	IsSelected bool `json:"is_selected,omitempty"`
	// Whether the outputs for this target were already loaded in the current execution
	OutputsLoaded bool `json:"outputs_loaded,omitempty"`

	// ChangeHash is the combined hash of the target definition and its input files
	ChangeHash string `json:"change_hash,omitempty"`
	// OutputHash is the hash of all target outputs
	// For targets that do not produce outputs (aggregators) this is the same as the ChangeHash
	// The output hash is used by descendant targets to determine whether they need to be rebuilt
	OutputHash  string `json:"output_hash,omitempty"`
	HasCacheHit bool   `json:"has_cache_hit,omitempty"`

	ExecutionTime time.Duration `json:"-"`
	CacheTime     time.Duration `json:"-"`

	// Phase-level timing for trace collection.
	StartTime       time.Time     `json:"-"`
	QueueWait       time.Duration `json:"-"`
	HashDuration    time.Duration `json:"-"`
	CacheCheckTime  time.Duration `json:"-"`
	OutputWriteTime time.Duration `json:"-"`
	OutputLoadTime  time.Duration `json:"-"`
	CacheWriteTime  time.Duration `json:"-"`
	DepLoadTime     time.Duration `json:"-"`
}

type OutputCheck struct {
	Command        string `json:"command" yaml:"command" pkl:"command"`
	ExpectedOutput string `json:"expected_output,omitempty" yaml:"expected_output,omitempty" pkl:"expected_output"`
}

func (t *Target) AllOutputs() []Output {
	if t.HasBinOutput() {
		return append(t.Outputs, t.BinOutput)
	}
	return t.Outputs
}

func (t *Target) HasBinOutput() bool {
	return t.BinOutput.IsSet()
}

func (t *Target) HasTag(tagName string) bool {
	return slices.Contains(t.Tags, tagName)
}

func (t *Target) SkipsCache() bool {
	return t.HasTag(TagNoCache)
}

// NoCacheFetch reports whether this target should never materialize outputs
// from the CAS. The action result is still consulted (locally only); the
// target is treated as cached only if the declared outputs are already
// present on disk with matching digests. Otherwise the target re-runs.
func (t *Target) NoCacheFetch() bool {
	return t.HasTag(TagNoCacheFetch)
}

// NoRemoteCache reports whether this target should bypass the remote cache
// backend in both directions: reads fall back to local FS only (no
// remote-miss fallback), and writes are not fanned out to remote.
func (t *Target) NoRemoteCache() bool {
	return t.HasTag(TagNoRemoteCache)
}

func (t *Target) IsMultiplatformCache() bool {
	return t.HasTag(TagMultiplatformCache)
}

func (t *Target) IsTestOnly() bool {
	return t.HasTag(TagTestOnly)
}

func (t *Target) CommandEllipsis() string {
	firstLine, _, hasMoreLines := strings.Cut(t.Command, "\n")
	firstLine = strings.TrimLeft(firstLine, " ")
	if len(firstLine) > 70 {
		return firstLine[:67] + "..."
	} else if hasMoreLines {
		return firstLine + "..."
	}
	return firstLine
}

func (t *Target) IsTest() bool {
	return t.Label.IsTest()
}

func (t *Target) FileOutputs() []string {
	var filePaths []string
	for _, output := range t.AllOutputs() {
		if output.IsFile() {
			// Identifier will be the path of the file
			filePaths = append(filePaths, output.Identifier)
		}
	}
	return filePaths
}

func (t *Target) OutputDefinitions() []string {
	var definitions []string
	for _, output := range t.AllOutputs() {
		// String() will return the full output definition as specified by the user
		definitions = append(definitions, output.String())
	}
	return definitions
}

// HasOutputChecksOnly checks if this is a special type of target that only had output checks
// and no in or outputs. In that case the output checks are the only thing that should determine
// if a target needs to be run.
func (t *Target) HasOutputChecksOnly() bool {
	return len(t.OutputChecks) > 0 && len(t.AllOutputs()) == 0 && len(t.Inputs) == 0
}

func PrintSortedLabels(nodes []BuildNode) {
	labels := make([]label.TargetLabel, len(nodes))
	for i, target := range nodes {
		labels[i] = target.GetLabel()
	}
	label.PrintSorted(labels)
}

// Alias to avoid infinite recursion in MarshalJSON.
type targetAlias Target

func (t *Target) MarshalJSON() ([]byte, error) {
	// embed all fields via alias, override BinOutput to a pointer so omitempty works
	wrapper := struct {
		*targetAlias

		BinOutput *Output `json:"bin_output,omitempty"`
	}{
		targetAlias: (*targetAlias)(t),
	}

	if t.HasBinOutput() {
		// only include when set
		wrapper.BinOutput = &t.BinOutput
	}

	return json.Marshal(wrapper)
}

// -------------------------------
// BuildNode interface implementation

func (t *Target) GetType() NodeType { return TargetNode }

func (t *Target) GetLabel() label.TargetLabel {
	return t.Label
}

func (t *Target) GetDependencies() []label.TargetLabel {
	return t.Dependencies
}

func (t *Target) Select() {
	t.IsSelected = true
}

func (t *Target) GetIsSelected() bool {
	return t.IsSelected
}

func (t *Target) GetAbsOutputPath(output Output) string {
	relativePath := output.Identifier
	return config.GetPathAbsoluteToWorkspaceRoot(filepath.Join(t.Label.Package, relativePath))
}
