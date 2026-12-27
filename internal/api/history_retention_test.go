package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

// History may only be deleted once nothing here can read it any more.
func TestHistoryRetentionExceedsEveryWindow(t *testing.T) {
	const rerun = store.CIWorkflowRunRerunWindow
	windows := []time.Duration{telemetry.ResourceHistoryMaxAge}
	for _, w := range latencyWindows {
		windows = append(windows, w.Duration)
	}
	for _, name := range []string{"7d", "30d", "90d"} {
		_, w, err := parseCIEfficiencyWindow(name)
		if err != nil {
			t.Fatal(err)
		}
		windows = append(windows, w+rerun)
	}
	for _, w := range windows {
		if w+workerWindowSkewMargin >= store.MinHistoryRetention {
			t.Errorf("records of the last %v are read, but may be deleted after %v", w, store.MinHistoryRetention)
		}
	}
}

func TestWorkerHistoryReportsRetention(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for age, want := range map[time.Duration]any{0: nil, -1: nil, 200 * 24 * time.Hour: 200.0} {
		s := &Service{Store: st, HistoryRetention: age}
		w := httptest.NewRecorder()
		s.workerHistory(w, httptest.NewRequest(http.MethodGet, "/api/v1/workers/history", strings.NewReader("")))
		var page map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != 200 || page["retentionDays"] != want {
			t.Errorf("%v: %d %v %v", age, w.Code, page, err)
		}
	}
}

func TestWorkerHistoryReportsHeldBackRetention(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := func(st store.Store, age time.Duration, heldBack any) {
		t.Helper()
		w := httptest.NewRecorder()
		(&Service{Store: st, HistoryRetention: age}).workerHistory(w, httptest.NewRequest(http.MethodGet, "/api/v1/workers/history", nil))
		var page map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != 200 || page["retentionHeldBack"] != heldBack {
			t.Fatalf("%d %v %v", w.Code, page, err)
		}
	}
	const age = 200 * 24 * time.Hour
	now := time.Now()
	want(st, age, true)
	storetest.Listened(t, st, now, store.HistoryListening-time.Hour)
	want(st, age, true)
	want(st, 0, nil)
	storetest.Listened(t, st, now.AddDate(-1, 0, 0), 0) // A new period.
	storetest.Listened(t, st, now, store.HistoryListening)
	want(st, age, nil)
	want(struct{ store.Store }{st}, age, true)
}
