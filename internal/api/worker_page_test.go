package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func getWorkerPage(t *testing.T, h http.Handler, path string) (ids []string, next string) {
	t.Helper()
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, res.Code, res.Body)
	}
	var workers []core.Worker
	if err := json.Unmarshal(res.Body.Bytes(), &workers); err != nil {
		t.Fatal(err)
	}
	for _, w := range workers {
		ids = append(ids, w.ID)
	}
	if link := res.Header().Get("Link"); link != "" {
		target, ok := strings.CutSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
		if !ok {
			t.Fatalf("unexpected Link %q", link)
		}
		next = target
	}
	return ids, next
}

func TestWorkerListPagesWithStableOrder(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	var all, live, poolA []string
	put := func(i int) {
		w := core.Worker{ID: fmt.Sprintf("w-%02d", i*7%23), PoolID: "pool a&b", State: core.WorkerDeleted, UpdatedAt: now}
		if i%2 == 0 {
			w.State = core.WorkerBusy
		}
		if i%3 == 0 {
			w.PoolID = "other"
		}
		if err := db.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 23 {
		put(i)
		id := fmt.Sprintf("w-%02d", i*7%23)
		all = append(all, id)
		if i%2 == 0 {
			live = append(live, id)
		}
		if i%3 != 0 {
			poolA = append(poolA, id)
		}
	}
	slices.Sort(all)
	slices.Sort(live)
	slices.Sort(poolA)
	for name, st := range map[string]store.Store{"sqlite": db, "other store": hideRecentWorkerStore{Store: db}} {
		h := (&Service{Store: st}).Handler()
		for _, tc := range []struct {
			query string
			want  []string
		}{
			{"", all},
			{"pool=" + url.QueryEscape("pool a&b"), poolA},
			{"excludeDeleted=true", live},
			{"window=7d", all},
		} {
			// Without limit, clients from before paging keep getting everything.
			full, next := getWorkerPage(t, h, "/api/v1/workers?"+tc.query)
			slices.Sort(full)
			if next != "" || !slices.Equal(full, tc.want) {
				t.Fatalf("%s %q without limit: %v next=%q", name, tc.query, full, next)
			}
			var got []string
			for path := "/api/v1/workers?limit=4&" + tc.query; path != ""; {
				ids, next := getWorkerPage(t, h, path)
				if len(ids) > 4 || (next != "" && len(ids) != 4) {
					t.Fatalf("%s %q: page %v next=%q", name, tc.query, ids, next)
				}
				got = append(got, ids...)
				path = next
				// Every worker changes between two pages, which moves it to the
				// front of the history.
				for i := range 23 {
					put(i)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s %q: got %v, want %v", name, tc.query, got, tc.want)
			}
		}
		// The last page is not announced as cut when it is exactly full.
		if ids, next := getWorkerPage(t, h, "/api/v1/workers?limit=23"); len(ids) != 23 || next != "" {
			t.Errorf("%s: full last page: %d workers, next=%q", name, len(ids), next)
		}
	}
}

func TestWorkerListRejectsInvalidPaging(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := (&Service{Store: db}).Handler()
	for _, query := range []string{"limit=0", "limit=-1", "limit=1001", "limit=", "limit=ten", "after=w-1", "excludeDeleted=true&limit=0"} {
		res := httptest.NewRecorder()
		h.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/workers?"+query, nil))
		if res.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, res.Code)
		}
	}
}

// noFullHistoryStore fails on any read of all workers ever recorded.
type noFullHistoryStore struct{ *store.SQLite }

func (noFullHistoryStore) ListWorkers(context.Context) ([]core.Worker, error) {
	return nil, errors.New("read the full worker history")
}

func TestHostReadsDoNotLoadFullHistory(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.UpsertHost(t.Context(), core.Host{ID: "h", Provider: "docker", State: core.HostOnline, LastSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := range 130 {
		w := core.Worker{ID: fmt.Sprintf("w-%03d", i), HostID: "h", ProviderID: "docker", ProviderHandle: "c", State: core.WorkerDeleted, UpdatedAt: now.Add(time.Duration(i) * time.Second)}
		if i == 0 {
			w.State = core.WorkerBusy
		}
		if i%2 == 1 {
			w.HostID = "elsewhere"
		}
		if err := db.UpsertWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: noFullHistoryStore{db}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:local")})}
	get := func(path string, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer admin")
		res := httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, res.Code, res.Body)
		}
		if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	var update AgentUpdatePreflight
	get("/api/v1/hosts/h/agent-update-preflight", &update)
	if update.ActiveWorkers != 1 {
		t.Errorf("active workers = %d, want the oldest worker, which is still busy", update.ActiveWorkers)
	}
	var diagnostics mcpHostDiagnosticsResponse
	get("/api/v1/mcp/hosts/h/diagnostics", &diagnostics)
	if got := diagnostics.RecentWorkers; len(got) != 10 || got[0].WorkerID != "w-128" || got[9].WorkerID != "w-110" {
		t.Errorf("recent workers: %+v", got)
	}
}
