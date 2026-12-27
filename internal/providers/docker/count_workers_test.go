package docker

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestCountLocalWorkers(t *testing.T) {
	out, failure := "abc\ndef\n", error(nil)
	var ran []string
	p := &Provider{run: runnerFunc(func(_ context.Context, a ...string) (string, error) {
		ran = a
		return out, failure
	})}
	if n, err := p.CountLocalWorkers(t.Context()); err != nil || n != 2 {
		t.Fatalf("%d workers, %v", n, err)
	}
	// Stopped containers count too, and so do those of another agent.
	if !slices.Contains(ran, "-a") || !slices.Contains(ran, "label=io.runnerhub.worker") {
		t.Fatalf("ran %v", ran)
	}
	out = ""
	if n, err := p.CountLocalWorkers(t.Context()); err != nil || n != 0 {
		t.Fatalf("%d workers, %v", n, err)
	}
	failure = errors.New("no daemon")
	if _, err := p.CountLocalWorkers(t.Context()); err == nil {
		t.Fatal("an unreachable Docker daemon counts as empty")
	}
}
