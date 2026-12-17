package model

import (
	"time"

	"github.com/chrismatix/grog/internal/label"
)

// DependencyResolver declares a command that infers dependencies during loading.
type DependencyResolver struct {
	SourceFilePath string
	Label          label.TargetLabel
	Command        string
	Inputs         []string
	// UnresolvedInputs are the input patterns before glob resolution.
	UnresolvedInputs []string
	ExcludeInputs    []string
	Timeout          time.Duration
	// GeneratedTargetName is the name of the filegroup created for a package
	// the resolver reports but no target registers for.
	GeneratedTargetName string
}
