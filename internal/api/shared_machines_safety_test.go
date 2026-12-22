package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestSharedMachineActionRefusesToStrandOldDomainReservations(t *testing.T) {
	st := sharedMachineTestStore(t)
	ctx := context.Background()
	// host-docker already shares "legacy" with a non-fingerprinted host that
	// is running a worker.
	if _, err := st.SetHostPlacementDomain(ctx, "host-docker", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, core.Host{ID: "host-legacy", Name: "legacy", State: core.HostOnline}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetHostPlacementDomain(ctx, "host-legacy", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w1", HostID: "host-legacy", PoolID: "p1", State: core.WorkerBusy,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret": {Name: "test-admin", Role: auth.RoleAdmin},
	}})}
	hosts, _ := st.ListHosts(ctx)
	group := fleet.DetectSharedMachineMismatches(hosts)[0]
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/shared-machines/"+group.ID+"/placement-domain", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-secret")
		rr := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rr, req)
		return rr
	}
	rr := post(`{"placementDomainId":"box"}`)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "host-legacy") {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	for _, id := range []string{"host-docker", "host-android"} {
		if h, _ := st.GetHost(ctx, id); h.PlacementDomainID == "box" {
			t.Fatalf("%s must not move after refusal", id)
		}
	}
	// Joining "legacy" would merge with an outside host: a collision.
	if rr := post(`{"placementDomainId":"legacy"}`); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "outside this group") {
		t.Fatalf("joining an outside domain: %d %s", rr.Code, rr.Body.String())
	}
	// Once the outside host's worker is gone, the move strands nothing.
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w1", HostID: "host-legacy", PoolID: "p1", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	if rr := post(`{"placementDomainId":"box"}`); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"updatedHostIds":["host-android","host-docker"]`) {
		t.Fatalf("after drain: %d %s", rr.Code, rr.Body.String())
	}
	for _, id := range []string{"host-docker", "host-android"} {
		if h, _ := st.GetHost(ctx, id); h.PlacementDomainID != "box" {
			t.Fatalf("%s domain=%q", id, h.PlacementDomainID)
		}
	}
}

func adminSharedMachinePost(t *testing.T, st *store.SQLite, groupID, body string) *httptest.ResponseRecorder {
	t.Helper()
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret": {Name: "test-admin", Role: auth.RoleAdmin},
	}})}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/shared-machines/"+groupID+"/placement-domain", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-secret")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	return rr
}

func TestSharedMachineActionSeesHostEnrolledIntoTargetDomain(t *testing.T) {
	st := sharedMachineTestStore(t)
	ctx := context.Background()
	hosts, _ := st.ListHosts(ctx)
	group := fleet.DetectSharedMachineMismatches(hosts)[0]
	// After the operator loaded the page, an unrelated agent enrolls with
	// RUNNERHUB_PLACEMENT_DOMAIN_ID=box and commits before the action.
	if err := st.UpsertHost(ctx, core.Host{ID: "host-new", Name: "new", State: core.HostOnline, PlacementDomainID: "box"}); err != nil {
		t.Fatal(err)
	}
	if rr := adminSharedMachinePost(t, st, group.ID, `{"placementDomainId":"box"}`); rr.Code != http.StatusConflict {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	for _, id := range group.HostIDs {
		if h, _ := st.GetHost(ctx, id); h.PlacementDomainID != "" {
			t.Fatalf("%s moved despite refusal: %q", id, h.PlacementDomainID)
		}
	}
}

func TestSharedMachineActionSeesFingerprintChangeThatDissolvesGroup(t *testing.T) {
	st := sharedMachineTestStore(t)
	ctx := context.Background()
	hosts, _ := st.ListHosts(ctx)
	group := fleet.DetectSharedMachineMismatches(hosts)[0]
	// A heartbeat reports different evidence before the action commits.
	h, _ := st.GetHost(ctx, "host-android")
	h.MachineFingerprints = []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("f", 64)}}
	if err := st.UpsertHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if rr := adminSharedMachinePost(t, st, group.ID, `{}`); rr.Code != http.StatusNotFound {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := st.GetHost(ctx, "host-docker"); h.PlacementDomainID != "" {
		t.Fatalf("host-docker moved: %q", h.PlacementDomainID)
	}
}

func TestSharedMachineActionRechecksSuggestedDomainCollision(t *testing.T) {
	st := sharedMachineTestStore(t)
	ctx := context.Background()
	hosts, _ := st.ListHosts(ctx)
	group := fleet.DetectSharedMachineMismatches(hosts)[0]
	if fleet.DomainUsedOutsideGroup(hosts, group, group.SuggestedPlacementDomainID) {
		t.Fatal("fresh suggestion must be unused")
	}
	// An unrelated host takes the old suggestion; the server recomputes a
	// non-colliding default rather than merging with it.
	if _, err := st.SetHostPlacementDomain(ctx, "host-other", group.SuggestedPlacementDomainID); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret": {Name: "test-admin", Role: auth.RoleAdmin},
	}})}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/shared-machines/"+group.ID+"/placement-domain", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer admin-secret")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := st.GetHost(ctx, "host-docker"); h.PlacementDomainID == "" || h.PlacementDomainID == group.SuggestedPlacementDomainID {
		t.Fatalf("default domain collided with an unrelated host: %q", h.PlacementDomainID)
	}
}

// failingEditStore rejects the atomic operator write.
type failingEditStore struct{ *store.SQLite }

func (failingEditStore) UpsertHostWithPlacementDomain(context.Context, core.Host) error {
	return errors.New("disk full")
}

func (failingEditStore) UpdateHost(context.Context, string, func(*core.Host) error) (core.Host, error) {
	return core.Host{}, errors.New("disk full")
}

func TestHostPatchWithDomainIsAtomic(t *testing.T) {
	st := sharedMachineTestStore(t)
	ctx := context.Background()
	handler := (&Service{Store: failingEditStore{st}}).Handler()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/host-docker", strings.NewReader(`{"placementDomainId":"box","priority":7}`))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := st.GetHost(ctx, "host-docker"); h.Priority != 0 || h.PlacementDomainID != "" {
		t.Fatalf("failed PATCH committed partially: %+v", h)
	}
	audits, _ := st.ListAudit(ctx, 20)
	for _, a := range audits {
		if a.Action == "update_host" {
			t.Fatalf("failed PATCH must not be audited: %+v", a)
		}
	}
	// Success writes both fields and the audit event.
	handler = (&Service{Store: st}).Handler()
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/host-docker", strings.NewReader(`{"placementDomainId":"box","priority":7}`)))
	if h, _ := st.GetHost(ctx, "host-docker"); rr.Code != 200 || h.Priority != 7 || h.PlacementDomainID != "box" {
		t.Fatalf("status %d host=%+v", rr.Code, h)
	}
	audits, _ = st.ListAudit(ctx, 20)
	found := false
	for _, a := range audits {
		found = found || (a.Action == "update_host" && a.ResourceID == "host-docker")
	}
	if !found {
		t.Fatal("successful PATCH must be audited")
	}
}

// Domain edits must not commit between admission's host selection and its
// reservation write, both of which run under workerScheduleMu.
func TestPlacementDomainEditsWaitForWorkerAdmission(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, method, path, body string
	}{
		{"group action", http.MethodPost, "", `{}`},
		{"host PATCH", http.MethodPatch, "/api/v1/hosts/host-docker", `{"placementDomainId":"patched"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := sharedMachineTestStore(t) // fresh fixture per case
			svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
				"admin-secret": {Name: "test-admin", Role: auth.RoleAdmin},
			}})}
			path := tc.path
			if path == "" {
				hosts, _ := st.ListHosts(ctx)
				path = "/api/v1/hosts/shared-machines/" + fleet.DetectSharedMachineMismatches(hosts)[0].ID + "/placement-domain"
			}
			req := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer admin-secret")
			svc.workerScheduleMu.Lock() // simulate admission between selection and reservation
			done := make(chan int, 1)
			go func() {
				rr := httptest.NewRecorder()
				svc.Handler().ServeHTTP(rr, req)
				done <- rr.Code
			}()
			select {
			case code := <-done:
				svc.workerScheduleMu.Unlock()
				t.Fatalf("completed (%d) while admission held the schedule lock", code)
			case <-time.After(50 * time.Millisecond):
			}
			before, _ := st.GetHost(ctx, "host-docker")
			svc.workerScheduleMu.Unlock()
			if code := <-done; code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			after, _ := st.GetHost(ctx, "host-docker")
			if before.PlacementDomainID == after.PlacementDomainID {
				t.Fatalf("domain unchanged after the lock was released (%q)", after.PlacementDomainID)
			}
		})
	}
}
