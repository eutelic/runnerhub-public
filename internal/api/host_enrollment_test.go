package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
)

func TestParseHostEnrollment(t *testing.T) {
	for value, want := range map[string]bool{"": false, "admin": false, " Owner ": true} {
		if got, err := ParseHostEnrollment(value); err != nil || got != want {
			t.Errorf("%q = %v %v", value, got, err)
		}
	}
	for _, value := range []string{"owners", "true", "none"} {
		if _, err := ParseHostEnrollment(value); err == nil {
			t.Errorf("%q was accepted", value)
		}
	}
}

func TestOwnerOnlyEnrollmentCoversEveryStep(t *testing.T) {
	h := accessFixture(t)
	const token = "0123456789abcdef"
	hub, err := agenthub.New(h.store, token, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	// Past the authorization check every request below is invalid (400), or
	// has no scanner (503), so no machine is contacted.
	h.svc.Hub, h.svc.MachineBootstrapURL = hub, "https://runnerhub.test"
	h.svc.MachineBootstrap = bootstrapAttempt(func(machinebootstrap.Request, string) (core.Host, error) {
		t.Error("a machine was contacted")
		return core.Host{}, nil
	})
	paths := map[string]int{
		"/api/v1/hosts/bootstrap":            http.StatusBadRequest,
		"/api/v1/hosts/bootstrap-operations": http.StatusBadRequest,
		"/api/v1/hosts/ssh-fingerprints":     http.StatusServiceUnavailable,
	}
	check := func(allowed map[string]bool) {
		t.Helper()
		for path, passed := range paths {
			for who, ok := range allowed {
				want := passed
				if !ok {
					want = http.StatusForbidden
				}
				if rec := accessCall(h, who, "POST", path, "{}", true); rec.Code != want {
					t.Errorf("owner-only=%v: %s as %s = %d %s, want %d", h.svc.OwnerOnlyEnrollment, path, who, rec.Code, rec.Body, want)
				}
			}
			// A signed-out request with no credential never gets this far.
			if rec := accessCall(h, "nobody", "POST", path, "{}", true); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s signed out = %d", path, rec.Code)
			}
		}
	}
	check(map[string]bool{"viewer": false, "operator": false, "admin": true, "boss": true, "admin-key": true})
	h.svc.OwnerOnlyEnrollment = true
	check(map[string]bool{"viewer": false, "operator": false, "admin": false, "boss": true, "admin-key": true})

	// A trusted proxy's admin and a handler without middleware.
	for name, tc := range map[string]struct {
		p    auth.Principal
		want bool
	}{
		"trusted-proxy admin": {auth.Principal{Name: "alice", Role: auth.RoleAdmin}, true},
		"MCP device":          {auth.Principal{Name: "mcp:x", Role: auth.RoleAdmin, MCP: true}, false},
		"nobody":              {auth.Principal{}, false},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		rec := httptest.NewRecorder()
		if got := h.svc.hostEnrollmentAllowed(rec, r.WithContext(auth.WithPrincipal(r.Context(), tc.p)), "test"); got != tc.want {
			t.Errorf("%s allowed = %v", name, got)
		}
	}

	// The shared token is an operator secret, so agents holding it still join.
	if _, err := hub.Enroll(t.Context(), token, agent.EnrollRequest{Name: "local", Provider: "docker"}); err != nil {
		t.Errorf("shared token: %v", err)
	}

	// The dashboard learns about the setting only once signed in.
	for who, want := range map[string]bool{"admin": true, "boss": true, "nobody": false} {
		rec := accessCall(h, who, "GET", "/auth/github/status", "", false)
		if got := strings.Contains(rec.Body.String(), `"ownerOnlyEnrollment":true`); got != want {
			t.Errorf("status for %s = %s", who, rec.Body)
		}
	}
}

func TestOwnerSeesHostsOfFormerAdmins(t *testing.T) {
	h := accessFixture(t)
	for id, host := range map[string]core.Host{
		"mine":     {EnrolledBy: "github:boss"},
		"current":  {EnrolledBy: "github:admin"},
		"demoted":  {EnrolledBy: "github:viewer", SchedulingDisabled: true},
		"gone":     {EnrolledBy: "github:gone"},
		"archived": {EnrolledBy: "github:gone", State: core.HostArchived},
		"renewed":  {EnrolledBy: "github:boss", RenewedBy: "github:gone"},
		"key-then": {EnrolledBy: "ops", RenewedBy: "github:gone"},
		"by-gone":  {EnrolledBy: "github:gone", RenewedBy: "github:boss"},
		"fine":     {EnrolledBy: "github:boss", RenewedBy: "ops"},
		"token":    {},
		"key":      {EnrolledBy: "ops"},
	} {
		host.ID, host.Name, host.Provider = id, id, "docker"
		if host.State == "" {
			host.State = core.HostOnline
		}
		if err := h.store.UpsertHost(t.Context(), host); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/v1/access-grants/hosts"
	list := func() map[string]enrolledHostReview {
		t.Helper()
		rec := accessCall(h, "boss", "GET", path, "", false)
		var hosts []enrolledHostReview
		if err := json.Unmarshal(rec.Body.Bytes(), &hosts); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("list = %d %s", rec.Code, rec.Body)
		}
		out := map[string]enrolledHostReview{}
		for _, host := range hosts {
			out[host.ID] = host
		}
		return out
	}
	got := list()
	if len(got) != 5 || got["gone"].AdminAccess != "no" || got["demoted"].AdminAccess != "no" || !got["demoted"].SchedulingDisabled || got["gone"].EnrolledBy != "github:gone" ||
		got["renewed"].AdminAccess != "no" || got["renewed"].RenewedBy != "github:gone" || got["key-then"].AdminAccess != "no" || got["by-gone"].AdminAccess != "no" {
		t.Fatalf("hosts = %+v", got)
	}
	if rec := accessCall(h, "boss", "DELETE", "/api/v1/access-grants/grant-admin", "", true); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if got := list(); len(got) != 6 || got["current"].AdminAccess != "no" {
		t.Fatalf("after removing the grant: %+v", got)
	}
	for _, who := range []string{"viewer", "operator", "admin-key"} {
		if rec := accessCall(h, who, "GET", path, "", false); rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d", who, rec.Code)
		}
	}
}

// The proxy signs in every request of the browser, also those another website
// makes it send. One of them could enroll that website's machine.
func TestCrossSiteRequestThroughSignInProxyCannotEnroll(t *testing.T) {
	h := accessFixture(t)
	h.svc.OwnerOnlyEnrollment = true
	h.svc.Auth = auth.New(auth.Config{TrustOIDCHeaders: true, PublicURL: "http://runnerhub.test"})
	handler := h.svc.Handler()
	for origin, passed := range map[string]bool{"https://evil.example": false, "http://runnerhub.test": true, "": true} {
		for _, path := range []string{"/api/v1/hosts/bootstrap", "/api/v1/hosts/bootstrap-operations", "/api/v1/hosts/ssh-fingerprints", "/api/v1/maintenance/pause"} {
			// The proxy rewrote Host. A page can send text/plain without asking.
			r := httptest.NewRequest("POST", "http://127.0.0.1:8080"+path, strings.NewReader("{}"))
			r.Header.Set("X-RunnerHub-User", "alice")
			r.Header.Set("X-RunnerHub-Role", "admin")
			r.Header.Set("Content-Type", "text/plain")
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r.WithContext(auth.WithTrustedOIDCProxy(r.Context())))
			if (rec.Code != http.StatusForbidden) != passed || rec.Code == http.StatusUnauthorized {
				t.Errorf("%s from %q = %d %s, want passed %v", path, origin, rec.Code, rec.Body, passed)
			}
		}
	}
}
