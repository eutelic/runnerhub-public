package githubauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/githubrunner"
)

type queueTokenFunc func(context.Context, int64, int64) (string, error)

func (f queueTokenFunc) RepositoryActionsReadToken(ctx context.Context, installationID, repositoryID int64) (string, error) {
	return f(ctx, installationID, repositoryID)
}

func queuedJobsTestManager(t *testing.T, private bool, transport http.RoundTripper) (*Manager, *http.Request) {
	t.Helper()
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", APIURL: "https://api.github.test",
		StateDir: t.TempDir(), HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/repos/eutelic/private" {
				if req.Header.Get("Authorization") != "Bearer user-token" {
					t.Error("repository authorization must use the user's OAuth token")
				}
				return queueResponse(req, http.StatusOK, `{"id":101,"private":true}`), nil
			}
			return transport.RoundTrip(req)
		})},
		QueueTokens: queueTokenFunc(func(_ context.Context, installationID, repositoryID int64) (string, error) {
			if installationID != 42 || repositoryID != 101 {
				t.Errorf("requested token for installation %d, repository %d", installationID, repositoryID)
			}
			return "installation-token", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	s := session{Login: "octouser", Token: "user-token", CSRF: "csrf",
		ExpiresAt: time.Now().Add(time.Hour)}
	m.sessions["sid"] = s
	m.repositoriesCache[discoveryKey(s)] = repositoryCacheEntry{
		Items: []ConnectedRepository{
			{ID: 101, FullName: "eutelic/private", Private: private, InstallationID: 42},
		},
		ExpiresAt: time.Now().Add(time.Hour),
	}
	r := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	return m, r
}

func queueResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

func TestQueuedJobsReadOnlyAndScopedToVisiblePrivateRepo(t *testing.T) {
	calls := 0
	m, r := queuedJobsTestManager(t, true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer installation-token" {
			t.Errorf("unexpected GitHub request %s", req.Method)
		}
		var body string
		switch {
		case strings.Contains(req.URL.RawQuery, "status=queued"):
			body = `{"total_count":1,"workflow_runs":[{"id":9,"html_url":"https://github.com/eutelic/private/actions/runs/9"}]}`
		case strings.Contains(req.URL.Path, "/runs/9/jobs"):
			body = `{"total_count":2,"jobs":[{"id":11,"created_at":"2026-11-06T15:26:07Z","name":"build","status":"queued","labels":["runnerhub-publisher"],"html_url":"https://github.com/eutelic/private/actions/runs/9/job/11"},{"id":12,"status":"completed"}]}`
		case strings.Contains(req.URL.RawQuery, "status=in_progress"):
			body = `{"total_count":0,"workflow_runs":[]}`
		default:
			t.Errorf("unexpected endpoint %s", req.URL)
			body = `{}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}))
	report, err := m.QueuedJobs(r, "EUTELIC/private")
	if err != nil {
		t.Fatal(err)
	}
	if report.Repository != "eutelic/private" || report.CheckedRuns != 1 || len(report.Jobs) != 1 ||
		report.Jobs[0].ID != 11 || report.Jobs[0].CreatedAt != "2026-11-06T15:26:07Z" || len(report.Jobs[0].Labels) != 1 ||
		report.Jobs[0].Labels[0] != "runnerhub-publisher" {
		t.Fatalf("unexpected report: %+v", report)
	}
	if calls != 3 {
		t.Fatalf("expected 3 bounded GitHub calls; got %d", calls)
	}
}

func TestQueuedJobsRejectsUninstalledAndPublicRepositories(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 500, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader("unexpected network request")), Request: req}, nil
	})
	m, r := queuedJobsTestManager(t, true, transport)
	if _, err := m.QueuedJobs(r, "eutelic/not-installed"); err == nil {
		t.Fatal("uninstalled repo must be refused")
	}
	m2, r2 := queuedJobsTestManager(t, false, transport)
	if _, err := m2.QueuedJobs(r2, "eutelic/private"); err == nil {
		t.Fatal("public repo must be refused")
	}
	if calls != 0 {
		t.Fatalf("unauthorized repository triggered %d GitHub calls", calls)
	}
}

func TestQueuedJobsMarksTruncatedAndIgnoresCompletedJobs(t *testing.T) {
	m, r := queuedJobsTestManager(t, true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"total_count":0,"workflow_runs":[]}`
		switch {
		case strings.Contains(req.URL.RawQuery, "status=queued"):
			body = `{"total_count":12,"workflow_runs":[{"id":7,"html_url":"https://github.com/eutelic/private/actions/runs/7"}]}`
		case strings.Contains(req.URL.Path, "/runs/7/jobs"):
			body = `{"total_count":101,"jobs":[{"id":1,"status":"completed"},{"id":2,"status":"waiting","labels":["runnerhub"]}]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}))
	report, err := m.QueuedJobs(r, "eutelic/private")
	if err != nil {
		t.Fatal(err)
	}
	if !report.Truncated || len(report.Jobs) != 1 || report.Jobs[0].Status != "waiting" {
		t.Fatalf("unexpected bounded report: %+v", report)
	}
}

func TestQueueInspectionRetryAt(t *testing.T) {
	now := time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC)
	reset := strconv.FormatInt(now.Add(15*time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name  string
		input githubAPIError
		wait  time.Duration
	}{
		{"primary reset", githubAPIError{RateRemaining: "0", RateReset: reset}, 15 * time.Minute},
		{"secondary retry after", githubAPIError{RateRemaining: "99", RateReset: reset, RetryAfter: "90"}, 90 * time.Second},
		{"numeric retry after at 24-hour limit", githubAPIError{RetryAfter: "86400"}, 24 * time.Hour},
		{"numeric retry after beyond 24-hour limit", githubAPIError{RetryAfter: "86401"}, time.Minute},
		{"negative retry after", githubAPIError{RetryAfter: "-30"}, time.Minute},
		{"oversized retry after", githubAPIError{RetryAfter: "999999999999999999999999999"}, time.Minute},
		{"secondary HTTP-date retry after", githubAPIError{RateRemaining: "99", RateReset: reset, RetryAfter: now.Add(3 * time.Minute).Format(http.TimeFormat)}, 3 * time.Minute},
		{"HTTP-date retry after beyond 24-hour limit", githubAPIError{RetryAfter: now.Add(48 * time.Hour).Format(http.TimeFormat)}, time.Minute},
		{"HTTP-date retry after preserves valid reset", githubAPIError{RateRemaining: "0", RateReset: reset, RetryAfter: now.Add(48 * time.Hour).Format(http.TimeFormat)}, 15 * time.Minute},
		{"HTTP-date and primary reset", githubAPIError{RateRemaining: "0", RateReset: reset, RetryAfter: now.Add(20 * time.Minute).Format(http.TimeFormat)}, 20 * time.Minute},
		{"primary reset later than HTTP-date", githubAPIError{RateRemaining: "0", RateReset: reset, RetryAfter: now.Add(3 * time.Minute).Format(http.TimeFormat)}, 15 * time.Minute},
		{"RFC850 HTTP-date", githubAPIError{RateRemaining: "99", RetryAfter: now.Add(4 * time.Minute).Format(time.RFC850)}, 4 * time.Minute},
		{"expired HTTP-date", githubAPIError{RateRemaining: "99", RetryAfter: now.Add(-time.Minute).Format(http.TimeFormat)}, time.Minute},
		{"asctime HTTP-date", githubAPIError{RateRemaining: "99", RetryAfter: now.Add(5 * time.Minute).Format(time.ANSIC)}, 5 * time.Minute},
		{"whitespace HTTP-date", githubAPIError{RateRemaining: "99", RetryAfter: "  " + now.Add(6*time.Minute).Format(http.TimeFormat) + "  "}, 6 * time.Minute},
		{"malformed HTTP-date", githubAPIError{RateRemaining: "99", RetryAfter: "Wed, invalid date"}, time.Minute},
		{"HTTP-date beyond 24-hour limit", githubAPIError{RateRemaining: "99", RetryAfter: now.Add(48 * time.Hour).Format(http.TimeFormat)}, time.Minute},
		{"HTTP-date at 24-hour limit", githubAPIError{RateRemaining: "99", RetryAfter: now.Add(24 * time.Hour).Format(http.TimeFormat)}, 24 * time.Hour},
		{"both limits", githubAPIError{RateRemaining: "0", RateReset: reset, RetryAfter: "1200"}, 20 * time.Minute},
		{"secondary without retry after", githubAPIError{RateRemaining: "99", RateReset: reset}, time.Minute},
		{"stale primary reset", githubAPIError{RateRemaining: "0", RateReset: strconv.FormatInt(now.Unix()-5, 10)}, time.Minute},
		{"far future primary reset", githubAPIError{RateRemaining: "0", RateReset: strconv.FormatInt(now.Add(365*24*time.Hour).Unix(), 10)}, time.Minute},
		{"overflowed primary reset", githubAPIError{RateRemaining: "0", RateReset: "999999999999999999999999999999"}, time.Minute},
		{"negative primary reset", githubAPIError{RateRemaining: "0", RateReset: "-1"}, time.Minute},
		{"overflowed reset preserves valid retry after", githubAPIError{RateRemaining: "0", RateReset: "999999999999999999999999999999", RetryAfter: "180"}, 3 * time.Minute},
		{"primary reset at 24-hour limit", githubAPIError{RateRemaining: "0", RateReset: strconv.FormatInt(now.Add(24*time.Hour).Unix(), 10)}, 24 * time.Hour},
		{"primary reset just beyond 24-hour limit", githubAPIError{RateRemaining: "0", RateReset: strconv.FormatInt(now.Add(24*time.Hour+time.Second).Unix(), 10)}, time.Minute},
		{"invalid primary reset retains valid retry-after", githubAPIError{RateRemaining: "0", RateReset: strconv.FormatInt(now.Add(48*time.Hour).Unix(), 10), RetryAfter: "120"}, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := queueInspectionRetryAt(&tc.input, now).Sub(now); got != tc.wait {
				t.Fatalf("retry delay = %v, want %v", got, tc.wait)
			}
		})
	}
}

// Ensure malformed upstream rate-limit headers cannot leak an unbounded retry
// deadline through the diagnostic error returned to callers.
func TestClassifyQueueInspectionErrorBoundsMalformedReset(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reset      string
		retryAfter string
		minDelay   time.Duration
		maxDelay   time.Duration
	}{
		{"far-future reset", strconv.FormatInt(time.Now().Add(365*24*time.Hour).Unix(), 10), "", 0, 2 * time.Minute},
		{"overflowed reset", "999999999999999999999999999999", "", 0, 2 * time.Minute},
		{"invalid reset with valid retry-after", "invalid", "120", time.Minute, 3 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyQueueInspectionError(&githubAPIError{
				StatusCode:    http.StatusForbidden,
				RateRemaining: "0",
				RateReset:     tc.reset,
				RetryAfter:    tc.retryAfter,
			}, 42)
			var inspection *QueueInspectionError
			if !errors.As(err, &inspection) || inspection.Code != "github-rate-limited" {
				t.Fatalf("unexpected classification: %v", err)
			}
			deadline, parseErr := time.Parse(time.RFC3339, inspection.RetryAt)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			if delay := time.Until(deadline); delay < tc.minDelay || delay > tc.maxDelay {
				t.Fatalf("retry delay = %v, want [%v, %v]", delay, tc.minDelay, tc.maxDelay)
			}
		})
	}
}

func TestQueueTokenFailureBoundsRateLimitRetry(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		retryAt  time.Time
		fallback bool
	}{
		{"expired", now.Add(-time.Minute), true},
		{"far future", now.Add(48 * time.Hour), true},
		{"valid", now.Add(10 * time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := queueTokenFailure(42, &githubrunner.QueueFailure{
				Code: "github-rate-limited", RetryAt: tc.retryAt,
			})
			got, parseErr := time.Parse(time.RFC3339, err.RetryAt)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			delay := time.Until(got)
			if tc.fallback && (delay < 0 || delay > 2*time.Minute) {
				t.Fatalf("fallback delay = %v, want about one minute", delay)
			}
			if !tc.fallback && (delay < 9*time.Minute || delay > 11*time.Minute) {
				t.Fatalf("valid retry delay = %v, want about ten minutes", delay)
			}
		})
	}
}

func TestQueuedJobsClassifiesSanitizedGitHubFailures(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		message   string
		remaining string
		code      string
	}{
		{"missing Actions permission", 403, "Resource not accessible by integration", "100", "github-actions-permission"},
		{"permission 403 with reset header", 403, "Resource not accessible by integration", "99", "github-actions-permission"},
		{"rate-limited 403 with permission-looking body", 403, "Resource not accessible by integration", "0", "github-rate-limited"},
		{"primary rate limit", 403, "Resource not accessible by integration", "0", "github-rate-limited"},
		{"secondary rate limit", 403, "You have exceeded a secondary rate limit", "100", "github-rate-limited"},
		{"HTTP 429 throttling", 429, "Too many requests", "100", "github-rate-limited"},
		{"invalid installation token", 401, "Bad credentials", "100", "github-auth-unavailable"},
		{"inaccessible repository", 404, "Not Found", "100", "github-repository-inaccessible"},
		{"other forbidden", 403, "Forbidden", "100", "github-forbidden"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			m, r := queuedJobsTestManager(t, true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				header := make(http.Header)
				header.Set("X-GitHub-Request-Id", "BEEF:1")
				header.Set("X-Accepted-GitHub-Permissions", "actions=read")
				header.Set("X-RateLimit-Remaining", tc.remaining)
				header.Set("X-RateLimit-Reset", "1794013200")
				return &http.Response{
					StatusCode: tc.status, Header: header,
					Body:    io.NopCloser(strings.NewReader(`{"message":` + strconv.Quote(tc.message) + `,"token":"do-not-leak"}`)),
					Request: req,
				}, nil
			}))
			_, err := m.QueuedJobs(r, "eutelic/private")
			var classified *QueueInspectionError
			if !errors.As(err, &classified) {
				t.Fatalf("expected typed queue error, got %T: %v", err, err)
			}
			if classified.Code != tc.code || classified.RequestID != "BEEF:1" || classified.AcceptedPermissions != "actions=read" {
				t.Fatalf("code=%q id=%q permissions=%q, want %q/BEEF:1/actions=read", classified.Code, classified.RequestID, classified.AcceptedPermissions, tc.code)
			}
			if tc.code == "github-rate-limited" && classified.RetryAt == "" {
				t.Fatal("rate-limit reset timestamp was not retained")
			}
			if strings.Contains(err.Error(), "do-not-leak") || strings.Contains(err.Error(), tc.message) {
				t.Fatalf("raw GitHub response leaked to caller: %v", err)
			}
			if calls != 1 {
				t.Fatalf("expected one GitHub request, got %d", calls)
			}
		})
	}
}

func TestQueuedJobsChecksKnownInstallationActionsPermissionBeforeAnyNetworkRead(t *testing.T) {
	calls := 0
	m, r := queuedJobsTestManager(t, true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 500, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader("unexpected request")), Request: req}, nil
	}))
	entry := m.repositoriesCache["login:octouser"]
	entry.Items[0].PermissionsKnown = true
	entry.Items[0].ActionsPermission = ""
	m.repositoriesCache["login:octouser"] = entry
	_, err := m.QueuedJobs(r, "eutelic/private")
	var classified *QueueInspectionError
	if !errors.As(err, &classified) || classified.Code != "github-installation-actions-permission" ||
		classified.InstallationID != 42 || !strings.Contains(classified.Detail, "Installation 42 lacks Actions: read") {
		t.Fatalf("expected actionable missing Actions permission, got %T %v", err, err)
	}
	if calls != 0 {
		t.Fatalf("known missing permission triggered %d GitHub API calls", calls)
	}
}

func TestQueuedJobsRejectsStaleRepositoryAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name, code, body string
		status           int
	}{
		{"revoked OAuth token", "github-auth-expired", `{"message":"Bad credentials"}`, http.StatusUnauthorized},
		{"lost repository access", "github-repository-inaccessible", `{"message":"Not Found"}`, http.StatusNotFound},
		{"repository replaced", "github-repository-inaccessible", `{"id":102,"private":true}`, http.StatusOK},
		{"repository made public", "github-repository-inaccessible", `{"id":101,"private":false}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, req := queuedJobsTestManager(t, true, http.DefaultTransport)
			m.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/repos/eutelic/private" || r.Header.Get("Authorization") != "Bearer user-token" {
					t.Errorf("unexpected request %s", r.URL)
				}
				return queueResponse(r, tc.status, tc.body), nil
			})
			m.queueTokens = queueTokenFunc(func(context.Context, int64, int64) (string, error) {
				t.Fatal("installation token requested without current private repository authorization")
				return "", nil
			})
			_, err := m.QueuedJobs(req, "eutelic/private")
			var failure *QueueInspectionError
			if !errors.As(err, &failure) || failure.Code != tc.code {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
}

func TestQueuedJobsUsesEachDiscoveredInstallation(t *testing.T) {
	m, r := queuedJobsTestManager(t, true, http.DefaultTransport)
	clear(m.repositoriesCache)
	minted := map[string]int{}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	m.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		auth := req.Header.Get("Authorization")
		switch req.URL.Path {
		case "/user/installations":
			return queueResponse(req, 200, `{"installations":[{"id":42},{"id":88},{"id":99}]}`), nil
		case "/user/installations/42/repositories":
			return queueResponse(req, 200, `{"repositories":[{"id":101,"full_name":"eutelic/private","private":true}]}`), nil
		case "/user/installations/88/repositories":
			return queueResponse(req, 200, `{"repositories":[{"id":102,"full_name":"octouser/personal","private":true}]}`), nil
		case "/user/installations/99/repositories":
			return queueResponse(req, 200, `{"repositories":[{"id":103,"full_name":"other/denied","private":true}]}`), nil
		case "/repos/eutelic/private", "/repos/octouser/personal", "/repos/other/denied":
			ids := map[string]int{"/repos/eutelic/private": 101, "/repos/octouser/personal": 102, "/repos/other/denied": 103}
			return queueResponse(req, 200, fmt.Sprintf(`{"id":%d,"private":true}`, ids[req.URL.Path])), nil
		case "/app/installations/42/access_tokens", "/app/installations/88/access_tokens", "/app/installations/99/access_tokens":
			parts := strings.Split(req.URL.Path, "/")
			id := parts[3]
			wantRepositoryID := map[string]int64{"42": 101, "88": 102, "99": 103}[id]
			var input struct {
				RepositoryIDs []int64           `json:"repository_ids"`
				Repositories  []string          `json:"repositories"`
				Permissions   map[string]string `json:"permissions"`
			}
			if req.Method != http.MethodPost || strings.Count(auth, ".") != 2 ||
				json.NewDecoder(req.Body).Decode(&input) != nil || len(input.Repositories) != 0 ||
				len(input.RepositoryIDs) != 1 || input.RepositoryIDs[0] != wantRepositoryID ||
				len(input.Permissions) != 1 || input.Permissions["actions"] != "read" {
				t.Errorf("incorrect installation %s token request: %+v", id, input)
			}
			minted[id]++
			if id == "99" {
				return queueResponse(req, 422, `{"message":"Permissions not granted"}`), nil
			}
			return queueResponse(req, 201, fmt.Sprintf(`{"token":"installation-%s","expires_at":%q}`, id, time.Now().Add(time.Hour).Format(time.RFC3339))), nil
		case "/app/installations/99":
			return queueResponse(req, 200, `{"permissions":{"metadata":"read"}}`), nil
		case "/repos/eutelic/private/actions/runs", "/repos/octouser/personal/actions/runs":
			want := "Bearer installation-42"
			if strings.HasPrefix(req.URL.Path, "/repos/octouser/") {
				want = "Bearer installation-88"
			}
			if auth != want {
				t.Errorf("Actions request for %s used the wrong installation", req.URL)
				return queueResponse(req, 403, `{"message":"Resource not accessible by integration"}`), nil
			}
			return queueResponse(req, 200, `{"total_count":0,"workflow_runs":[]}`), nil
		default:
			t.Errorf("unexpected GitHub request %s", req.URL)
			return queueResponse(req, 404, "{}"), nil
		}
	})
	tokens, err := githubrunner.NewGitHubAppTokenSource(githubrunner.GitHubAppConfig{
		Issuer: "4242", PrivateKeyPEM: keyPEM, BaseURL: m.apiURL.String(), HTTPClient: m.http,
	})
	if err != nil {
		t.Fatal(err)
	}
	m.queueTokens = tokens
	for _, repo := range []string{"eutelic/private", "octouser/personal"} {
		report, err := m.QueuedJobs(r, repo)
		if err != nil || report.Repository != repo {
			t.Fatalf("queue for %s = %+v, %v", repo, report, err)
		}
	}
	_, err = m.QueuedJobs(r, "other/denied")
	var failure *QueueInspectionError
	if !errors.As(err, &failure) || failure.Code != "github-installation-actions-permission" || failure.InstallationID != 99 {
		t.Fatalf("expected missing Actions permission on installation 99, got %v", err)
	}
	if minted["42"] != 1 || minted["88"] != 1 || minted["99"] != 1 {
		t.Fatalf("unexpected token requests: %v", minted)
	}
}

func TestAcceptedGitHubPermissionsHeaderIsSafeAndBounded(t *testing.T) {
	if got := safeAcceptedGitHubPermissions(" actions=read,contents=read "); got != "actions=read,contents=read" {
		t.Fatalf("expected sanitized permission header, got %q", got)
	}
	for _, unsafe := range []string{"actions=read\\nAuthorization: secret", strings.Repeat("x", 161), "actions=read;token=<secret>"} {
		if got := safeAcceptedGitHubPermissions(unsafe); got != "" {
			t.Fatalf("unsafe permission header was reflected: %q", got)
		}
	}
}

func TestQueuedJobsIncludeWaitingOnRequest(t *testing.T) {
	var statuses []string
	m, r := queuedJobsTestManager(t, true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		statuses = append(statuses, req.URL.Query().Get("status"))
		return queueResponse(req, 200, `{"total_count":0,"workflow_runs":[]}`), nil
	}))
	r.URL.RawQuery = "includeWaiting=true"
	if _, err := m.QueuedJobs(r, "eutelic/private"); err != nil || strings.Join(statuses, ",") != "queued,in_progress,waiting,pending" {
		t.Fatalf("statuses %v: %v", statuses, err)
	}
}

func TestQueueInstallationSuspensionVisible(t *testing.T) {
	m, gh, _ := grantManager(t)
	gh.set("/user/installations", `{"installations":[{"id":7,"suspended_at":"2026-12-01T00:00:00Z","account":{"login":"acme"}}]}`)
	items, err := m.AccessibleInstallations(ownerRequest(m, http.MethodGet, ""))
	encoded, _ := json.Marshal(items)
	if err != nil || !strings.Contains(string(encoded), `"suspended":true`) {
		t.Fatalf("installations %s: %v", encoded, err)
	}
}
