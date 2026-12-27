package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
)

func resolveLostCleanupRequest(svc *Service, host, worker, key string, body map[string]any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/"+host+"/lost-cleanup/"+worker+"/resolve", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	return rr
}

// Finding 3/4: resolution needs admin, the exact host/worker/provider/handle
// and a note; a stale or mismatched request changes nothing; success is audited
// and releases only that entry.
func TestResolveLostCleanupMatchesExactEntryAndIsAudited(t *testing.T) {
	st, svc, _ := setupHostArchiveTest(t)
	ctx := context.Background()
	host, _ := st.GetHost(ctx, "host-live")
	host.PendingLostCleanup = []core.LostWorkerCleanup{
		{WorkerID: "w", ProviderID: "proxmox", ProviderHandle: "104"},
		{WorkerID: "other", ProviderID: "proxmox", ProviderHandle: "105"},
	}
	if _, err := svc.mutateHost(ctx, "host-live", func(h *core.Host) error { h.PendingLostCleanup = host.PendingLostCleanup; return nil }); err != nil {
		t.Fatal(err)
	}
	good := map[string]any{"providerId": "proxmox", "providerHandle": "104", "note": "deleted VM 104 in the Proxmox UI"}

	if rr := resolveLostCleanupRequest(svc, "host-live", "w", "operator-secret", good); rr.Code != http.StatusForbidden {
		t.Fatalf("operator must be refused, status=%d", rr.Code)
	}
	for name, body := range map[string]map[string]any{
		"stale handle":   {"providerId": "proxmox", "providerHandle": "old", "note": "x"},
		"wrong provider": {"providerId": "docker", "providerHandle": "104", "note": "x"},
	} {
		if rr := resolveLostCleanupRequest(svc, "host-live", "w", "admin-secret", body); rr.Code != http.StatusConflict {
			t.Fatalf("%s: status=%d", name, rr.Code)
		}
	}
	if rr := resolveLostCleanupRequest(svc, "host-live", "other", "admin-secret", good); rr.Code != http.StatusConflict {
		t.Fatalf("another worker's entry must not match: %d", rr.Code)
	}
	for name, body := range map[string]map[string]any{
		"no note":     {"providerId": "proxmox", "providerHandle": "104"},
		"no handle":   {"providerId": "proxmox", "note": "x"},
		"no provider": {"providerHandle": "104", "note": "x"},
	} {
		if rr := resolveLostCleanupRequest(svc, "host-live", "w", "admin-secret", body); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d", name, rr.Code)
		}
	}
	if got, _ := st.GetHost(ctx, "host-live"); len(got.PendingLostCleanup) != 2 {
		t.Fatalf("rejected requests must change nothing: %+v", got.PendingLostCleanup)
	}

	if rr := resolveLostCleanupRequest(svc, "host-live", "w", "admin-secret", good); rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	got, _ := st.GetHost(ctx, "host-live")
	if len(got.PendingLostCleanup) != 1 || got.PendingLostCleanup[0].WorkerID != "other" {
		t.Fatalf("only the matching entry may be removed: %+v", got.PendingLostCleanup)
	}
	if rr := resolveLostCleanupRequest(svc, "host-live", "w", "admin-secret", good); rr.Code != http.StatusConflict {
		t.Fatalf("replay must not match, status=%d", rr.Code)
	}
	audit, _ := st.ListAudit(ctx, 100)
	n := 0
	for _, e := range audit {
		if e.Action == "resolve_lost_cleanup" && e.ResourceID == "w" && e.Actor == "test-admin" && strings.Contains(e.SafeDetail, "deleted VM 104") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected exactly one resolve audit event, got %d: %+v", n, audit)
	}
}

func TestFullLostCleanupRaisesFleetAlertUntilRetired(t *testing.T) {
	h := core.Host{ID: "live", State: core.HostOnline, PendingLostCleanup: make([]core.LostWorkerCleanup, core.MaxPendingLostCleanup)}
	alerts := detectServerFleetAlerts([]core.Host{h}, nil, nil, nil, false, time.Now())
	if len(alerts) != 1 || alerts[0].Cause != "lost_cleanup_full" || alerts[0].EntityID != h.ID {
		t.Fatalf("missing alert: %+v", alerts)
	}
	h.State = core.HostArchived
	if alerts := detectServerFleetAlerts([]core.Host{h}, nil, nil, nil, false, time.Now()); len(alerts) != 0 {
		t.Fatalf("archive alerted: %+v", alerts)
	}
}

// The scaler role ranks above admin as a number but is not an admin.
func TestResolveLostCleanupRefusesOtherRoles(t *testing.T) {
	_, svc, _ := setupHostArchiveTest(t)
	for _, p := range []auth.Principal{{Role: auth.RoleScaler}, {Role: auth.RoleAdmin, MCP: true}, {Role: auth.RoleOperator}, {}} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		if svc.resolveLostCleanup(rec, r.WithContext(auth.WithPrincipal(r.Context(), p))); rec.Code != http.StatusForbidden {
			t.Errorf("%+v = %d, want 403", p, rec.Code)
		}
	}
}
