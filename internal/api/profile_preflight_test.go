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

func TestProfileDisableValidationDoesNotMutateConfiguration(t *testing.T) {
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
	defer github.Close()
	dir := t.TempDir()
	sessions, _ := json.Marshal(map[string]any{"version": 1, "sessions": map[string]any{"test-session": map[string]any{"login": "test", "token": "synthetic-token", "csrf": "synthetic-csrf", "expiresAt": time.Now().Add(time.Hour)}}})
	if err := os.WriteFile(filepath.Join(dir, "github-sessions.json"), sessions, 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := githubauth.New(githubauth.Config{ClientID: "test", ClientSecret: "synthetic", AppSlug: "test", PublicURL: "http://runnerhub.test", APIURL: github.URL, StateDir: dir, HTTPClient: github.Client()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	original := core.RunnerPool{TrustClass: core.TrustTrusted, ID: "pool-fast", Name: "fast", ScaleSetName: "runnerhub-fast", GitHubInstallationID: 7, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "demo"}, HostSelector: map[string]string{"fast": "true"}}
	if err := st.UpsertPool(context.Background(), original); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, GitHubAuth: manager}
	listener, _ := svc.setScaleSetStatus(original.ID, "ready", "listener healthy")
	request := func(validateOnly bool) *httptest.ResponseRecorder {
		body, _ := json.Marshal(configureRunnerProfileRequest{InstallationID: 7, Repository: "acme/demo", Name: "fast", Enabled: false, ValidateOnly: validateOnly})
		r := httptest.NewRequest(http.MethodPost, "/api/v1/github/profile", bytes.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "test-session"})
		r.Header.Set("X-RunnerHub-CSRF", "synthetic-csrf")
		w := httptest.NewRecorder()
		svc.configureRunnerProfile(w, r)
		return w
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
