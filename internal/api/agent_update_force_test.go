package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type agentUpdateHarness struct {
	t      *testing.T
	st     *store.SQLite
	hub    *agenthub.Hub
	svc    *Service
	hostID string
}

func newAgentUpdateHarness(t *testing.T, deployment string) *agentUpdateHarness {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.Capabilities{Provider: "docker", Features: map[string]bool{"agentSelfUpdate": true}}
	if deployment != "" {
		caps.Labels = map[string]string{"agent.deployment": deployment}
	}
	enrolled, err := hub.Enroll(context.Background(), "0123456789abcdef", agent.EnrollRequest{
		Name: "compute", Provider: "docker", AgentVersion: "old", Capabilities: caps,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{
		Store: st, Hub: hub, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:operator")}),
		AgentUpdateEnabled:        true,
		AgentUpdateTargetImage:    "ghcr.io/eutelic/runnerhub-agent@sha256:" + strings.Repeat("a", 64),
		AgentUpdateTargetRevision: strings.Repeat("b", 40),
		AgentUpdateHelperImage:    "ghcr.io/eutelic/runnerhub-agent-updater@sha256:" + strings.Repeat("c", 64),
	}
	return &agentUpdateHarness{t: t, st: st, hub: hub, svc: svc, hostID: enrolled.HostID}
}

func (h *agentUpdateHarness) do(method, path, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer admin")
	w := httptest.NewRecorder()
	h.svc.Handler().ServeHTTP(w, r)
	return w
}

func (h *agentUpdateHarness) hostState() core.HostState {
	host, err := h.st.GetHost(context.Background(), h.hostID)
	if err != nil {
		h.t.Fatal(err)
	}
	return host.State
}

func (h *agentUpdateHarness) busyWorker(id string) core.Worker {
	h.t.Helper()
	wk := core.Worker{ID: id, HostID: h.hostID, ProviderID: "docker", ProviderHandle: "container-" + id, State: core.WorkerBusy}
	if err := h.st.UpsertWorker(context.Background(), wk); err != nil {
		h.t.Fatal(err)
	}
	return wk
}

func (h *agentUpdateHarness) auditActions() []string {
	events, err := h.st.ListAudit(context.Background(), 50)
	if err != nil {
		h.t.Fatal(err)
	}
	var actions []string
	for _, e := range events {
		actions = append(actions, e.Action+":"+e.Result)
	}
	return actions
}

func TestAgentUpdateRefusesComposeAndTrueNASManagedHosts(t *testing.T) {
	cases := map[string]string{
		"compose":     "docker compose pull agent",
		"truenas-app": "redeploying that app",
		"":            "did not report how its container is managed",
	}
	for deployment, hint := range cases {
		t.Run("deployment="+deployment, func(t *testing.T) {
			h := newAgentUpdateHarness(t, deployment)
			pre := h.do(http.MethodGet, "/api/v1/hosts/"+h.hostID+"/agent-update-preflight", "")
			var report AgentUpdatePreflight
			if err := json.NewDecoder(pre.Body).Decode(&report); err != nil {
				t.Fatal(err)
			}
			if report.CanUpdate || report.UpdatePath == "" || !strings.Contains(report.UpdatePath, hint) {
				t.Fatalf("managed host offered in-place update: %+v", report)
			}
			got := h.do(http.MethodPost, "/api/v1/hosts/"+h.hostID+"/update-agent", "")
			if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), hint) {
				t.Fatalf("managed host not refused with update path: %d %s", got.Code, got.Body.String())
			}
			if h.hostState() != core.HostOnline {
				t.Fatal("refused update drained the host")
			}
			if _, err := h.st.GetAgentUpdateLease(context.Background(), h.hostID); err == nil {
				t.Fatal("refused update created an operation")
			}
		})
	}
}

func TestAgentUpdateGracefulByDefaultAndForceRequiresMatchingConfirmation(t *testing.T) {
	h := newAgentUpdateHarness(t, "standalone")
	busy := h.busyWorker("worker-busy")
	url := "/api/v1/hosts/" + h.hostID + "/update-agent"

	for body, want := range map[string]int{
		`{"force":true}`: http.StatusBadRequest,
		`{"force":true,"confirmActiveWorkers":-1}`: http.StatusBadRequest,
		`{"unknown":1}`: http.StatusBadRequest,
		`{"force":true,"confirmActiveWorkers":0}`: http.StatusConflict, // stale count
	} {
		if got := h.do(http.MethodPost, url, body); got.Code != want {
			t.Fatalf("%s: got %d want %d: %s", body, got.Code, want, got.Body.String())
		}
	}
	if h.hostState() != core.HostOnline {
		t.Fatal("rejected force request drained the host")
	}

	// Default: drain and wait. The busy job is left alone.
	started := h.do(http.MethodPost, url, "")
	if started.Code != http.StatusAccepted || h.hostState() != core.HostDraining {
		t.Fatalf("graceful start: %d %s", started.Code, started.Body.String())
	}
	if wk, _ := h.st.GetWorker(context.Background(), busy.ID); wk.State != core.WorkerBusy {
		t.Fatalf("graceful update touched running worker: %+v", wk)
	}

	// Escalate the same operation to force with the confirmed count.
	forced := h.do(http.MethodPost, url, `{"force":true,"confirmActiveWorkers":1}`)
	if forced.Code != http.StatusAccepted {
		t.Fatalf("force escalation: %d %s", forced.Code, forced.Body.String())
	}
	var resp struct {
		Reused           bool                   `json:"reused"`
		CancelledWorkers int                    `json:"cancelledWorkers"`
		Operation        store.AgentUpdateLease `json:"operation"`
	}
	if err := json.NewDecoder(forced.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Reused || resp.CancelledWorkers != 1 || resp.Operation.State != "draining" {
		t.Fatalf("unexpected force response: %+v", resp)
	}
	wk, _ := h.st.GetWorker(context.Background(), busy.ID)
	if wk.State != core.WorkerCleanupPending || !strings.Contains(wk.FailureReason, resp.Operation.OperationID) || wk.ForcedUpdateAt.IsZero() || !wk.FailedAt.IsZero() {
		t.Fatalf("forced worker not routed to provider cleanup: %+v", wk)
	}
	// Cleanup goes through the normal provider delete command. The agent
	// swap is NOT dispatched while the cleanup reservation remains.
	var sawDelete bool
	for _, cmd := range h.hub.Next(h.hostID) {
		if cmd.Type == agent.CommandUpdateAgent {
			t.Fatal("updater dispatched before forced cleanup finished")
		}
		sawDelete = sawDelete || (cmd.Type == agent.CommandDelete && cmd.WorkerID == busy.ID)
	}
	if !sawDelete {
		t.Fatal("forced worker cleanup was not queued")
	}
	if lease, _ := h.st.GetAgentUpdateLease(context.Background(), h.hostID); lease.State != "draining" {
		t.Fatalf("operation advanced past drain with cleanup pending: %+v", lease)
	}
	actions := strings.Join(h.auditActions(), ",")
	if !strings.Contains(actions, "start_agent_update:draining") || !strings.Contains(actions, "force_agent_update:workers-cancelled") {
		t.Fatalf("audit trail incomplete: %s", actions)
	}
}

func TestAgentUpdateForceAtStartCancelsWorkersAndAudits(t *testing.T) {
	h := newAgentUpdateHarness(t, "standalone")
	h.busyWorker("worker-a")
	h.busyWorker("worker-b")
	// Unrelated host workers must never be cancelled.
	other := core.Worker{ID: "worker-other", HostID: "host-other", ProviderID: "docker", ProviderHandle: "c", State: core.WorkerBusy}
	if err := h.st.UpsertWorker(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	got := h.do(http.MethodPost, "/api/v1/hosts/"+h.hostID+"/update-agent", `{"force":true,"confirmActiveWorkers":2}`)
	if got.Code != http.StatusAccepted || !bytes.Contains(got.Body.Bytes(), []byte(`"cancelledWorkers":2`)) {
		t.Fatalf("forced start: %d %s", got.Code, got.Body.String())
	}
	if wk, _ := h.st.GetWorker(context.Background(), other.ID); wk.State != core.WorkerBusy {
		t.Fatalf("worker on another host was cancelled: %+v", wk)
	}
	events, _ := h.st.ListAudit(context.Background(), 50)
	var detail string
	for _, e := range events {
		if e.Action == "start_agent_update" {
			detail = e.SafeDetail
		}
	}
	if !strings.Contains(detail, "forced") || !strings.Contains(detail, strings.Repeat("b", 12)) {
		t.Fatalf("start audit does not record force and target: %q", detail)
	}
}

func TestFleetVersionsReportsAgentsBehindControlPlane(t *testing.T) {
	h := newAgentUpdateHarness(t, "standalone")
	h.svc.ControlPlaneRevision = strings.Repeat("d", 40)
	got := h.do(http.MethodGet, "/api/v1/fleet/versions", "")
	if got.Code != http.StatusOK {
		t.Fatalf("versions: %d %s", got.Code, got.Body.String())
	}
	var body struct {
		Agents struct {
			ControlPlaneRevision string `json:"controlPlaneRevision"`
			OutdatedHosts        int    `json:"outdatedHosts"`
			Hosts                []struct {
				HostID, Status, UpdatePath string
			} `json:"hosts"`
		} `json:"agents"`
	}
	if err := json.NewDecoder(got.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	// The enrolled agent reports "old", which is not a revision: unknown,
	// never guessed as outdated.
	if body.Agents.ControlPlaneRevision != strings.Repeat("d", 40) || len(body.Agents.Hosts) != 1 ||
		body.Agents.Hosts[0].Status != "unknown" || body.Agents.Hosts[0].UpdatePath != "one-click" {
		t.Fatalf("unexpected agent version report: %+v", body.Agents)
	}
}
