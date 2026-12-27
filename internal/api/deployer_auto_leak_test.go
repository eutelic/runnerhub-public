package api

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

type leakTokens struct{ err error }

func (s leakTokens) Token(context.Context, core.GitHubScope) (string, error) {
	return "synthetic-token", s.err
}

// A refused automatic-publishing change must not copy an upstream body, a
// server path or an address into the response, nor into the audit log, which
// viewers can read.
func TestRefusedAutoPublishKeepsInternalErrorsPrivate(t *testing.T) {
	const enable = `{"enabled":true,"repository":"acme/demo","workflow":"publish-image.yml","image":"ghcr.io/acme/demo:latest"}`
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	for _, tc := range []struct {
		name, body, reason string
		status             int
		tokenErr           error
		catalogStatus      int
		githubDown         bool
		deployerDown       bool
		settingsBroken     bool
	}{
		{name: "GitHub 403", body: enable, status: 502, reason: "HTTP 403"},
		{name: "repository 403", body: enable, status: 502, catalogStatus: 403, reason: "HTTP 403"},
		{name: "token file", body: enable, status: 502, reason: "GitHub",
			tokenErr: &fs.PathError{Op: "open", Path: "/run/private/app.pem", Err: syscall.EACCES}},
		{name: "GitHub unreachable", body: enable, status: 502, githubDown: true, reason: "could not be reached"},
		{name: "deployer unreachable", body: enable, status: 502, deployerDown: true, reason: "standalone deployer"},
		{name: "settings on enable", body: enable, status: 500, settingsBroken: true, catalogStatus: 299, reason: "settings"},
		{name: "settings on disable", body: `{"enabled":false}`, status: 500, settingsBroken: true, reason: "settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/actions/") {
					if tc.catalogStatus == 299 {
						_, _ = io.WriteString(w, `{"workflow_runs":[]}`)
						return
					}
				} else if tc.catalogStatus != 403 {
					_, _ = io.WriteString(w, `{"id":1,"name":"demo","full_name":"acme/demo","private":true,"visibility":"private","default_branch":"main","owner":{"login":"acme"}}`)
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"raw upstream body"}`)
			}))
			defer github.Close()
			base := github.URL
			if tc.githubDown {
				base = closedURL
			}
			tokens := leakTokens{err: tc.tokenErr}
			backend, err := githubrunner.NewHTTPBackendWithBaseURL(nil, tokens, base)
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := githubrunner.NewHTTPCatalog(nil, tokens, base)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			for _, dir := range []string{"secrets", "config"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.settingsBroken {
				if err := os.Mkdir(filepath.Join(root, "config", "automatic-publishing.json"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			policy, err := deployer.NewPolicySet(deployer.Policy{Targets: []deployer.Target{{ID: "runnerhub", App: "runnerhub",
				Repository: "acme/runnerhub", Image: "ghcr.io/acme/runnerhub:latest", TokenSHA256: strings.Repeat("a", 64)}}})
			if err != nil {
				t.Fatal(err)
			}
			managed := filepath.Join(root, "managed-apps.json")
			nasDeployer := httptest.NewServer((&deployer.Service{TrueNAS: (&deploymentNAS{}).client(t), Policy: policy,
				ManagementKey: []byte(managedTestKey), ManagedAppsPath: managed}).Handler())
			defer nasDeployer.Close()
			deployerURL := nasDeployer.URL
			if tc.deployerDown {
				deployerURL = closedURL
			}
			for path, content := range map[string]string{
				filepath.Join(root, "secrets", "truenas-api-key"): managedTestKey,
				managed:                           `{"enabled":["demo"]}`,
				filepath.Join(root, "state.json"): `{"deployerUrl":"` + deployerURL + `"}`,
			} {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			handler := (&Service{Store: st, DeployerBootstrap: &deployer.BootstrapManager{Root: root}, GitHub: backend, Catalog: catalog,
				Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:admin,viewer:viewer:viewer")})}).Handler()
			send := func(method, path, user, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+user)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				return out
			}
			out := send("POST", "/api/v1/deployer/apps/demo/automatic", "admin", tc.body)
			audit := send("GET", "/api/v1/audit", "viewer", "")
			if out.Code != tc.status || audit.Code != 200 || !strings.Contains(audit.Body.String(), `_auto_publish"`) {
				t.Fatalf("status=%d (%s) audit=%d %s", out.Code, out.Body, audit.Code, audit.Body)
			}
			full := map[string]string{"GitHub 403": "raw upstream body", "repository 403": "403", "token file": "/run/private/app.pem",
				"GitHub unreachable": "127.0.0.1", "deployer unreachable": "127.0.0.1"}[tc.name]
			if tc.settingsBroken {
				full = filepath.Join(root, "config", "automatic-publishing.json")
			}
			if !strings.Contains(logged.String(), full) {
				t.Errorf("server log lost %q: %s", full, logged.String())
			}
			for where, text := range map[string]string{"response": out.Body.String(), "viewer audit": audit.Body.String()} {
				for _, private := range []string{"raw upstream body", "/run/private", root, "127.0.0.1", "automatic-publishing.json", "synthetic-token"} {
					if strings.Contains(text, private) {
						t.Errorf("%s leaks %q: %s", where, private, text)
					}
				}
				if !strings.Contains(text, tc.reason) {
					t.Errorf("%s has no usable reason %q: %s", where, tc.reason, text)
				}
			}
		})
	}
}

// The same rule for Enable redeploy and Redeploy now. A stub deployer answers
// with an address and a path, as an older one can.
func TestManagedAppFailuresKeepInternalErrorsPrivate(t *testing.T) {
	const private = "dial tcp 10.9.8.7:443: open /run/private/ca.pem"
	const held = `{"rules":[{"app":"demo","repository":"acme/demo","workflow":"publish-image.yml","image":"ghcr.io/acme/demo:latest","branch":"main","lastResult":"failed"}]}`
	for _, tc := range []struct {
		name, path, body, rules, reason string
		action, list, want              int
		down                            bool
	}{
		{name: "enable refused", path: "enabled", body: `{"enabled":true}`, action: 409, want: 409, reason: "busy"},
		{name: "enable failed", path: "enabled", body: `{"enabled":true}`, action: 502, want: 502, reason: "TrueNAS did not complete"},
		{name: "disable settings", path: "enabled", body: `{"enabled":false}`, action: 200, rules: "directory", want: 502, reason: "settings"},
		{name: "redeploy not enabled", path: "redeploy", action: 403, want: 403, reason: "not enabled"},
		{name: "redeploy failed", path: "redeploy", action: 502, want: 502, reason: "TrueNAS did not complete"},
		{name: "deployer unreachable", path: "redeploy", down: true, want: 502, reason: "could not be reached"},
		{name: "hold unreadable", path: "redeploy", action: 200, rules: "directory", want: 500, reason: "TrueNAS redeployed"},
		{name: "recovery unverified", path: "redeploy", action: 200, list: 502, rules: held, want: 500, reason: "TrueNAS redeployed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status := tc.action
				if r.Method == http.MethodGet {
					status = tc.list
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, private)
			}))
			defer stub.Close()
			if tc.down {
				stub.Close()
			}
			root := t.TempDir()
			for _, dir := range []string{"secrets", "config"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			files := map[string]string{
				filepath.Join(root, "secrets", "truenas-api-key"): managedTestKey,
				filepath.Join(root, "state.json"):                 `{"deployerUrl":"` + stub.URL + `"}`,
			}
			rules := filepath.Join(root, "config", "automatic-publishing.json")
			if tc.rules == "directory" {
				if err := os.Mkdir(rules, 0700); err != nil {
					t.Fatal(err)
				}
			} else if tc.rules != "" {
				files[rules] = tc.rules
			}
			for path, content := range files {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			handler := (&Service{Store: st, DeployerBootstrap: &deployer.BootstrapManager{Root: root},
				Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin:admin,viewer:viewer:viewer")})}).Handler()
			send := func(method, path, user, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+user)
				out := httptest.NewRecorder()
				handler.ServeHTTP(out, req)
				return out
			}
			out := send("POST", "/api/v1/deployer/apps/demo/"+tc.path, "admin", tc.body)
			audit := send("GET", "/api/v1/audit", "viewer", "")
			if out.Code != tc.want || !strings.Contains(audit.Body.String(), `"result":"error"`) {
				t.Fatalf("status=%d (%s) audit=%s", out.Code, out.Body, audit.Body)
			}
			full := "10.9.8.7"
			if tc.down {
				full = "127.0.0.1"
			} else if tc.rules == "directory" {
				full = rules
			}
			if !strings.Contains(logged.String(), full) {
				t.Errorf("server log lost the full error: %s", logged.String())
			}
			for where, text := range map[string]string{"response": out.Body.String(), "viewer audit": audit.Body.String()} {
				for _, secret := range []string{"10.9.8.7", "/run/private", root, "127.0.0.1"} {
					if strings.Contains(text, secret) {
						t.Errorf("%s leaks %q: %s", where, secret, text)
					}
				}
				if !strings.Contains(text, tc.reason) {
					t.Errorf("%s has no usable reason %q: %s", where, tc.reason, text)
				}
			}
		})
	}
}
