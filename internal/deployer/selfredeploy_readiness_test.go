package deployer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eutelic/runnerhub/internal/readiness"
)

type answer struct {
	code int
	body string
}

const signInPage = "<html>Sign in</html>"

var (
	readyAnswer   = answer{http.StatusOK, `{"status":"ready"}`}
	unreadyAnswer = answer{http.StatusServiceUnavailable, `{"status":"unready"}`}
)

// controlFake is a control plane that serves /readyz. Each readiness request
// gets the next answer and the last one repeats. A nil slice is a control
// plane older than /readyz.
type controlFake struct {
	maintenanceFake
	answers     []answer
	readyCalls  atomic.Int32
	maintenance func(w http.ResponseWriter, call int32) bool // true when it answered
	statusCalls atomic.Int32
	deployed    atomic.Bool

	proxied             bool  // Leave RunnerHub's headers off /readyz answers.
	capabilityVaries    bool  // Advertise readiness only as the next two say.
	supportFrom         int32 // First post-deploy maintenance answer that does.
	supportBeforeDeploy bool
}

func (c *controlFake) advertises() bool {
	if !c.capabilityVaries {
		return true
	}
	if !c.deployed.Load() {
		return c.supportBeforeDeploy
	}
	return c.supportFrom > 0 && c.statusCalls.Add(1) >= c.supportFrom
}

func (c *controlFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/login":
		_, _ = io.WriteString(w, `{"status":"ready"}`) // Following a redirect would pass.
	case r.URL.Path == "/readyz" && c.answers != nil:
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "readiness probe sent the maintenance credential", http.StatusTeapot)
			return
		}
		a := c.answers[min(int(c.readyCalls.Add(1)), len(c.answers))-1]
		if a.code == http.StatusFound {
			w.Header().Set("Location", "/login")
		}
		if !c.proxied {
			w.Header().Set("X-Frame-Options", "DENY")
		}
		w.WriteHeader(a.code)
		_, _ = io.WriteString(w, a.body)
	case r.URL.Path == "/api/v1/maintenance" && c.deployed.Load() && c.maintenance != nil && c.maintenance(w, c.statusCalls.Add(1)):
	case r.URL.Path == "/api/v1/maintenance" && c.answers != nil:
		rec := httptest.NewRecorder()
		c.serve(rec, r)
		var state map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &state)
		if c.advertises() {
			state["readinessSupported"] = true
		}
		_ = json.NewEncoder(w).Encode(state)
	default:
		if r.URL.Path == "/healthz" {
			c.deployed.Store(true) // The deployer asks for health only after the update.
		}
		c.serve(w, r)
	}
}

func (c *controlFake) redeploy(t *testing.T, want string) deploymentRecord {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	s := &Service{Policy: selfPolicy(t, srv.URL), TrueNAS: &fakeTrueNAS{},
		MaintenanceToken: "trusted-admin-key", AuditPath: filepath.Join(t.TempDir(), "audits.jsonl")}
	// Three readiness probes take at least four seconds. Leave room for
	// scheduling delays without extending tests that exercise expiry.
	if want == "success" {
		target := s.Policy.targets["runnerhub"]
		target.TimeoutSeconds = 20
		s.Policy.targets["runnerhub"] = target
	}
	if rec := requestSelfRedeploy(s.Handler()); rec.Code != http.StatusAccepted {
		t.Fatalf("request %d: %s", rec.Code, rec.Body.String())
	}
	pollSelfResult(t, s, want)
	rec, err := s.readSelfStatus("runnerhub")
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if resumed := want == "success"; c.paused == resumed || (c.resumeCount == 1) != resumed {
		t.Fatalf("result %s but paused=%v resumes=%d", want, c.paused, c.resumeCount)
	}
	return rec
}

func TestSelfRedeployResumesOnlyAfterReady(t *testing.T) {
	t.Parallel()
	c := &controlFake{answers: []answer{{http.StatusServiceUnavailable, `{"status":"starting"}`}, readyAnswer}}
	c.redeploy(t, "success")
	if c.readyCalls.Load() != 2 {
		t.Fatalf("readiness checks=%d, want 2", c.readyCalls.Load())
	}
}

// The control plane said it serves /readyz, so nothing but its own ready
// answer may resume CI, whatever a proxy returns and in whatever order.
func TestSelfRedeployNeverTrustsOtherReadinessAnswers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answers []answer
		detail  string
	}{
		"unready":               {[]answer{unreadyAnswer}, "/readyz reports unready"},
		"unready then 403":      {[]answer{unreadyAnswer, {http.StatusForbidden, "denied"}}, "HTTP 403 that is not from RunnerHub"},
		"unready then 404":      {[]answer{unreadyAnswer, {http.StatusNotFound, "not found"}}, "HTTP 404 that is not from RunnerHub"},
		"unready then HTML 200": {[]answer{unreadyAnswer, {http.StatusOK, signInPage}}, "HTTP 200 that is not from RunnerHub"},
		"unready then redirect": {[]answer{unreadyAnswer, {http.StatusFound, ""}}, "HTTP 302 that is not from RunnerHub"},
		"redirect":              {[]answer{{http.StatusFound, ""}}, "without sign-in or redirects"},
		"HTML 200":              {[]answer{{http.StatusOK, signInPage}}, "HTTP 200 that is not from RunnerHub"},
		"unauthorized":          {[]answer{{http.StatusUnauthorized, ""}}, "HTTP 401"},
		"method not allowed":    {[]answer{{http.StatusMethodNotAllowed, ""}}, "HTTP 405"},
		"200 with unready body": {[]answer{{http.StatusOK, unreadyAnswer.body}}, "HTTP 200 that is not from RunnerHub"},
		"503 with ready body":   {[]answer{{http.StatusServiceUnavailable, readyAnswer.body}}, "HTTP 503 that is not from RunnerHub"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := (&controlFake{answers: tc.answers}).redeploy(t, "recovery_required")
			if !strings.Contains(rec.Detail, tc.detail) || !strings.Contains(rec.Detail, "admission remains paused") {
				t.Fatalf("detail=%q, want %q", rec.Detail, tc.detail)
			}
		})
	}
}

// A proxy error is transient if RunnerHub itself later answers ready.
func TestSelfRedeployRecoversFromTransientProxyErrors(t *testing.T) {
	t.Parallel()
	(&controlFake{answers: []answer{{http.StatusBadGateway, ""}, readyAnswer}}).redeploy(t, "success")
}

func TestSelfRedeployOldControlPlaneUsesHealthOnly(t *testing.T) {
	t.Parallel()
	(&controlFake{}).redeploy(t, "success")
}

// An unreadable or unrelated maintenance answer must not pass for an old
// control plane, which answers with the paused generation.
func TestSelfRedeployNeedsAuthenticatedProofOfOldControlPlane(t *testing.T) {
	t.Parallel()
	for name, a := range map[string]answer{
		"sign-in page":  {http.StatusOK, signInPage},
		"unrelated":     {http.StatusOK, `{}`},
		"forbidden":     {http.StatusForbidden, ""},
		"broken server": {http.StatusInternalServerError, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &controlFake{maintenance: func(w http.ResponseWriter, _ int32) bool {
				w.WriteHeader(a.code)
				_, _ = io.WriteString(w, a.body)
				return true
			}}
			rec := c.redeploy(t, "recovery_required")
			if !strings.Contains(rec.Detail, "maintenance state could not be read") {
				t.Fatalf("detail=%q", rec.Detail)
			}
		})
	}
	t.Run("recovers", func(t *testing.T) {
		t.Parallel()
		c := &controlFake{maintenance: func(w http.ResponseWriter, call int32) bool {
			if call == 1 {
				w.WriteHeader(http.StatusBadGateway)
			}
			return call == 1
		}}
		c.redeploy(t, "success")
	})
}

// The deployer and the control plane must agree on the wire format.
func TestDeployerAcceptsRealReadinessHandler(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(readiness.New(func(ctx context.Context) error { return nil }))
	defer srv.Close()
	got, err := (&Service{}).readReadiness(t.Context(), srv.URL)
	if err != nil || !got.ready() || !got.fromReadinessEndpoint() {
		t.Fatalf("answer=%+v err=%v", got, err)
	}
}

// oldControl answers /readyz as a control plane from before it existed: the
// dashboard's plain 404 with the API's security headers.
var oldControl = answer{http.StatusNotFound, "404 page not found\n"}

// One answer without the capability proves nothing: it may come from the old
// container still stopping. CI must never resume on it while anything else
// shows that the new control plane is there and not ready.
func TestSelfRedeployMissingCapabilityIsNotProofOfOldVersion(t *testing.T) {
	t.Parallel()
	starting := answer{http.StatusServiceUnavailable, `{"status":"starting"}`}
	proxy404 := answer{http.StatusNotFound, "404 page not found\n"}
	for name, tc := range map[string]struct {
		answers     []answer
		supportFrom int32 // First post-deploy maintenance answer with the field; 0 for never.
		proxied     bool  // /readyz answers lack RunnerHub's headers.
		want        string
	}{
		"missing then present, unready":       {[]answer{unreadyAnswer}, 2, false, "recovery_required"},
		"missing then present, 404":           {[]answer{oldControl}, 2, false, "recovery_required"},
		"missing then present, becomes ready": {[]answer{oldControl, starting, readyAnswer}, 2, false, "success"},
		"never present, but ready":            {[]answer{starting, readyAnswer}, 0, false, "success"},
		"503 then 404":                        {[]answer{starting, oldControl}, 0, false, "recovery_required"},
		"unready":                             {[]answer{unreadyAnswer}, 0, false, "recovery_required"},
		"403":                                 {[]answer{{http.StatusForbidden, "denied"}}, 0, true, "recovery_required"},
		"redirect":                            {[]answer{{http.StatusFound, ""}}, 0, true, "recovery_required"},
		"HTML 200":                            {[]answer{{http.StatusOK, signInPage}}, 0, true, "recovery_required"},
		"HTML 404":                            {[]answer{{http.StatusNotFound, signInPage}}, 0, true, "recovery_required"},
		"proxy's own plain 404":               {[]answer{proxy404}, 0, true, "recovery_required"},
		"502 then genuine old version":        {[]answer{{http.StatusBadGateway, ""}, oldControl}, 0, false, "success"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &controlFake{answers: tc.answers, proxied: tc.proxied, supportFrom: tc.supportFrom, capabilityVaries: true}
			c.redeploy(t, tc.want)
			if c.readyCalls.Load() == 0 {
				t.Fatal("/readyz was never asked")
			}
		})
	}
}

// Before the update a newer version advertised the capability; the older one
// rolled back to does not, and must still be able to resume CI.
func TestSelfRedeployRollbackToOldControlPlane(t *testing.T) {
	t.Parallel()
	c := &controlFake{answers: []answer{oldControl}, capabilityVaries: true, supportBeforeDeploy: true}
	c.redeploy(t, "success")
}
