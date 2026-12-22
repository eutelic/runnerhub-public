//go:build !localtest

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestFailedDeployerRepairEvidenceSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.sqlite")
	open := func() (*store.SQLite, *Service) {
		t.Helper()
		db, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return db, &Service{
			Store: db,
			Auth:  auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:root")}),
		}
	}
	read := func(svc *Service, id string) store.Operation {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/operations/"+id, nil)
		req.Header.Set("Authorization", "Bearer admin")
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("read repair: %d %s", rec.Code, rec.Body.String())
		}
		var op store.Operation
		if err := json.Unmarshal(rec.Body.Bytes(), &op); err != nil {
			t.Fatal(err)
		}
		return op
	}

	db, svc := open()
	// An empty bootstrap directory makes repair fail before contacting a host.
	svc.DeployerBootstrap = &deployer.BootstrapManager{Root: t.TempDir()}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployer/repair", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	id := rec.Header().Get(operationIDHeader)
	if rec.Code != http.StatusConflict || id == "" {
		t.Fatalf("repair: %d id=%q %s", rec.Code, id, rec.Body.String())
	}
	before := read(svc, id)
	if before.ID != id || before.State != "failed" || before.StartedAt.IsZero() || before.EndedAt == nil || before.EndedAt.IsZero() ||
		len(before.Events) != 2 || before.Events[0].Step != "deployer-repair-running" ||
		before.Events[1].Step != "deployer-repair-failed" ||
		!before.Events[0].At.Equal(before.StartedAt) || !before.Events[1].At.Equal(*before.EndedAt) {
		t.Fatalf("unexpected repair evidence: %+v", before)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, restarted := open()
	defer reopened.Close()
	if after := read(restarted, id); !reflect.DeepEqual(after, before) {
		t.Fatalf("repair changed across restart: before=%+v after=%+v", before, after)
	}
}
