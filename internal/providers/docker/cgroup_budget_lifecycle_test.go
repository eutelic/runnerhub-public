package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestAgentCleansUpFailedDockerBudgetCreateReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const enrollToken = "0123456789abcdef"
	hub, err := agenthub.New(st, enrollToken, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, enrollToken, agent.EnrollRequest{Name: "test", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	spec := budgetSpec()
	wk := core.Worker{ID: spec.WorkerID, HostID: enrolled.HostID, ProviderID: "docker", State: core.WorkerProvisioning}
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	if err := hub.Enqueue(wk.HostID, agent.Command{ID: "create", Type: agent.CommandCreate, WorkerID: wk.ID, Spec: &spec}); err != nil {
		t.Fatal(err)
	}
	// An earlier agent created the worker but its command lease expired
	// before the controller received a result.
	now := time.Now().UTC()
	commands, err := st.LeaseCommands(ctx, wk.HostID, now.Add(-2*time.Minute), now.Add(-time.Minute), 1)
	if err != nil || len(commands) != 1 {
		t.Fatalf("lease before replay: %v, %v", commands, err)
	}
	if _, err := p.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	relaxJIT(t, p)
	d.keeperInspectOnceErr = errors.New("temporary Docker inspect error")

	svc := &api.Service{Store: st, Hub: hub}
	hub.SetResultHandler(svc.HandleAgentResult)
	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	credentialFile := filepath.Join(t.TempDir(), "credential.json")
	credential, err := json.Marshal(map[string]string{"hostId": enrolled.HostID, "token": enrolled.AgentToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialFile, credential, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := agent.NewClient(agent.ClientConfig{
		Name: "test", Provider: "docker", ControlPlaneURL: srv.URL, HTTPClient: srv.Client(), CredentialFile: credentialFile,
	}, map[string]provider.Provider{"docker": p})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		got, err := st.GetWorker(ctx, wk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == core.WorkerDeleted {
			if got.ProviderHandle != "" || !strings.Contains(got.FailureReason, "temporary Docker inspect error") {
				t.Fatalf("unexpected final worker: %+v", got)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("failed create did not reach deletion: %+v", got)
		case <-tick.C:
		}
	}
	rec, err := st.GetCommand(ctx, "create")
	if err != nil || rec.Attempts != 2 || rec.AckedAt.IsZero() {
		t.Fatalf("replayed create was not acknowledged: %+v, %v", rec, err)
	}
	// The real agent has already removed the three resources when it posts
	// the Delete result that advanced the worker to Deleted.
	cancel()
	<-done
	if !slices.Equal(d.removed, []string{d.sidecarID, d.runnerID, d.keeperID}) {
		t.Fatalf("removed=%v, want sidecar, runner, keeper", d.removed)
	}
}
