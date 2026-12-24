package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/store"
)

// profileService returns a service with a signed-in GitHub session, and a
// function that sends that session's runner profile requests.
func profileService(t *testing.T, st *store.SQLite) (*Service, func(configureRunnerProfileRequest) *httptest.ResponseRecorder) {
	t.Helper()
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/installations":
			_, _ = w.Write([]byte(`{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"}}]}`))
		case "/user/installations/7/repositories":
			_, _ = w.Write([]byte(`{"repositories":[{"id":10,"full_name":"acme/demo","private":true,"default_branch":"main"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)
	dir := t.TempDir()
	sessions, _ := json.Marshal(map[string]any{"version": 1, "sessions": map[string]any{"test-session": map[string]any{"login": "test", "token": "synthetic-token", "csrf": "synthetic-csrf", "expiresAt": time.Now().Add(time.Hour)}}})
	if err := os.WriteFile(filepath.Join(dir, "github-sessions.json"), sessions, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, githubauth.OwnerFileName), []byte("test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := githubauth.New(githubauth.Config{ClientID: "test", ClientSecret: "synthetic", AppSlug: "test", PublicURL: "http://runnerhub.test", APIURL: github.URL, StateDir: dir, HTTPClient: github.Client()})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHubAuth: manager}
	return svc, func(in configureRunnerProfileRequest) *httptest.ResponseRecorder {
		body, _ := json.Marshal(in)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/github/profile", bytes.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "test-session"})
		r.Header.Set("X-RunnerHub-CSRF", "synthetic-csrf")
		w := httptest.NewRecorder()
		svc.configureRunnerProfile(w, r)
		return w
	}
}

func TestProfileDisableValidationDoesNotMutateConfiguration(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	original := core.RunnerPool{TrustClass: core.TrustTrusted, ID: "pool-fast", Name: "fast", ScaleSetName: "runnerhub-fast", GitHubInstallationID: 7, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "demo"}, HostSelector: map[string]string{"fast": "true"}}
	if err := st.UpsertPool(context.Background(), original); err != nil {
		t.Fatal(err)
	}
	svc, send := profileService(t, st)
	listener, _ := svc.setScaleSetStatus(original.ID, "ready", "listener healthy")
	request := func(validateOnly bool) *httptest.ResponseRecorder {
		return send(configureRunnerProfileRequest{InstallationID: 7, Repository: "acme/demo", Name: "fast", Enabled: false, ValidateOnly: validateOnly})
	}
	preview := request(true)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview status=%d: %s", preview.Code, preview.Body.String())
	}
	stored, err := st.GetPool(context.Background(), original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, original) {
		t.Fatalf("validation changed pool: %+v", stored)
	}
	if got := svc.scaleSetStatuses[original.ID]; !reflect.DeepEqual(got, listener) {
		t.Fatalf("validation changed listener: %+v", got)
	}
	audit, err := st.ListAudit(context.Background(), 10)
	if err != nil || len(audit) != 0 {
		t.Fatalf("validation wrote audit events: %+v err=%v", audit, err)
	}
	var result struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &result); err != nil || !result.Valid {
		t.Fatalf("validation did not report valid disable: %s err=%v", preview.Body.String(), err)
	}
	applied := request(false)
	if applied.Code != http.StatusOK {
		t.Fatalf("disable status=%d: %s", applied.Code, applied.Body.String())
	}
	stored, err = st.GetPool(context.Background(), original.ID)
	if err != nil || !stored.ScaleSetDisabled || stored.GitHubInstallationID != 0 {
		t.Fatalf("explicit disable did not persist: %+v err=%v", stored, err)
	}
}

func TestProfileCanTargetHostOutsideItsSchedule(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	noon := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	st.Now = func() time.Time { return noon }
	host := core.Host{
		ID: "nights", Name: "nights", Provider: "docker", State: core.HostOnline, Tags: map[string]string{"fast": "true"},
		Capacity:             core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
		AvailabilitySchedule: &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"mon"}, Start: "22:00", End: "06:00"}}},
	}
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	svc, send := profileService(t, st)
	svc.Catalog = apiFakeCatalog{}
	request := func(validateOnly bool) (int, map[string]any) {
		w := send(configureRunnerProfileRequest{InstallationID: 7, Repository: "acme/demo", Name: "fast", Enabled: true, ValidateOnly: validateOnly,
			Tags: []string{"fast"}, MaxConcurrency: 1, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 1 << 30}})
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		return w.Code, out
	}
	const notice = "No matching host takes new work right now, so jobs will wait: nights is outside its availability schedule until Mon 2026-01-05 22:00 UTC"
	if code, out := request(true); code != 200 || out["valid"] != true || out["notice"] != notice {
		t.Fatalf("validate: %d %v", code, out)
	}
	if code, out := request(false); code != 202 || out["notice"] != notice {
		t.Fatalf("save: %d %v", code, out)
	}
	open := host
	open.ID, open.Name, open.AvailabilitySchedule = "open", "open", nil
	if err := st.UpsertHost(ctx, open); err != nil {
		t.Fatal(err)
	}
	if code, out := request(true); code != 200 || out["valid"] != true || out["notice"] != nil {
		t.Fatalf("notice although a host is open: %d %v", code, out)
	}
	// A closed host that is also drained, disabled or offline still blocks.
	if _, err := st.SetHostSchedulingDisabled(ctx, "open", true); err != nil {
		t.Fatal(err)
	}
	for _, state := range []core.HostState{core.HostDraining, core.HostOffline} {
		host.State = state
		if err := st.UpsertHost(ctx, host); err != nil {
			t.Fatal(err)
		}
		if code, out := request(true); code != 200 || out["valid"] != false {
			t.Fatalf("%s host accepted: %d %v", state, code, out)
		}
		if code, _ := request(false); code != 409 {
			t.Fatalf("%s host accepted: %d", state, code)
		}
	}
}
