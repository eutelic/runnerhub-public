package dockergraph

import (
	"slices"
	"strings"
)

// LastStage is the stage that a build without a target produces.
func (g Graph) LastStage() string {
	if len(g.order) == 0 {
		return ""
	}
	return g.order[len(g.order)-1]
}

// HasStage reports whether the Dockerfile declares the stage.
func (g Graph) HasStage(name string) bool {
	return g.stages[name] != nil
}

// ExternalImages lists the base images that are not stages of this Dockerfile.
func (g Graph) ExternalImages() []string {
	var out []string
	for _, name := range g.order {
		stage := g.stages[name]
		if stage.Base != "scratch" && !slices.Contains(stage.FromStages, stage.Base) {
			out = append(out, stage.Base)
		}
	}
	return out
}

// ContextSources lists the paths that any stage copies from the build context.
func (g Graph) ContextSources() []string {
	var out []string
	for _, name := range g.order {
		for _, source := range g.stages[name].Inputs {
			out = append(out, strings.TrimSuffix(source, "/"))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
