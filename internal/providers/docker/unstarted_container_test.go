package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

// An agent that stops during docker run can leave a container that was created
// and never started. The repeated create must not report it as the worker.
func TestRepeatedCreateReplacesContainerThatNeverStarted(t *testing.T) {
	left, fresh := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, status, owner string
		hidden              int // inspects before Docker shows the container
		want                string
		removed             int
	}{
		{"created", "created", "w1", 0, fresh, 1},
		{"shown late", "created", "w1", 3, fresh, 1},
		{"starts meanwhile", "created", "w1", 0, left, 0},
		{"running", "running", "w1", 0, left, 0},
		{"exited", "exited", "w1", 0, left, 0},
		{"never shown", "created", "w1", 1000, "", 0},
		{"other worker", "created", "w2", 0, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				removed, inspects := 0, 0
				run := cleanupRunner(func(_ context.Context, a ...string) (string, error) {
					switch a[0] {
					case "run":
						if removed > 0 {
							return fresh, nil
						}
						return "", errors.New(`exit status 125: docker: Error response from daemon: Conflict. The container name "/runnerhub-w1" is already in use by container "` + left + `".`)
					case "inspect":
						if a[len(a)-1] == "{{.State.Status}}" {
							return tc.status + "\n", nil
						}
						if inspects++; inspects <= tc.hidden {
							return "", errors.New("Error: No such object: runnerhub-w1")
						}
						return left + "|runner|" + tc.owner, nil
					case "rm":
						if !slices.Equal(a, []string{"rm", "-v", left}) {
							t.Errorf("unsafe removal %v", a)
						}
						if tc.name == "starts meanwhile" {
							return "", errors.New("Error response from daemon: cannot remove container: container is running: stop the container before removing or force remove")
						}
						removed++
					}
					return "", nil
				})
				p, err := newWithRunner(Config{StateDir: t.TempDir(), HostID: "host", AllowedImages: []string{"img"}}, run)
				if err != nil {
					t.Fatal(err)
				}
				h, err := p.Create(t.Context(), provider.WorkerSpec{WorkerID: "w1", PoolID: "p", RunnerName: "r", JITConfig: "jit", Image: "img", Isolation: core.IsolationContainerTrusted})
				if tc.want != "" && (err != nil || h.ProviderID != tc.want) || tc.want == "" && err == nil {
					t.Errorf("handle %+v, error %v", h, err)
				}
				if removed != tc.removed {
					t.Errorf("%d removals", removed)
				}
			})
		})
	}
}
