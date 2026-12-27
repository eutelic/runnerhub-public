package githubrunner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// An unexpected success status carries the resource itself, so its body must
// not reach errors, which end up in API responses and logs. A refusal keeps
// GitHub's reason, which RunnerHub also uses to tell rate limits apart.
func TestUnexpectedSuccessBodiesStayOutOfErrors(t *testing.T) {
	const secret = "ghs_must-never-appear"
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "runnerhub"}
	calls := map[string]func(*httptest.Server) error{
		"installation token": func(server *httptest.Server) error {
			source, err := NewGitHubAppTokenSource(GitHubAppConfig{Issuer: "Iv1.test", PrivateKeyPEM: testPrivateKeyPEM(t), BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = source.createInstallationToken(context.Background(), scope, 2, 0, "")
			return err
		},
		"JIT configuration": func(server *httptest.Server) error {
			backend, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("t0ken"), server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = backend.GenerateJITConfig(context.Background(), JITConfigRequest{Scope: scope, RunnerName: "r", RunnerGroupID: 1, Labels: []string{"l"}})
			return err
		},
	}
	for name, call := range calls {
		for status, keepsBody := range map[int]bool{http.StatusOK: false, http.StatusAccepted: false, http.StatusForbidden: true} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"` + secret + `","token":"` + secret + `","encoded_jit_config":"` + secret + `"}`))
			}))
			err := call(server)
			server.Close()
			if err == nil || !strings.Contains(err.Error(), "returned "+strconv.Itoa(status)) {
				t.Errorf("%s %d: err=%v", name, status, err)
				continue
			}
			if strings.Contains(err.Error(), secret) != keepsBody {
				t.Errorf("%s %d: want body in error = %v: %v", name, status, keepsBody, err)
			}
		}
	}
}
