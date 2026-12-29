package api

import (
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func TestFailedCreateRecordsAnImageDownloadTimeout(t *testing.T) {
	const timeout = "runner image pull: not finished after 8m0s: context deadline exceeded"
	for _, tc := range []struct {
		reason          string
		state           core.WorkerState
		failed, timeout bool
	}{
		{timeout, core.WorkerProvisioning, true, true},
		{"no space left on device", core.WorkerProvisioning, true, false},
		{timeout, core.WorkerCleanupPending, false, false},
	} {
		f := newInspectFailureFixture(t, tc.state)
		f.deliver(t, agent.CommandCreate, agent.CommandResult{SafeError: tc.reason})
		if got := f.get(t); got.CreateFailed != tc.failed || got.ImagePullTimedOut != tc.timeout {
			t.Errorf("%s, %q: createFailed=%v imagePullTimedOut=%v", tc.state, tc.reason, got.CreateFailed, got.ImagePullTimedOut)
		}
	}
}
