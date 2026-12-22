//go:build !localtest

package api

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// A failed audit insert must fail the HTTP request and leave the physical
// reservation intact, whether the admin resolves it or force archives.
func TestLostCleanupAuditFailureRollsBack(t *testing.T) {
	ctx := t.Context()
	_, svc, now := setupHostArchiveTest(t)
	path := filepath.Join(t.TempDir(), "audit.sqlite")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc.Store = st
	host := core.Host{ID: "old", State: core.HostOffline, LastSeenAt: now.Add(-3 * time.Hour),
		PendingLostCleanup: []core.LostWorkerCleanup{{WorkerID: "w", ProviderID: "proxmox", ProviderHandle: "104"}}}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	if rr := hostArchiveRequest(svc, host.ID, "", "admin-secret"); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "force") {
		t.Fatalf("unacknowledged archive: %d %s", rr.Code, rr.Body.String())
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON audit_events
WHEN NEW.action='resolve_lost_cleanup'
BEGIN SELECT RAISE(IGNORE); END;
CREATE TRIGGER abort_audit BEFORE INSERT ON audit_events
WHEN NEW.action='force_archive_host'
BEGIN SELECT RAISE(ABORT,'injected audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"providerId": "proxmox", "providerHandle": "104", "note": "checked physical machine"}
	if rr := resolveLostCleanupRequest(svc, host.ID, "w", "admin-secret", body); rr.Code != http.StatusInternalServerError {
		t.Fatalf("resolution: %d %s", rr.Code, rr.Body.String())
	}
	if rr := forceArchiveRequest(svc, host.ID, "", "admin-secret"); rr.Code != http.StatusInternalServerError {
		t.Fatalf("force archive: %d %s", rr.Code, rr.Body.String())
	}
	got, err := st.GetHost(ctx, host.ID)
	if err != nil || got.State != core.HostOffline || len(got.PendingLostCleanup) != 1 {
		t.Fatalf("audit failure released capacity: %+v err=%v", got, err)
	}
	if _, err := db.Exec("DROP TRIGGER reject_audit; DROP TRIGGER abort_audit"); err != nil {
		t.Fatal(err)
	}
	if rr := forceArchiveRequest(svc, host.ID, "", "admin-secret"); rr.Code != http.StatusOK {
		t.Fatalf("archive retry: %d %s", rr.Code, rr.Body.String())
	}
	got, _ = st.GetHost(ctx, host.ID)
	if got.State != core.HostArchived || len(got.PendingLostCleanup) != 1 || got.PendingLostCleanup[0].ProviderHandle != "104" {
		t.Fatalf("missing archived history: %+v", got)
	}
	if rr := resolveLostCleanupRequest(svc, host.ID, "w", "admin-secret", body); rr.Code != http.StatusConflict {
		t.Fatalf("archived history should be immutable: %d", rr.Code)
	}
	events, err := st.ListAudit(ctx, 20)
	if err != nil || len(events) != 1 || events[0].Actor != "test-admin" || events[0].Action != "force_archive_host" || !strings.Contains(events[0].SafeDetail, "1 unresolved quarantine") {
		t.Fatalf("audit: %+v err=%v", events, err)
	}
}
