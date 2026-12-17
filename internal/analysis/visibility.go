package analysis

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/chrismatix/grog/internal/label"
	"github.com/chrismatix/grog/internal/model"
)

// CheckVisibility rejects every dependency edge that the dependency's
// visibility does not allow, or that forbidden_dependencies in the dependent's
// package or one of its parent packages forbids.
func CheckVisibility(packages []*model.Package) error {
	packagesByPath := make(map[string]*model.Package, len(packages))
	visibilities := make(map[label.TargetLabel][]label.TargetPattern)
	var dependents []model.BuildNode
	for _, loadedPackage := range packages {
		packagesByPath[loadedPackage.Path] = loadedPackage
		for targetLabel, target := range loadedPackage.Targets {
			dependents = append(dependents, target)
			visibilities[targetLabel] = target.Visibility
			if target.Visibility == nil {
				visibilities[targetLabel] = loadedPackage.DefaultVisibility
			}
		}
		for _, alias := range loadedPackage.Aliases {
			dependents = append(dependents, alias)
		}
		for _, resource := range loadedPackage.Resources {
			dependents = append(dependents, resource)
		}
	}
	slices.SortFunc(dependents, func(first, second model.BuildNode) int {
		return strings.Compare(first.GetLabel().String(), second.GetLabel().String())
	})

	var violations []error
	for _, dependent := range dependents {
		dependentLabel := dependent.GetLabel()
		forbidden := forbiddenDependencies(packagesByPath, dependentLabel.Package)
		for _, dependency := range dependent.GetDependencies() {
			edge := fmt.Sprintf("%s depends on %s", dependentLabel, dependency)
			if target, isTarget := dependent.(*model.Target); isTarget {
				if resolverLabel, inferred := target.InferredDependencies[dependency]; inferred {
					edge += fmt.Sprintf(" (inferred by %s)", resolverLabel)
				}
			}

			// A nil visibility is public, and a package can always use its own targets.
			visibility := visibilities[dependency]
			if visibility != nil && dependency.Package != dependentLabel.Package &&
				!slices.ContainsFunc(visibility, func(pattern label.TargetPattern) bool { return pattern.Matches(dependentLabel) }) {
				if len(visibility) == 0 {
					violations = append(violations, fmt.Errorf("%s, but %s is private to //%s", edge, dependency, dependency.Package))
				} else {
					violations = append(violations, fmt.Errorf("%s, but %s is only visible to %s", edge, dependency, label.PatternSetToString(visibility)))
				}
			}

			for _, rule := range forbidden {
				if rule.pattern.Matches(dependency) {
					violations = append(violations, fmt.Errorf("%s, but //%s forbids dependencies on %s", edge, rule.packagePath, rule.pattern))
				}
			}
		}
	}
	return errors.Join(violations...)
}

type forbiddenDependency struct {
	packagePath string
	pattern     label.TargetPattern
}

// forbiddenDependencies collects the forbidden_dependencies of packagePath and
// every parent package, so a rule on //backend covers //backend/api too.
func forbiddenDependencies(packagesByPath map[string]*model.Package, packagePath string) []forbiddenDependency {
	var rules []forbiddenDependency
	for {
		if loadedPackage := packagesByPath[packagePath]; loadedPackage != nil {
			for _, pattern := range loadedPackage.ForbiddenDependencies {
				rules = append(rules, forbiddenDependency{packagePath: packagePath, pattern: pattern})
			}
		}
		if packagePath == "" {
			return rules
		}
		packagePath = path.Dir(packagePath)
		if packagePath == "." {
			packagePath = ""
		}
	}
}
