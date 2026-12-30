package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
)

type fakeFirstConnect struct{ left, taken int }

func (f *fakeFirstConnect) Pending() bool { return f.left > 0 }
func (f *fakeFirstConnect) Take() bool {
	if f.left == 0 {
		return false
	}
	f.left--
	f.taken++
	return true
}

// firstConnectFixture is accessFixture with GitHub answers for installations.
func firstConnectFixture(t *testing.T, installations string, repositories map[int]string) (accessEnv, *fakeFirstConnect) {
	t.Helper()
	h := accessFixture(t)
	oauth, err := githubauth.New(githubauth.Config{
		ClientID: "Iv1.test", ClientSecret: "test", AppSlug: "runnerhub-test", PublicURL: "https://runnerhub.test", StateDir: h.dir,
		HTTPClient: &http.Client{Transport: mcpOAuthTransport(func(r *http.Request) (*http.Response, error) {
			status, body := 404, "{}"
			if r.URL.Path == "/user/installations" {
				status, body = 200, installations
				if body == "" {
					status = 500
				}
			}
			for id, repos := range repositories {
				if r.URL.Path == fmt.Sprintf("/user/installations/%d/repositories", id) {
					status, body = 200, repos
				}
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := &fakeFirstConnect{left: 1}
	h.svc.GitHubAuth, h.svc.FirstConnect = oauth, first
	h.svc.Auth = auth.New(auth.Config{APIKeys: auth.ParseKeys("admin-key:admin:ops"), SessionAuthenticator: oauth.Authenticate})
	h.Handler = h.svc.Handler()
	return h, first
}

func installationsJSON(selection string) string {
	return `{"installations":[{"id":7,"repository_selection":"` + selection + `","account":{"login":"acme","type":"Organization"}}]}`
}

const twoPrivateOnePublic = `{"repositories":[{"id":1,"full_name":"acme/app","private":true},{"id":2,"full_name":"acme/site","private":false},{"id":3,"full_name":"acme/api","private":true}]}`

func askFirstConnect(t *testing.T, h accessEnv) firstConnectResponse {
	t.Helper()
	rec := accessCall(h, "boss", "POST", "/api/v1/github/first-connect", "{}", true)
	var out firstConnectResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || out.Repositories == nil {
		t.Fatalf("first connect = %d %s", rec.Code, rec.Body)
	}
	return out
}

func TestFirstConnectReturnsPickedPrivateRepositoriesOnce(t *testing.T) {
	h, first := firstConnectFixture(t, installationsJSON("selected"), map[int]string{7: twoPrivateOnePublic})
	if out := askFirstConnect(t, h); !slices.Equal(out.Repositories, []string{"acme/app", "acme/api"}) || out.Reason != "" {
		t.Fatalf("got %+v", out)
	}
	if out := askFirstConnect(t, h); len(out.Repositories) != 0 || out.Reason != "used" || first.taken != 1 {
		t.Fatalf("second answer %+v, taken %d", out, first.taken)
	}
	if pools, _ := h.store.ListPools(t.Context()); len(pools) != 0 {
		t.Fatal("connected something itself")
	}
}

func TestFirstConnectSkipsArchivedRepositories(t *testing.T) {
	const repos = `{"repositories":[{"id":1,"full_name":"acme/old","private":true,"archived":true},{"id":2,"full_name":"acme/live","private":true}]}`
	h, _ := firstConnectFixture(t, installationsJSON("selected"), map[int]string{7: repos})
	if out := askFirstConnect(t, h); !slices.Equal(out.Repositories, []string{"acme/live"}) {
		t.Fatalf("got %+v", out)
	}
}

func TestFirstConnectLeavesTheChoiceToTheOwner(t *testing.T) {
	var many []string
	for i := range maxFirstConnect + 1 {
		many = append(many, fmt.Sprintf(`{"id":%d,"full_name":"acme/r%d","private":true}`, i+1, i))
	}
	for name, tc := range map[string]struct {
		installations, repositories, reason string
		taken                               int
	}{
		"all repositories":     {installationsJSON("all"), twoPrivateOnePublic, "all", 1},
		"unknown selection":    {installationsJSON(""), twoPrivateOnePublic, "all", 1},
		"many":                 {installationsJSON("selected"), `{"repositories":[` + strings.Join(many, ",") + `]}`, "many", 1},
		"not installed yet":    {`{"installations":[]}`, "", "", 0},
		"only public selected": {installationsJSON("selected"), `{"repositories":[{"id":2,"full_name":"acme/site","private":false}]}`, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			h, first := firstConnectFixture(t, tc.installations, map[int]string{7: tc.repositories})
			if out := askFirstConnect(t, h); len(out.Repositories) != 0 || out.Reason != tc.reason || first.taken != tc.taken {
				t.Fatalf("got %+v, taken %d", out, first.taken)
			}
		})
	}

	h, first := firstConnectFixture(t, installationsJSON("selected"), map[int]string{7: twoPrivateOnePublic})
	if err := h.store.UpsertPool(t.Context(), core.RunnerPool{ID: "pool-old", Name: "old"}); err != nil {
		t.Fatal(err)
	}
	if out := askFirstConnect(t, h); len(out.Repositories) != 0 || out.Reason != "used" || first.taken != 1 {
		t.Fatalf("an existing RunnerHub was changed: %+v", out)
	}
}

func TestFirstConnectKeepsThePermissionWhenGitHubFails(t *testing.T) {
	h, first := firstConnectFixture(t, "", nil)
	rec := accessCall(h, "boss", "POST", "/api/v1/github/first-connect", "{}", true)
	if rec.Code != http.StatusBadGateway || first.taken != 0 {
		t.Fatalf("got %d %s, taken %d", rec.Code, rec.Body, first.taken)
	}
}

func TestOnlyTheOwnersSessionCanFirstConnect(t *testing.T) {
	h, first := firstConnectFixture(t, installationsJSON("selected"), map[int]string{7: twoPrivateOnePublic})
	for who, csrf := range map[string]bool{"viewer": true, "operator": true, "admin": true, "admin-key": true, "nobody": true, "boss": false} {
		rec := accessCall(h, who, "POST", "/api/v1/github/first-connect", "{}", csrf)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s", who, rec.Code, rec.Body)
		}
	}
	// Following a link changes nothing.
	if rec := accessCall(h, "boss", "GET", "/api/v1/github/first-connect", "", false); rec.Code == 200 && strings.Contains(rec.Body.String(), "acme") {
		t.Errorf("GET = %d %s", rec.Code, rec.Body)
	}
	if first.taken != 0 {
		t.Fatal("permission used")
	}
	for who, want := range map[string]bool{"boss": true, "admin": false, "viewer": false, "nobody": false, "admin-key": false} {
		rec := accessCall(h, who, "GET", "/auth/github/status", "", false)
		if got := strings.Contains(rec.Body.String(), `"firstConnect":true`); got != want {
			t.Errorf("%s sees firstConnect %v: %s", who, got, rec.Body)
		}
	}
}

func TestReturnFromInstallingTellsTheRecovery(t *testing.T) {
	h, _ := firstConnectFixture(t, installationsJSON("selected"), nil)
	for id, want := range map[string]bool{"8": false, "7": true} {
		h.svc.installationReturned.Store(false)
		rec := accessCall(h, "boss", "GET", "/auth/github/setup?setup_action=install&installation_id="+id, "", false)
		if got := h.svc.installationReturned.Load(); got != want {
			t.Errorf("installation %s: returned=%v (%d %s)", id, got, rec.Code, rec.Body)
		}
	}
}
