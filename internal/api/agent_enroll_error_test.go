package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

type failingHostStore struct {
	store.Store
}

func (failingHostStore) UpsertHost(context.Context, core.Host) error {
	return errors.New("database is locked at /data/runnerhub.db")
}

func TestEnrollStorageFailureIsRetryableNotUnauthorized(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wrapped := failingHostStore{Store: st}
	hub, err := agenthub.New(wrapped, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: wrapped, Hub: hub}
	enroll := func(token string) *httptest.ResponseRecorder {
		body := `{"name":"host-1","provider":"docker","capabilities":{"provider":"docker","os":"linux","architecture":"amd64"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/enroll", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := enroll("0123456789abcdef")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d, Retry-After = %q, want retryable 503; body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "runnerhub.db") {
		t.Fatalf("storage detail leaked: %s", rec.Body.String())
	}
	if rec := enroll("wrong-enrollment-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, want 401", rec.Code)
	}

	// A one-time grant is consumed before the write, so a retry cannot work.
	grant, err := hub.IssueEnrollmentToken(context.Background(), "host-1", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	rec = enroll(grant)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "" ||
		!strings.Contains(rec.Body.String(), "start a new bootstrap") || strings.Contains(rec.Body.String(), "runnerhub.db") {
		t.Fatalf("spent grant: status = %d, Retry-After = %q, body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if rec := enroll(grant); rec.Code != http.StatusUnauthorized {
		t.Fatalf("reused grant status = %d, want 401", rec.Code)
	}
}

// Pages without a policy of their own, such as /mcp/connections, rely on this
// fallback: it must not allow inline scripts.
func TestFallbackCSPForbidsInlineScripts(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Service{}).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self';") {
		t.Fatalf("fallback CSP = %q", csp)
	}
}
