package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/readiness"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/web"
)

func TestReadyzReportsBrokenDatabaseWhileHealthzStaysLive(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	newHandler := func() http.Handler {
		ready := readiness.New(st.ProbeReadWrite)
		ready.Loop("reconciler", time.Minute)()
		svc := &Service{Store: st, Readiness: ready,
			Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("key:admin:test")})}
		return svc.Handler()
	}
	get := func(h http.Handler, path string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}

	// A planned drain is not a fault: the deployer checks readiness while
	// admissions are still paused.
	if err := st.SetMaintenance(t.Context(), store.MaintenanceState{Paused: true, Generation: "mnt-1"}); err != nil {
		t.Fatal(err)
	}
	if code, body := get(newHandler(), "/readyz"); code != 200 || body != `{"status":"ready"}` {
		t.Fatalf("paused readyz: %d %s", code, body)
	}

	for _, supported := range []bool{true, false} {
		svc := &Service{Store: st}
		if supported {
			svc.Readiness = readiness.New(st.ProbeReadWrite)
		}
		out, err := svc.maintenanceSnapshot(t.Context())
		if err != nil || out["readinessSupported"] != supported {
			t.Fatalf("readinessSupported=%v err=%v, want %v", out["readinessSupported"], err, supported)
		}
	}

	_ = st.Close()
	h := newHandler() // A new checker has no cached result.
	if code, body := get(h, "/readyz"); code != 503 || body != `{"status":"unready"}` {
		t.Fatalf("broken database readyz: %d %s", code, body)
	}
	if code, body := get(h, "/healthz"); code != 200 || body != `{"status":"ok"}` {
		t.Fatalf("healthz must stay live: %d %s", code, body)
	}
}

// The deployer tells a control plane older than /readyz from a proxy by this
// answer, so it must stay the same for paths that do not exist.
func TestUnknownPathAnswerIsRecognizable(t *testing.T) {
	for name, static := range map[string]http.Handler{"dashboard": web.Handler(), "API only": nil} {
		rec := httptest.NewRecorder()
		(&Service{Static: static}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz-before-it-existed", nil))
		if rec.Code != http.StatusNotFound || rec.Body.String() != "404 page not found\n" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: %d %q %v", name, rec.Code, rec.Body.String(), rec.Header())
		}
	}
}
