package githubrunner

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestDeleteRunnerTellsRefusalsFromFailures(t *testing.T) {
	for status, refused := range map[int]bool{400: true, 409: true, 422: true, 401: false, 403: false, 429: false, 500: false, 502: false} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		b, err := NewHTTPBackendWithBaseURL(server.Client(), staticTokenSource("t"), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		err = b.DeleteRunner(t.Context(), core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}, 1)
		server.Close()
		if err == nil || errors.Is(err, ErrRemovalRefused) != refused || errors.Is(err, ErrNotFound) {
			t.Errorf("%d: %v", status, err)
		}
	}
}
