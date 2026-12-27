package api

import (
	"context"
	"encoding/json"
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

func sharedMachineTestStore(t *testing.T) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	shared := []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("d", 64)}}
	for _, h := range []core.Host{
		{ID: "host-docker", Name: "compute", Provider: "docker", State: core.HostOnline, MachineFingerprints: shared},
		{ID: "host-android", Name: "builder-android", Provider: "process", State: core.HostOnline, MachineFingerprints: shared},
		{ID: "host-other", Name: "other", Provider: "docker", State: core.HostOnline,
			MachineFingerprints: []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("e", 64)}}},
		{ID: "host-retired", Name: "compute", Provider: "docker", State: core.HostArchived, MachineFingerprints: shared},
	} {
		if err := st.UpsertHost(context.Background(), h); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func TestSharedMachineFleetAlert(t *testing.T) {
	st := sharedMachineTestStore(t)
	hosts, _ := st.ListHosts(context.Background())
	alerts := detectServerFleetAlerts(hosts, nil, nil, nil, false, time.Now())
	if len(alerts) != 1 || alerts[0].Cause != "shared_machine_placement_domain" || !strings.HasPrefix(alerts[0].ID, "shared-machine:sm-") {
		t.Fatalf("alerts=%+v", alerts)
	}
	if alerts[0].Href != "#compute-section" {
		t.Fatalf("alert href must match the dashboard router, got %q", alerts[0].Href)
	}
	if !strings.Contains(alerts[0].Detail, "/api/v1/hosts/shared-machines/") || strings.Contains(alerts[0].Detail, "host-retired") {
		t.Fatalf("alert must name the explicit fix and ignore archived hosts: %s", alerts[0].Detail)
	}
	for i := range hosts {
		if hosts[i].State != core.HostArchived {
			hosts[i].PlacementDomainID = "compute-machine-01"
		}
	}
	if alerts := detectServerFleetAlerts(hosts, nil, nil, nil, false, time.Now()); len(alerts) != 0 {
		t.Fatalf("a shared domain resolves the alert: %+v", alerts)
	}
}

func TestSharedMachinePlacementDomainActionRequiresAdmin(t *testing.T) {
	st := sharedMachineTestStore(t)
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret":    {Name: "test-admin", Role: auth.RoleAdmin},
		"operator-secret": {Name: "test-operator", Role: auth.RoleOperator},
		"viewer-secret":   {Name: "test-viewer", Role: auth.RoleViewer},
	}})}
	handler := svc.Handler()
	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	rr := call(http.MethodGet, "/api/v1/hosts/shared-machines", "viewer-secret", "")
	var groups []fleet.SharedMachineGroup
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &groups) != nil || len(groups) != 1 || !groups[0].Mismatched {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
	group := groups[0]
	if strings.Join(group.HostIDs, ",") != "host-android,host-docker" {
		t.Fatalf("group=%+v", group)
	}
	hostsBody := call(http.MethodGet, "/api/v1/hosts", "viewer-secret", "")
	if hostsBody.Code != 200 || !strings.Contains(hostsBody.Body.String(), `"sharedMachine":{"id":"`+group.ID) {
		t.Fatalf("host view must carry the shared-machine warning: %s", hostsBody.Body.String())
	}
	// host-other reports another fingerprint than host-android, but only a
	// different provider makes the Compute page compare two hosts.
	var views []struct {
		ID       string   `json:"id"`
		Separate []string `json:"separateMachineHostIds"`
	}
	if err := json.Unmarshal(hostsBody.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	separate := map[string]string{}
	for _, v := range views {
		separate[v.ID] = strings.Join(v.Separate, ",")
	}
	if separate["host-other"] != "host-android" || separate["host-android"] != "host-other" || separate["host-docker"] != "" {
		t.Fatalf("separate machines=%v", separate)
	}
	// Viewers (and MCP, which reuses these routes) see only derived findings.
	for _, body := range []string{hostsBody.Body.String(), rr.Body.String()} {
		for _, secret := range []string{"machineFingerprints", strings.Repeat("d", 16), strings.Repeat("e", 16)} {
			if strings.Contains(body, secret) {
				t.Fatalf("response exposes fingerprint data %q: %s", secret, body)
			}
		}
	}

	path := "/api/v1/hosts/shared-machines/" + group.ID + "/placement-domain"
	if rr := call(http.MethodPost, path, "viewer-secret", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("viewer status %d", rr.Code)
	}
	if rr := call(http.MethodPost, path, "operator-secret", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("operator status %d", rr.Code)
	}
	if rr := call(http.MethodPost, "/api/v1/hosts/shared-machines/sm-unknown/placement-domain", "admin-secret", `{}`); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown group status %d", rr.Code)
	}
	if rr := call(http.MethodPost, path, "admin-secret", `{"placementDomainId":"`+strings.Repeat("x", 129)+`"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("oversized domain status %d", rr.Code)
	}
	if h, _ := st.GetHost(context.Background(), "host-docker"); h.PlacementDomainID != "" {
		t.Fatal("refused requests must not change hosts")
	}

	if rr := call(http.MethodPost, path, "admin-secret", `{"placementDomainId":" compute-machine-01 "}`); rr.Code != 200 {
		t.Fatalf("admin status %d %s", rr.Code, rr.Body.String())
	}
	for _, id := range []string{"host-docker", "host-android"} {
		if h, _ := st.GetHost(context.Background(), id); h.PlacementDomainID != "compute-machine-01" {
			t.Fatalf("%s domain=%q", id, h.PlacementDomainID)
		}
	}
	for _, id := range []string{"host-other", "host-retired"} {
		if h, _ := st.GetHost(context.Background(), id); h.PlacementDomainID != "" {
			t.Fatalf("%s must not be touched, domain=%q", id, h.PlacementDomainID)
		}
	}
	audits, _ := st.ListAudit(context.Background(), 10)
	n := 0
	for _, a := range audits {
		if a.Action == "assign_shared_machine_domain" && a.Actor == "test-admin" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want one audit event per host, got %d", n)
	}
	rr = call(http.MethodGet, "/api/v1/hosts/shared-machines", "viewer-secret", "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"mismatched":false`) {
		t.Fatalf("group should be consistent after the action: %s", rr.Body.String())
	}
}

func TestHostPatchStillSetsPlacementDomain(t *testing.T) {
	st := sharedMachineTestStore(t)
	handler := (&Service{Store: st}).Handler()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/host-docker", strings.NewReader(`{"placementDomainId":" box ","priority":3}`))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"placementDomainId":"box"`) {
		t.Fatalf("patch status %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := st.GetHost(context.Background(), "host-docker"); h.PlacementDomainID != "box" || h.Priority != 3 || len(h.MachineFingerprints) != 1 {
		t.Fatalf("host=%+v", h)
	}
}

func TestSharedMachineActionDefaultsToSuggestion(t *testing.T) {
	st := sharedMachineTestStore(t)
	svc := &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"admin-secret": {Name: "test-admin", Role: auth.RoleAdmin},
	}})}
	hosts, _ := st.ListHosts(context.Background())
	group := fleet.DetectSharedMachineMismatches(hosts)[0]
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/shared-machines/"+group.ID+"/placement-domain", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer admin-secret")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("status %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := st.GetHost(context.Background(), "host-android"); h.PlacementDomainID != group.SuggestedPlacementDomainID || !strings.HasPrefix(h.PlacementDomainID, "machine-") {
		t.Fatalf("domain=%q suggestion=%q", h.PlacementDomainID, group.SuggestedPlacementDomainID)
	}
}
