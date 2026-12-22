package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitHubAppSetupRoutes(t *testing.T) {
	svc := &Service{GitHubAppSetup: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })}
	h := svc.Handler()
	for _, route := range [][2]string{
		{http.MethodGet, "/setup/github-app"},
		{http.MethodPost, "/setup/github-app"},
		{http.MethodGet, "/setup/github-app/callback"},
		{http.MethodPost, "/setup/github-app/confirm"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(route[0], route[1], nil))
		if rec.Code != http.StatusTeapot {
			t.Errorf("%s %s: %d", route[0], route[1], rec.Code)
		}
	}
}
