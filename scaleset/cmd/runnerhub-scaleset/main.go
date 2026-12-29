package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/hashicorp/go-retryablehttp"
)

type config struct {
	RegistrationURL   string
	Name              string
	Labels            []string
	RunnerGroup       string
	PoolID            string
	ControlURL        string
	ControlToken      string
	MinRunners        int
	MaxRunners        int
	AppClientID       string
	AppInstallationID int64
	AppPrivateKey     string
	PAT               string
	AllowInsecureHTTP bool
	rateLimit         *githubRateLimitTracker
	// Set when the pool moves to another installation; see cleanupTransport.
	cleanupInstallation *atomic.Int64
	// The latest job statistics, for the manager's reports.
	jobStats *jobStatsCell

	RunnerGroupID       int
	AllowedRepositories []string
}

type githubRateLimitSnapshot struct {
	Resource   string
	Limit      int64
	Remaining  int64
	Reset      time.Time
	RetryAfter time.Time
	StatusCode int
	RequestID  string
}

type githubRateLimitTracker struct {
	mu                sync.RWMutex
	snap              githubRateLimitSnapshot
	sharedUntil       time.Time
	registrationUntil time.Time
}

func (t *githubRateLimitTracker) observe(resp *http.Response) {
	if t == nil || resp == nil {
		return
	}
	now := time.Now()
	s := githubRateLimits(resp, now)
	// The final successful registration can exhaust the registration bucket.
	// Existing broker sessions do not consume that quota. Retry-After and
	// unrecognized resource limits still apply to the whole installation.
	t.mu.Lock()
	defer t.mu.Unlock()
	// Preserve the response explaining the longest active cooldown.
	previous := t.deadline(true)
	if s.RetryAfter.After(t.sharedUntil) {
		t.sharedUntil = s.RetryAfter
	}
	if s.Remaining == 0 {
		until := &t.sharedUntil
		if s.Resource == "actions_runner_registration" {
			until = &t.registrationUntil
		}
		if s.Reset.After(*until) {
			*until = s.Reset
		}
	}
	if !previous.After(now) || t.deadline(true).After(previous) {
		t.snap = s
	}
}

// Keep malformed deadlines from indefinitely stopping every listener.
// Use the same 24-hour horizon as queue inspection.
func githubRateLimits(resp *http.Response, now time.Time) githubRateLimitSnapshot {
	s := githubRateLimitSnapshot{
		Resource:   strings.TrimSpace(resp.Header.Get("X-RateLimit-Resource")),
		Limit:      -1,
		Remaining:  -1,
		StatusCode: resp.StatusCode,
		RequestID:  strings.TrimSpace(resp.Header.Get("X-GitHub-Request-Id")),
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Limit")), 10, 64); err == nil {
		s.Limit = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")), 10, 64); err == nil {
		s.Remaining = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")), 10, 64); err == nil && v > 0 && v <= now.Add(24*time.Hour).Unix() {
		s.Reset = time.Unix(v, 0)
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 && seconds <= 86400 {
			s.RetryAfter = now.Add(time.Duration(seconds) * time.Second)
		} else if when, err := http.ParseTime(raw); err == nil && !when.After(now.Add(24*time.Hour)) {
			s.RetryAfter = when
		}
	}
	return s
}

// Starting a listener requires registration. In-flight responses from other
// pools must not shorten either deadline.
func (t *githubRateLimitTracker) cooldown(now time.Time) (time.Time, bool) {
	return t.requestCooldown(now, true)
}

func (t *githubRateLimitTracker) requestCooldown(now time.Time, registration bool) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	until := t.deadline(registration)
	return until, until.After(now)
}

// Caller holds the tracker lock.
func (t *githubRateLimitTracker) deadline(registration bool) time.Time {
	until := t.sharedUntil
	if registration && t.registrationUntil.After(until) {
		until = t.registrationUntil
	}
	return until
}

func (t *githubRateLimitTracker) detail(now time.Time) string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	s := t.snap
	until := t.deadline(true)
	t.mu.RUnlock()
	parts := []string{}
	if s.Resource != "" {
		parts = append(parts, "resource="+s.Resource)
	}
	if s.Remaining >= 0 {
		if s.Limit >= 0 {
			parts = append(parts, fmt.Sprintf("remaining=%d/%d", s.Remaining, s.Limit))
		} else {
			parts = append(parts, fmt.Sprintf("remaining=%d", s.Remaining))
		}
	}
	if until.After(now) {
		parts = append(parts, "cooldownUntil="+until.UTC().Format(time.RFC3339))
	}
	if s.StatusCode != 0 {
		parts = append(parts, fmt.Sprintf("status=%d", s.StatusCode))
	}
	if s.RequestID != "" {
		parts = append(parts, "requestId="+s.RequestID)
	}
	return strings.Join(parts, " ")
}

// The upstream actions/scaleset client requires an *http.Transport (it type-asserts
// when applying TLS/proxy options). Do not replace retryablehttp's Transport with
// a RoundTripper wrapper: doing so panics during scale-set client construction.
// Instead, wait before each retryablehttp attempt using its request hook.
func waitForGitHubCooldown(ctx context.Context, tracker *githubRateLimitTracker, registration bool) {
	for {
		until, limited := tracker.requestCooldown(time.Now(), registration)
		recordJobCountLimit(ctx, limited)
		if !limited {
			return
		}
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func githubRetryBackoff(minWait, maxWait time.Duration, attempt int, resp *http.Response) time.Duration {
	// Parse Retry-After once below, subject to the installation deadline bound.
	wait := retryablehttp.DefaultBackoff(minWait, maxWait, attempt, nil)
	if resp == nil {
		return wait
	}
	now := time.Now()
	limits := githubRateLimits(resp, now)
	explicit := limits.RetryAfter
	if limits.Remaining == 0 && limits.Reset.After(explicit) {
		explicit = limits.Reset
	}
	if explicit.After(now) && explicit.Sub(now) > wait {
		return explicit.Sub(now)
	}
	return wait
}

func newGitHubRetryClient(tracker *githubRateLimitTracker) *retryablehttp.Client {
	client := retryablehttp.NewClient()
	client.Logger = nil
	client.RetryMax = 3
	client.RetryWaitMin = time.Second
	client.RetryWaitMax = 5 * time.Minute
	client.Backoff = githubRetryBackoff
	// Keep the original retry transport's rate-limit hooks; the SDK uses its own transport interface.
	client.RequestLogHook = func(_ retryablehttp.Logger, req *http.Request, _ int) {
		recordSessionCloseRequest(req)
		waitForGitHubCooldown(req.Context(), tracker, strings.HasSuffix(req.URL.Path, "/actions/runners/registration-token"))
	}
	client.CheckRetry = func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		tracker.observe(resp)
		observeRegistrationRemoval(ctx, resp)
		if recordSessionCloseResponse(ctx, resp) {
			// Managed close already retries the operation. Keep the response
			// for the SDK rather than consuming the close budget in a nested retry.
			return false, err
		}
		// GitHub also reports installation rate limiting as HTTP 403, not
		// only 429. Retry those responses according to reset/retry headers,
		// but never retry ordinary permission-related 403s.
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			recordJobCountLimit(ctx, true)
		}
		if resp != nil && resp.StatusCode == http.StatusForbidden &&
			(strings.TrimSpace(resp.Header.Get("Retry-After")) != "" ||
				strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0") {
			recordJobCountLimit(ctx, true)
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return true, nil
		}
		return retryablehttp.DefaultRetryPolicy(ctx, resp, err)
	}
	return client
}

func loadConfig() (config, error) {
	c := config{
		RegistrationURL: os.Getenv("RUNNERHUB_GITHUB_URL"),
		Name:            os.Getenv("RUNNERHUB_SCALESET_NAME"),
		PoolID:          os.Getenv("RUNNERHUB_POOL_ID"),
		ControlURL:      strings.TrimRight(os.Getenv("RUNNERHUB_CONTROL_URL"), "/"),
		ControlToken:    os.Getenv("RUNNERHUB_CONTROL_TOKEN"),
		RunnerGroup:     os.Getenv("RUNNERHUB_RUNNER_GROUP"),
		PAT:             os.Getenv("RUNNERHUB_GITHUB_TOKEN"),
		AppClientID:     os.Getenv("RUNNERHUB_GITHUB_APP_CLIENT_ID"),
	}
	c.Labels = splitCSV(os.Getenv("RUNNERHUB_SCALESET_LABELS"))

	var err error
	if c.MinRunners, err = intEnv("RUNNERHUB_MIN_RUNNERS", 0); err != nil {
		return c, err
	}
	if c.MaxRunners, err = intEnv("RUNNERHUB_MAX_RUNNERS", 10); err != nil {
		return c, err
	}
	installation, err := intEnv("RUNNERHUB_GITHUB_APP_INSTALLATION_ID", 0)
	if err != nil {
		return c, err
	}
	c.AppInstallationID = int64(installation)
	if c.AllowInsecureHTTP, err = boolEnv("RUNNERHUB_ALLOW_INSECURE_HTTP", false); err != nil {
		return c, err
	}
	if path := os.Getenv("RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"); path != "" {
		// #nosec G703 -- this path is supplied by trusted service configuration.
		b, err := os.ReadFile(path)
		if err != nil {
			return c, fmt.Errorf("read github app key: %w", err)
		}
		c.AppPrivateKey = string(b)
	}
	if c.RunnerGroup == "" {
		c.RunnerGroup = scaleset.DefaultRunnerGroup
	}
	c.rateLimit = &githubRateLimitTracker{}
	if c.RegistrationURL == "" || c.Name == "" || c.PoolID == "" || c.ControlURL == "" {
		return c, errors.New("RUNNERHUB_GITHUB_URL, RUNNERHUB_SCALESET_NAME, RUNNERHUB_POOL_ID and RUNNERHUB_CONTROL_URL are required")
	}
	if c.MaxRunners < 1 || c.MinRunners < 0 || c.MinRunners > c.MaxRunners {
		return c, errors.New("invalid min/max runner values")
	}
	if err := requireProtectedURL(c.ControlURL, c.AllowInsecureHTTP, "RunnerHub control"); err != nil {
		return c, err
	}
	if err := requireProtectedURL(c.RegistrationURL, c.AllowInsecureHTTP, "GitHub registration"); err != nil {
		return c, err
	}
	if c.ControlToken == "" && !loopbackURL(c.ControlURL) {
		return c, errors.New("RUNNERHUB_CONTROL_TOKEN is required for a non-loopback control URL")
	}
	return c, nil
}

func (c config) client() (*scaleset.Client, error) {
	info := scaleset.SystemInfo{System: "runnerhub", Subsystem: "scaleset", Version: "0.3.0", CommitSHA: "unknown"}
	tracker := c.rateLimit
	if tracker == nil {
		tracker = &githubRateLimitTracker{}
	}
	// v0.5.0 accepts a standard HTTP client and owns its own retry layer.
	// Keep the existing rate-limit-aware retry transport to preserve the
	// persistent installation cooldown and server Retry-After behavior.
	retryClient := newGitHubRetryClient(tracker).StandardClient()
	retryClient.Timeout = scaleset.DefaultTimeout
	if c.cleanupInstallation != nil {
		retryClient.Transport = cleanupTransport{retryClient.Transport, c.AppInstallationID, c.cleanupInstallation}
	}
	httpOptions := []scaleset.HTTPOption{
		scaleset.WithHTTPClient(retryClient),
		scaleset.WithRetry(scaleset.RetryConfig{}), // retryClient already retries
	}
	app := scaleset.GitHubAppAuth{ClientID: c.AppClientID, InstallationID: c.AppInstallationID, PrivateKey: c.AppPrivateKey}
	if app.Validate() == nil {
		return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: c.RegistrationURL,
			GitHubAppAuth:   app,
			SystemInfo:      info,
		}, httpOptions...)
	}
	if c.PAT == "" {
		return nil, errors.New("github app credentials or RUNNERHUB_GITHUB_TOKEN are required")
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     c.RegistrationURL,
		PersonalAccessToken: c.PAT,
		SystemInfo:          info,
	}, httpOptions...)
}

type runnerHubClient struct {
	listenerScope string
	runnerGroupID int
	base          string
	token         string
	poolID        string
	http          *http.Client
}

type workerResponse struct {
	Warm                  bool      `json:"warm,omitempty"`
	GitHubJobID           string    `json:"githubJobId,omitempty"`
	GitHubStartedAt       time.Time `json:"githubStartedAt,omitzero"`
	ID                    string    `json:"id"`
	PoolID                string    `json:"poolId"`
	RunnerName            string    `json:"runnerName"`
	GitHubRunnerID        int64     `json:"githubRunnerId,omitempty"`
	State                 string    `json:"state"`
	RegistrationStartedAt time.Time `json:"registrationStartedAt,omitempty"`
	RegisteredAt          time.Time `json:"registeredAt,omitempty"`
	QueuedAt              time.Time `json:"queuedAt,omitempty"`
	StartedAt             time.Time `json:"startedAt,omitempty"`
	AcquiredAt            time.Time `json:"acquiredAt,omitempty"`
	CompletedAt           time.Time `json:"completedAt,omitempty"`
	JobResult             string    `json:"jobResult,omitempty"`
	WorkflowRunID         int64     `json:"workflowRunId,omitempty"`
	JobID                 string    `json:"jobId,omitempty"`
	JobName               string    `json:"jobName,omitempty"`
}

type poolResponse struct {
	ID             string `json:"id"`
	MaxConcurrency int    `json:"maxConcurrency"`
}

type poolHealthResponse struct {
	WarmSlots         int      `json:"warmSlots"`
	Healthy           bool     `json:"healthy"`
	Reasons           []string `json:"reasons,omitempty"`
	CapacityLimit     *int     `json:"capacityLimit"`
	AdmissionFairness bool     `json:"admissionFairness"`
	WarmAllowed       *bool    `json:"warmAllowed"`
	MaxIdleAgeSeconds int      `json:"maxIdleAgeSeconds"`
	// WarmTarget is the adaptive reserve right now. Without it the configured
	// minimum applies.
	WarmTarget *int `json:"warmTarget"`
	// OutdatedEgressWorkers were created under a looser network profile.
	OutdatedEgressWorkers []string `json:"outdatedEgressWorkers"`
	// RetireRunners are idle runners on hosts that take no new work now.
	RetireRunners []retireRunner `json:"retireRunners,omitempty"`
}

type retireRunner struct {
	WorkerID       string `json:"workerId"`
	GitHubRunnerID int64  `json:"githubRunnerId"`
}

type runnerHubHTTPError struct {
	Path       string
	StatusCode int
	Body       string
}

func (e *runnerHubHTTPError) Error() string {
	return fmt.Sprintf("runnerhub %s returned %d: %s", e.Path, e.StatusCode, e.Body)
}

func isRunnerHubConflict(err error) bool {
	var httpErr *runnerHubHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict
}

type scaleSetRunnerClient interface {
	GenerateJitRunnerConfig(context.Context, *scaleset.RunnerScaleSetJitRunnerSetting, int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	GetRunner(context.Context, int) (*scaleset.RunnerReference, error)
	GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error)
	RemoveRunner(context.Context, int64) error
}

type scaleEvent struct {
	PoolID         string    `json:"poolId"`
	RunnerName     string    `json:"runnerName"`
	GitHubRunnerID int64     `json:"githubRunnerId,omitempty"`
	State          string    `json:"state"`
	Detail         string    `json:"detail,omitempty"`
	Repository     string    `json:"repository,omitempty"`
	WorkflowRef    string    `json:"workflowRef,omitempty"`
	WorkflowRunID  int64     `json:"workflowRunId,omitempty"`
	JobID          string    `json:"jobId,omitempty"`
	JobName        string    `json:"jobName,omitempty"`
	QueuedAt       time.Time `json:"queuedAt,omitempty"`
	AcquiredAt     time.Time `json:"acquiredAt,omitzero"`
	StartedAt      time.Time `json:"startedAt,omitempty"`
	CompletedAt    time.Time `json:"completedAt,omitempty"`
	Result         string    `json:"result,omitempty"`
	// RunnerRequestID is diagnostic evidence for the control plane's timeline.
	RunnerRequestID int64 `json:"runnerRequestId,omitempty"`
}

func (c runnerHubClient) create(ctx context.Context, name, jit string, githubRunnerID int64, requireDemand, warm bool) (workerResponse, error) {
	var out workerResponse
	request := map[string]any{
		"runnerName":     name,
		"jitConfig":      jit,
		"githubRunnerId": githubRunnerID,
	}
	if requireDemand {
		request["requireDemand"] = true
	}
	if warm {
		request["warm"] = true
	}
	err := c.do(ctx, http.MethodPost, "/api/v1/pools/"+c.poolID+"/scale-workers", request, &out)
	return out, err
}

func (c runnerHubClient) event(ctx context.Context, e scaleEvent) error {
	e.PoolID = c.poolID
	for {
		err := c.do(ctx, http.MethodPost, "/api/v1/scale-events", e, nil)
		// An older control plane decodes strictly and predates these optional
		// evidence fields. Drop each one it rejects; job lifecycle delivery is
		// not optional. Every retry clears a field, so the loop is bounded.
		switch {
		case e.RunnerRequestID != 0 && rejectedUnknownField(err, "runnerRequestId"):
			e.RunnerRequestID = 0
		case !e.AcquiredAt.IsZero() && rejectedUnknownField(err, "acquiredAt"):
			e.AcquiredAt = time.Time{}
		default:
			return err
		}
	}
}

func rejectedUnknownField(err error, field string) bool {
	var httpErr *runnerHubHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(httpErr.Body, "unknown field") && strings.Contains(httpErr.Body, field)
}

func (c runnerHubClient) activeWorkers(ctx context.Context) (map[string]string, error) {
	workers, err := c.nonDeletedWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, w := range workers {
		if w.PoolID == c.poolID && w.RunnerName != "" && activeState(w.State) {
			out[w.RunnerName] = w.ID
		}
	}
	return out, nil
}

func (c runnerHubClient) nonDeletedWorkers(ctx context.Context) ([]workerResponse, error) {
	var workers []workerResponse
	err := c.do(ctx, http.MethodGet, "/api/v1/workers?excludeDeleted=true", nil, &workers)
	return workers, err
}

func (c runnerHubClient) poolWorkers(ctx context.Context) ([]workerResponse, error) {
	workers, err := c.nonDeletedWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]workerResponse, 0, len(workers))
	for _, worker := range workers {
		if worker.PoolID == c.poolID {
			out = append(out, worker)
		}
	}
	return out, nil
}

func (c runnerHubClient) poolLimit(ctx context.Context) (int, error) {
	var pools []poolResponse
	if err := c.do(ctx, http.MethodGet, "/api/v1/pools", nil, &pools); err != nil {
		return 0, err
	}
	for _, p := range pools {
		if p.ID == c.poolID {
			return p.MaxConcurrency, nil
		}
	}
	return 0, fmt.Errorf("runnerhub pool %q not found", c.poolID)
}

func (c runnerHubClient) poolHealth(ctx context.Context) (poolHealthResponse, error) {
	var health poolHealthResponse
	err := c.do(ctx, http.MethodGet, "/api/v1/pools/"+c.poolID+"/health", nil, &health)
	return health, err
}

type scaleSetStatusReport struct {
	PoolID string           `json:"poolId"`
	State  string           `json:"state"`
	Detail string           `json:"detail"`
	Jobs   *jobStatusReport `json:"jobs,omitempty"`
}

type jobStatusReport struct {
	Available  int `json:"available"`
	AgeSeconds int `json:"ageSeconds"`
}

func (c runnerHubClient) scaleSetStatus(ctx context.Context, poolID, state, detail string) error {
	return c.reportStatus(ctx, scaleSetStatusReport{PoolID: poolID, State: state, Detail: detail})
}

func (c runnerHubClient) reportStatus(ctx context.Context, report scaleSetStatusReport) error {
	err := c.do(ctx, http.MethodPost, "/api/v1/scalesets/status", report, nil)
	var refused *runnerHubHTTPError
	if report.Jobs != nil && errors.As(err, &refused) && refused.StatusCode == http.StatusBadRequest {
		// Older control planes refuse fields they do not know.
		report.Jobs = nil
		return c.do(ctx, http.MethodPost, "/api/v1/scalesets/status", report, nil)
	}
	return err
}

func (c runnerHubClient) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &runnerHubHTTPError{Path: path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(msg))}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type jobAcquirer interface {
	AcquireJobs(context.Context, []int64) ([]int64, error)
}

type scaler struct {
	allowedRepositories map[string]bool

	journal    registrationJournal
	mu         sync.Mutex
	names      map[string]string
	min        int
	max        int
	scaleSetID int
	github     scaleSetRunnerClient
	jobs       jobAcquirer
	hub        runnerHubClient
	logger     *slog.Logger

	// The SDK calls Scale serially. Only GitHub statistics set demand.
	readScaleSet            func(context.Context, int) (*scaleset.RunnerScaleSet, error)
	lastStatistics          time.Time
	lastStatsLookup         time.Time
	lastAssignedJobs        int
	lastRunningJobs         int
	hasAssignedStats        bool
	jobStats                *jobStatsCell // may be nil
	reportedAdmissionDemand bool

	// When each idle runner's removal was last attempted, as a running number.
	removalTried map[int64]int
	removalTries int

	nextLostLookup time.Time
	lastLostLookup string // The path of the note tried last.

	// When this listener first learned that a runner was gone, and when GitHub
	// last had no message waiting. See idleUntilGone.
	goneSince     map[int64]time.Time
	lastEmptyPoll time.Time
}

func (s *scaler) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.names)
}

func (s *scaler) syncActiveWorkers(ctx context.Context) error {
	workers, err := s.hub.poolWorkers(ctx)
	if err != nil {
		return err
	}
	if err := s.recoverRegistrations(ctx, workers, newRemovalBudget()); err != nil {
		return err
	}
	s.syncWorkers(workers)
	return nil
}

func (s *scaler) syncWorkers(workers []workerResponse) {
	names := make(map[string]string, len(workers))
	for _, worker := range workers {
		if worker.RunnerName != "" && activeState(worker.State) {
			names[worker.RunnerName] = worker.ID
		}
	}
	s.mu.Lock()
	s.names = names
	s.mu.Unlock()
}

// Scale implements the v0.5.0 listener protocol. Acknowledgement happens in
// the SDK only after this method succeeds, so all operations must be retryable.
func (s *scaler) Scale(ctx context.Context, message *scaleset.RunnerScaleSetMessage) error {
	if message == nil {
		s.lastEmptyPoll = time.Now()
		s.refreshJobStatistics(ctx)
		if s.hasAssignedStats {
			if _, err := s.HandleDesiredRunnerCount(ctx, s.lastAssignedJobs); err != nil && ctx.Err() == nil {
				// An empty poll has no acknowledgment to preserve. Keep the
				// session open and retry capacity on another poll.
				s.logger.Warn("retry scale-set demand after empty poll", "pool", s.hub.poolID, "error", err)
			}
		}
		return nil
	}
	s.jobStats.observe(message, time.Now())
	if err := s.checkOrganizationJobs(message); err != nil {
		return err
	}
	if err := s.acquireAvailableJobs(ctx, message.JobAvailableMessages); err != nil {
		return err
	}
	for _, job := range message.JobStartedMessages {
		if job == nil {
			continue
		}
		if err := s.HandleJobStarted(ctx, job); err != nil {
			s.logger.Error("scale-set started-job callback failed",
				"pool", s.hub.poolID, "runner", job.RunnerName,
				"workflowRunID", job.WorkflowRunID, "jobID", job.JobID,
				"error", err)
			return fmt.Errorf("handle started job: %w", err)
		}
	}
	for _, job := range message.JobCompletedMessages {
		if job == nil {
			continue
		}
		if err := s.HandleJobCompleted(ctx, job); err != nil {
			return fmt.Errorf("handle completed job: %w", err)
		}
	}
	s.hasAssignedStats = message.Statistics != nil
	if s.hasAssignedStats {
		s.lastAssignedJobs = message.Statistics.TotalAssignedJobs
		s.lastRunningJobs = message.Statistics.TotalRunningJobs
		s.lastStatistics = time.Now()
		// Offers carry counts from before AcquireJobs. If the corresponding
		// assignment never arrives, check again on the next empty poll.
		if len(message.JobAvailableMessages) > 0 {
			s.lastStatistics = time.Time{}
		}
	} else {
		s.lastStatistics = time.Time{}
		s.refreshJobStatistics(ctx)
	}
	if s.hasAssignedStats {
		if _, err := s.HandleDesiredRunnerCount(ctx, s.lastAssignedJobs); err != nil {
			return fmt.Errorf("reconcile scale-set desired runners: %w", err)
		}
	} else {
		s.clearAdmissionDemand(ctx)
	}
	return nil
}

// Deduplicate one delivery without remembering acquisitions across messages.
// GitHub still decides each acquisition, including when a delivery is replayed.
func (s *scaler) acquireAvailableJobs(ctx context.Context, available []*scaleset.JobAvailable) error {
	ids := make([]int64, 0, len(available))
	seen := make(map[int64]bool, len(available))
	for _, job := range available {
		if job == nil || job.RunnerRequestID <= 0 || seen[job.RunnerRequestID] {
			continue
		}
		seen[job.RunnerRequestID] = true
		ids = append(ids, job.RunnerRequestID)
	}
	if len(ids) == 0 {
		return nil
	}
	if s.jobs == nil {
		return errors.New("scale-set job acquirer is not configured")
	}
	// A canceled delivery must not initiate a new GitHub acquisition.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("acquire scale-set jobs: %w", err)
	}
	missing, err := s.acquireJobs(ctx, ids)
	if err != nil || len(missing) == 0 {
		return err
	}
	// GitHub does not document what it means when the reply leaves out a job, or
	// whether that job is offered again. GitHub's own listeners (actions/scaleset
	// and actions-runner-controller) request once, ignore what the reply left out
	// and acknowledge. Repeating a request is a no-op for jobs already held, so
	// ask once more, then acknowledge as they do. Failing here would redeliver
	// the same message forever and stop the whole pool.
	if missing, err = s.acquireJobs(ctx, missing); err != nil {
		return err
	}
	if len(missing) > 0 && s.logger != nil {
		s.logger.Warn("GitHub did not confirm some offered jobs; they may be cancelled or already acquired",
			"pool", s.hub.poolID, "offered", len(ids), "notAcquired", missing)
	}
	return nil
}

// acquireJobs returns the requested IDs that GitHub reported as not acquired.
func (s *scaler) acquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	acquired, err := s.jobs.AcquireJobs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("acquire scale-set jobs: %w", err)
	}
	// An adapter may return without an error after cancellation. Never
	// acknowledge this delivery when GitHub acquisition is no longer certain.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("acquire scale-set jobs: %w", err)
	}
	// Some client implementations return nil on successful acquisition.
	if acquired == nil {
		return nil, nil
	}
	pending := make(map[int64]bool, len(ids))
	for _, id := range ids {
		pending[id] = true
	}
	for _, id := range acquired {
		unclaimed, requested := pending[id]
		if !requested {
			return nil, fmt.Errorf("acquire scale-set jobs: GitHub returned unexpected job ID %d", id)
		}
		if !unclaimed {
			return nil, fmt.Errorf("acquire scale-set jobs: GitHub returned duplicate job ID %d", id)
		}
		pending[id] = false
	}
	var missing []int64
	for _, id := range ids {
		if pending[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// Match the controller safety cap for standalone and older configurations.
const maxWarmRunners = 2

// A warm registration needs both a free physical slot and permission
// to grow the reserve. Older controllers cannot confirm both constraints.
func (h poolHealthResponse) canProvisionWarm(active int) bool {
	return h.WarmAllowed != nil && *h.WarmAllowed && h.WarmSlots > 0 &&
		h.CapacityLimit != nil && active < *h.CapacityLimit && h.MaxIdleAgeSeconds > 0
}

// desiredRunnerTarget bounds warm capacity before adding assigned jobs.
// Avoid integer overflow when GitHub reports an unexpectedly large count,
// and never let malformed negative counts reduce the configured warm floor.
func desiredRunnerTarget(minIdle, maxRunners, assigned int) int {
	if maxRunners <= 0 {
		return 0
	}
	minIdle = max(0, min(minIdle, maxWarmRunners, maxRunners))
	if assigned < 0 {
		assigned = 0
	}
	if assigned >= maxRunners-minIdle {
		return maxRunners
	}
	return minIdle + assigned
}

func (s *scaler) HandleDesiredRunnerCount(ctx context.Context, count int) (int, error) {
	// RunnerHub independently reconciles failed/disappeared provider workers. Re-read
	// active worker details on every delivery so dead, busy and safely removable
	// idle workers are reflected in the listener's capacity count.
	workers, err := s.hub.poolWorkers(ctx)
	if err != nil {
		return s.count(), fmt.Errorf("refresh RunnerHub active workers: %w", err)
	}
	budget := newRemovalBudget()
	if err := s.recoverRegistrations(ctx, workers, budget); err != nil {
		return s.count(), err
	}
	s.syncWorkers(workers)

	health, healthErr := s.hub.poolHealth(ctx)
	if healthErr == nil && len(health.OutdatedEgressWorkers) > 0 {
		workers = s.retireOutdatedWorkers(ctx, workers, health.OutdatedEgressWorkers, budget)
		// Retirement can change the advertised capacity before replacement.
		health, healthErr = s.hub.poolHealth(ctx)
	}
	assignedTarget := desiredRunnerTarget(0, s.max, count)
	minIdle := 0
	if healthErr == nil && health.WarmAllowed != nil && *health.WarmAllowed {
		minIdle = s.min
		if health.WarmTarget != nil {
			minIdle = min(minIdle, *health.WarmTarget)
		}
	}
	target := desiredRunnerTarget(minIdle, s.max, count)
	if s.count() >= assignedTarget {
		s.clearAdmissionDemand(ctx)
	}
	// Missing health is not a request to tear down an existing reserve.
	if healthErr != nil && s.min > 0 && s.count() >= assignedTarget {
		return s.count(), nil
	}
	if s.count() > target {
		s.retireIdleWorkers(ctx, workers, health.RetireRunners, s.count()-target, 0, budget)
		return s.count(), nil
	}
	if healthErr != nil {
		if s.count() < target {
			return s.count(), fmt.Errorf("check RunnerHub pool capacity: %w", healthErr)
		}
		return s.count(), nil
	}
	if health.MaxIdleAgeSeconds > 0 && s.count() > assignedTarget {
		s.retireIdleWorkers(ctx, workers, health.RetireRunners, s.count()-assignedTarget, health.MaxIdleAgeSeconds, budget)
		// Retirement can change the advertised capacity before replacement.
		if s.count() < target {
			health, err = s.hub.poolHealth(ctx)
			if err != nil {
				return s.count(), fmt.Errorf("refresh RunnerHub capacity after idle rotation: %w", err)
			}
		}
	}
	return s.provisionRunners(ctx, ctx, health, assignedTarget, target)
}

func (s *scaler) provisionRunners(ctx, preflight context.Context, health poolHealthResponse, assignedTarget, target int) (int, error) {
	for s.count() < target {
		warm := s.count() >= assignedTarget
		if warm {
			s.clearAdmissionDemand(ctx)
			if !health.canProvisionWarm(s.count()) {
				break
			}
		}
		capacity, err := s.checkAdmission(preflight, health, assignedTarget, warm)
		if err != nil {
			return s.count(), fmt.Errorf("check RunnerHub pool capacity: %w", err)
		}
		if !capacity.Healthy {
			s.logger.Info("waiting for RunnerHub capacity", "pool", s.hub.poolID, "active", s.count(), "target", target, "reasons", capacity.Reasons)
			break
		}

		// A new broker delivery invalidates a background capacity check and
		// any pre-registration cooldown wait. Once GitHub returns a runner ID,
		// finish admission or cleanup under the listener lifetime.
		if err := preflight.Err(); err != nil {
			return s.count(), err
		}
		now := time.Now()
		name := s.runnerName(now.UnixNano())
		request, err := s.journal.noteRequest(name, now)
		if err != nil {
			return s.count(), fmt.Errorf("note runner request: %w", err)
		}
		jit, err := s.github.GenerateJitRunnerConfig(preflight, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, s.scaleSetID)
		if err != nil {
			return s.count(), fmt.Errorf("generate jit: %w", err)
		}
		if jit == nil || jit.Runner == nil || jit.Runner.ID <= 0 {
			return s.count(), errors.New("github returned incomplete scale-set jit configuration")
		}

		runnerID := int64(jit.Runner.ID)
		wr, err := s.admitRegistration(ctx, registration{Name: name, ID: runnerID, request: request}, jit.EncodedJITConfig, !warm && capacity.AdmissionFairness, warm)
		if err != nil {
			if !errors.Is(err, errScaleAdmissionUnconfirmed) && isRunnerHubConflict(err) {
				s.logger.Info("RunnerHub capacity changed before provisioning; cleaned generated GitHub runner and will retry", "pool", s.hub.poolID, "runner", name)
				break
			}
			return s.count(), fmt.Errorf("provision RunnerHub worker: %w", err)
		}
		s.mu.Lock()
		s.names[name] = wr.ID
		s.mu.Unlock()
		s.logger.Info("provisioning runner", "runner", name, "worker", wr.ID, "githubRunnerID", runnerID)
		if s.count() < target {
			health, err = s.hub.poolHealth(preflight)
			if err != nil {
				return s.count(), fmt.Errorf("refresh RunnerHub pool capacity: %w", err)
			}
		}
	}
	if s.count() >= assignedTarget {
		s.clearAdmissionDemand(ctx)
	}
	return s.count(), nil
}

func idleSince(worker workerResponse) time.Time {
	if !worker.RegisteredAt.IsZero() {
		return worker.RegisteredAt
	}
	return worker.RegistrationStartedAt
}

func idleWorker(worker workerResponse) bool {
	return worker.State == "ready" && worker.ID != "" && worker.RunnerName != "" && worker.GitHubRunnerID > 0 &&
		worker.QueuedAt.IsZero() && worker.StartedAt.IsZero() && worker.AcquiredAt.IsZero() && worker.CompletedAt.IsZero() &&
		worker.JobResult == "" && worker.WorkflowRunID == 0 && worker.GitHubJobID == "" && worker.GitHubStartedAt.IsZero() &&
		strings.TrimSpace(worker.JobID) == "" && strings.TrimSpace(worker.JobName) == ""
}

func (s *scaler) HandleJobStarted(ctx context.Context, info *scaleset.JobStarted) error {
	started := time.Now().UTC()
	err := s.hub.event(ctx, scaleEvent{
		RunnerName:      info.RunnerName,
		GitHubRunnerID:  int64(info.RunnerID),
		State:           "busy",
		Repository:      repoName(info.OwnerName, info.RepositoryName),
		WorkflowRef:     info.JobWorkflowRef,
		WorkflowRunID:   info.WorkflowRunID,
		JobID:           info.JobID,
		JobName:         info.JobDisplayName,
		QueuedAt:        info.QueueTime,
		AcquiredAt:      info.ScaleSetAssignTime,
		StartedAt:       started,
		RunnerRequestID: info.RunnerRequestID,
	})
	if err == nil {
		return nil
	}

	// GitHub may replay JobStarted after the ephemeral runner was cleaned up.
	// Never terminate the scale-set listener for a confirmed stale event.
	// Preserve errors for still-active workers and failed lookups so genuine
	// control-plane inconsistencies are not silently acknowledged.
	var httpErr *runnerHubHTTPError
	if !errors.As(err, &httpErr) || httpErr.Path != "/api/v1/scale-events" || httpErr.StatusCode != http.StatusNotFound {
		return err
	}
	active, lookupErr := s.hub.activeWorkers(ctx)
	if lookupErr != nil {
		return fmt.Errorf("verify missing scale-set worker: %w (active lookup: %v)", err, lookupErr)
	}
	if _, exists := active[info.RunnerName]; exists {
		return fmt.Errorf("started-job runner %q is active despite missing-worker response: %w", info.RunnerName, err)
	}
	s.mu.Lock()
	delete(s.names, info.RunnerName)
	s.mu.Unlock()
	s.logger.Warn("ignoring stale started-job event for removed worker",
		"pool", s.hub.poolID, "runner", info.RunnerName,
		"workflowRunID", info.WorkflowRunID, "jobID", info.JobID)
	return nil
}

func (s *scaler) HandleJobCompleted(ctx context.Context, info *scaleset.JobCompleted) error {
	completed := info.FinishTime
	if completed.IsZero() {
		completed = time.Now().UTC()
	}
	if err := s.hub.event(ctx, scaleEvent{
		RunnerName:      info.RunnerName,
		GitHubRunnerID:  int64(info.RunnerID),
		State:           "completed",
		Repository:      repoName(info.OwnerName, info.RepositoryName),
		WorkflowRef:     info.JobWorkflowRef,
		WorkflowRunID:   info.WorkflowRunID,
		JobID:           info.JobID,
		JobName:         info.JobDisplayName,
		QueuedAt:        info.QueueTime,
		AcquiredAt:      info.ScaleSetAssignTime,
		CompletedAt:     completed,
		Result:          info.Result,
		RunnerRequestID: info.RunnerRequestID,
	}); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.names, info.RunnerName)
	s.mu.Unlock()
	return nil
}

type managedConfig struct {
	RegistrationURL   string   `json:"registrationUrl"`
	Name              string   `json:"name"`
	Labels            []string `json:"labels,omitempty"`
	RunnerGroup       string   `json:"runnerGroup,omitempty"`
	PoolID            string   `json:"poolId"`
	MinRunners        int      `json:"minRunners"`
	MaxRunners        int      `json:"maxRunners"`
	AppInstallationID int64    `json:"appInstallationId"`

	RunnerGroupID       int      `json:"runnerGroupId,omitempty"`
	AllowedRepositories []string `json:"allowedRepositories,omitempty"`

	// SessionRefresh is part of the fingerprint, so a new value makes the
	// manager close this pool's message session and open a new one.
	SessionRefresh string `json:"sessionRefresh,omitempty"`
}

type managedListener struct {
	identity       managedScaleSetIdentity
	cancel         context.CancelFunc
	fingerprint    string
	ready          bool
	stopping       bool
	closeDetail    string
	closeStarted   time.Time
	recoveryDetail string
	installation   *atomic.Int64
	jobStats       *jobStatsCell
}

func (l *managedListener) recordClosing(detail string, now time.Time) {
	l.ready = false
	l.closeDetail = detail
	if l.closeStarted.IsZero() {
		l.closeStarted = now
	}
}

// Cleanup and reconnect backoff both begin when polling stops. The manager
// still requires confirmed release and checks installation cooldowns before
// starting another session.
func (l managedListener) retryAt(now time.Time, delay time.Duration) time.Time {
	if l.closeStarted.IsZero() {
		return now.Add(delay)
	}
	return now.Add(max(0, delay-now.Sub(l.closeStarted)))
}

func (l managedListener) shouldReportStatus() bool {
	return !l.stopping || l.closeDetail != ""
}

func (l managedListener) status() (state, detail string) {
	if l.closeDetail != "" {
		return "backing_off", l.closeDetail
	}
	if l.ready {
		return "ready", l.recoveryDetail
	}
	return "starting", ""
}

// A GitHub message session belongs to the scale set, independent of which
// RunnerHub pool or GitHub App installation is configured to manage it.
type managedScaleSetIdentity struct {
	registrationURL string
	group           string
	name            string
}

func (c managedConfig) scaleSetIdentity() managedScaleSetIdentity {
	group := strings.TrimSpace(c.RunnerGroup)
	if c.RunnerGroupID > 0 {
		group = "id:" + strconv.Itoa(c.RunnerGroupID)
	} else if group == "" {
		group = scaleset.DefaultRunnerGroup
	}
	return managedScaleSetIdentity{
		registrationURL: strings.TrimRight(strings.ToLower(strings.TrimSpace(c.RegistrationURL)), "/"),
		group:           strings.ToLower(group),
		name:            strings.ToLower(strings.TrimSpace(c.Name)),
	}
}

func scaleSetSessionOwner(active map[string]managedListener, identity managedScaleSetIdentity) string {
	for poolID, listener := range active {
		if listener.identity == identity {
			return poolID
		}
	}
	return ""
}

func listenerMayClaimScaleSet(ctx context.Context, hub runnerHubClient, active map[string]managedListener,
	poolID string, identity managedScaleSetIdentity) bool {
	if !listenerMayStart(poolID, active) {
		return false
	}
	if owner := scaleSetSessionOwner(active, identity); owner != "" {
		_ = hub.scaleSetStatus(ctx, poolID, "error", "GitHub scale-set session is already owned by pool "+owner)
		return false
	}
	return true
}

type listenerRetryState struct {
	attempt      int
	nextAttempt  time.Time
	fingerprint  string
	lastFailure  string
	firstFailure time.Time
	upstreamInfo string
}

// Keep the last failure visible across manager reconciliation ticks, even
// when the listener is temporarily not running. The previous code replaced the
// original error with only a "restart delayed" timestamp on every tick.
func listenerRetryStatus(retry listenerRetryState) string {
	detail := fmt.Sprintf("listener retry attempt=%d at %s", retry.attempt, retry.nextAttempt.UTC().Format(time.RFC3339))
	if retry.lastFailure != "" {
		detail += "; last failure: " + retry.lastFailure
	}
	if retry.upstreamInfo != "" {
		detail += " (" + retry.upstreamInfo + ")"
	}
	return detail
}

// A pool can wait minutes for its turn if many others keep failing. Say so,
// or it looks silent. Every change is audited, so the text has no times. It
// also leaves out upstreamInfo, whose cooldown has always ended by now.
func listenerWaitingTurn(retry listenerRetryState) (state, detail string) {
	detail = "waiting for its turn to connect to GitHub"
	if retry.lastFailure == "" {
		return "pending", detail
	}
	return "backing_off", detail + "; last failure: " + retry.lastFailure
}

// Record a successful 409 recovery as a resolved incident, never as a warning.
// Only fixed failure classifications are accepted in server-backed status.
func listenerRecoveryStatus(retry listenerRetryState, at time.Time) string {
	if retry.attempt == 0 || retry.lastFailure != "GitHub message session conflict (409)" {
		return ""
	}
	elapsed := at.Sub(retry.firstFailure)
	if retry.firstFailure.IsZero() || elapsed < 0 {
		elapsed = 0
	}
	return fmt.Sprintf("recovered from transient GitHub message session conflict (409) after %d retries in %s at %s",
		retry.attempt, elapsed.Round(time.Second), at.UTC().Format(time.RFC3339))
}

var http409Token = regexp.MustCompile(`(?:^|[^a-z0-9])(?:(?:http(?:/[^ ]+)?[ :]+|status(?: code)?[ :=]+|response[ :]+)409|409[ :]+conflict)(?:[^0-9]|$)`)

func listenerFailureSummary(err error) string {
	if err == nil {
		return ""
	}
	var hubErr *runnerHubHTTPError
	if errors.As(err, &hubErr) && hubErr.StatusCode == http.StatusConflict {
		if hubErr.Path == "/api/v1/scale-events" {
			return "RunnerHub scale-event conflict (409)"
		}
		return "RunnerHub control-plane conflict (409)"
	}
	if hubErr != nil && hubErr.StatusCode == http.StatusForbidden {
		// The body can quote GitHub, so name the refused step and leave the
		// reason to the control plane's own log.
		switch {
		case strings.HasSuffix(hubErr.Path, "/scale-admission"):
			return "RunnerHub control plane refused runner admission (403); see the control-plane log"
		case strings.HasSuffix(hubErr.Path, "/scale-workers"):
			return "RunnerHub control plane refused the runner registration (403); see the audit log"
		default:
			return "RunnerHub control plane denied the request (403)"
		}
	}
	var closeErr *sessionCloseError
	if errors.As(err, &closeErr) {
		return closeErr.Error()
	}
	var limited *scaleset.RateLimitError
	if errors.As(err, &limited) && (limited.StatusCode == http.StatusTooManyRequests || limited.StatusCode == http.StatusForbidden) {
		return fmt.Sprintf("upstream rate limited (%d)", limited.StatusCode)
	}
	// Never persist raw upstream errors: they can include credentials, URLs,
	// headers, or response bodies. Only fixed classifications are safe here.
	message := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "request deadline exceeded"
	case errors.Is(err, scaleset.UnauthorizedError):
		return "upstream authentication failed (401)"
	case strings.Contains(message, "scale-set worker not found"):
		return "scale-set worker not found (404)"
	case http409Token.MatchString(message) || strings.Contains(message, "message session conflict") || strings.Contains(message, "message-session conflict"):
		return "GitHub message session conflict (409)"
	case strings.Contains(message, "429"):
		return "upstream rate limited (429)"
	case strings.Contains(message, "403"):
		return "upstream authorization denied (403)"
	case strings.Contains(message, "404"):
		return "upstream resource not found (404)"
	default:
		return "listener operation failed (details withheld)"
	}
}

func beginListenerStop(active map[string]managedListener, key string) bool {
	running, ok := active[key]
	if !ok || running.stopping {
		return false
	}
	if running.cancel != nil {
		running.cancel()
	}
	running.ready = false
	running.stopping = true
	active[key] = running
	return true
}

func listenerMayStart(key string, active map[string]managedListener) bool {
	_, exists := active[key]
	return !exists
}

func listenerRetryDelay(attempt int, _ string) time.Duration {
	// Process-random jitter prevents separate managers retrying the same pool
	// on the same deterministic schedule after a broker session conflict.
	return listenerRetryDelayWithJitter(attempt, mathrand.Int63n)
}

func listenerRetryDelayWithJitter(attempt int, randomIntn func(int64) int64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := 10 * time.Second
	for i := 1; i < attempt && base < 5*time.Minute; i++ {
		base *= 2
		if base > 5*time.Minute {
			base = 5 * time.Minute
		}
	}
	jitterMax := base / 4
	if jitterMax <= 0 {
		return base
	}
	if randomIntn == nil {
		randomIntn = mathrand.Int63n
	}
	jitter := time.Duration(randomIntn(int64(jitterMax) + 1))
	if jitter < 0 || jitter > jitterMax {
		jitter = 0
	}
	if base+jitter > 5*time.Minute {
		return 5 * time.Minute
	}
	return base + jitter
}

type listenerResult struct {
	key         string
	fingerprint string
	ready       bool
	closeDetail string
	err         error
}

var errMessageSessionClose = errors.New("GitHub message session close failed")

func messageSessionCloseResult(runErr, closeErr error) error {
	if closeErr == nil {
		return runErr
	}
	closeErr = fmt.Errorf("%w: %w", errMessageSessionClose, closeErr)
	if runErr == nil {
		return closeErr
	}
	return errors.Join(runErr, closeErr)
}

// Never interpolate the upstream message-session close error into a
// server-backed status or audit field; it may include tokens or headers.
func blockedSessionCloseDetail(_ error) string {
	return "GitHub message session close failed; replacement blocked pending manager restart"
}

func blockListenerOnSessionCloseFailure(active map[string]managedListener, key string, resultErr error) bool {
	if !errors.Is(resultErr, errMessageSessionClose) {
		return false
	}
	running, ok := active[key]
	if !ok {
		return false
	}
	running.ready = false
	running.stopping = true
	running.closeDetail = ""
	active[key] = running
	return true
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	dynamic, err := boolEnv("RUNNERHUB_DYNAMIC_CONFIG", false)
	if err != nil {
		slog.Error("configuration", "error", err)
		os.Exit(2)
	}
	if dynamic {
		base, err := loadManagerConfig(ctx)
		if errors.Is(err, context.Canceled) {
			return // Stopped while waiting for a GitHub App.
		}
		if err != nil {
			slog.Error("configuration", "error", err)
			os.Exit(2)
		}
		if err := runDynamicManager(ctx, base); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("scale-set manager stopped", "error", err)
			os.Exit(1)
		}
		return
	}

	c, err := loadConfig()
	if err != nil {
		slog.Error("configuration", "error", err)
		os.Exit(2)
	}
	if err := runListener(ctx, ctx, c, func() {
		if err := setReadiness(true); err != nil {
			slog.Error("publish scale-set readiness", "error", err)
		}
	}, nil); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("listener stopped", "error", err)
		os.Exit(1)
	}
}

func loadManagerConfig(ctx context.Context) (config, error) {
	c := config{
		ControlURL:   strings.TrimRight(os.Getenv("RUNNERHUB_CONTROL_URL"), "/"),
		ControlToken: os.Getenv("RUNNERHUB_CONTROL_TOKEN"),
		PAT:          os.Getenv("RUNNERHUB_GITHUB_TOKEN"),
		AppClientID:  os.Getenv("RUNNERHUB_GITHUB_APP_CLIENT_ID"),
	}
	var err error
	if c.AllowInsecureHTTP, err = boolEnv("RUNNERHUB_ALLOW_INSECURE_HTTP", false); err != nil {
		return c, err
	}
	if path := os.Getenv("RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"); path != "" {
		// #nosec G703 -- this path is supplied by trusted service configuration.
		b, err := os.ReadFile(path)
		if err != nil {
			return c, fmt.Errorf("read github app key: %w", err)
		}
		c.AppPrivateKey = string(b)
	}
	if c.AppClientID == "" && c.AppPrivateKey == "" && c.PAT == "" {
		if dir := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_DIR")); dir != "" {
			if c.AppClientID, c.AppPrivateKey, err = waitForSavedGitHubApp(ctx, dir, 10*time.Second); err != nil {
				return c, err
			}
		}
	}
	if c.ControlURL == "" {
		return c, errors.New("RUNNERHUB_CONTROL_URL is required in dynamic mode")
	}
	if err := requireProtectedURL(c.ControlURL, c.AllowInsecureHTTP, "RunnerHub control"); err != nil {
		return c, err
	}
	if c.ControlToken == "" && !loopbackURL(c.ControlURL) {
		return c, errors.New("RUNNERHUB_CONTROL_TOKEN is required for a non-loopback control URL")
	}
	app := scaleset.GitHubAppAuth{ClientID: c.AppClientID, InstallationID: 1, PrivateKey: c.AppPrivateKey}
	if app.Validate() != nil && c.PAT == "" {
		return c, errors.New("github app client id/private key or RUNNERHUB_GITHUB_TOKEN are required")
	}
	return c, nil
}

// listenerStartOrder starts after each installation's previous winner and wraps
// once. Otherwise two pools that repeatedly connect then fail can alternate
// forever, keeping later pools from ever getting a session.
func listenerStartOrder(desired map[string]managedConfig, lastStarted map[int64]string) []string {
	poolIDs := make([]string, 0, len(desired))
	for key := range desired {
		poolIDs = append(poolIDs, key)
	}
	sort.Slice(poolIDs, func(i, j int) bool {
		a, b := poolIDs[i], poolIDs[j]
		wrappedA := a <= lastStarted[desired[a].AppInstallationID]
		wrappedB := b <= lastStarted[desired[b].AppInstallationID]
		if wrappedA != wrappedB {
			return !wrappedA
		}
		return a < b
	})
	return poolIDs
}

// startCandidates lists the pools that may start now. After a tick, turnOf is
// zero and every pool may. When a pool becomes ready, only the others of its
// GitHub App installation may, and none that failed: a listener can connect
// and then fail, so passing the turn to those would repeat bursts of sessions
// for as long as GitHub has the problem.
func startCandidates(desired map[string]managedConfig, lastStarted map[int64]string, retries map[string]listenerRetryState, turnOf int64) []string {
	poolIDs := listenerStartOrder(desired, lastStarted)
	if turnOf == 0 {
		return poolIDs
	}
	return slices.DeleteFunc(poolIDs, func(key string) bool {
		_, failed := retries[key]
		return failed || desired[key].AppInstallationID != turnOf
	})
}

func runDynamicManager(ctx context.Context, base config) error {
	hub := runnerHubClient{
		base:  base.ControlURL,
		token: base.ControlToken,
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	active := map[string]managedListener{}
	desired := map[string]managedConfig{}
	retries := map[string]listenerRetryState{}
	lastStarted := map[int64]string{}
	rateLimits := map[int64]*githubRateLimitTracker{}
	trackerFor := func(installationID int64) *githubRateLimitTracker {
		tracker := rateLimits[installationID]
		if tracker == nil {
			tracker = &githubRateLimitTracker{}
			rateLimits[installationID] = tracker
		}
		return tracker
	}
	results := make(chan listenerResult, 64)
	var listeners sync.WaitGroup
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	updateReadiness := func() {
		ready := allDesiredListenersReady(desired, active)
		if err := setReadiness(ready); err != nil {
			slog.Error("update scale-set manager readiness", "ready", ready, "error", err)
		}
	}

	// See startCandidates for turnOf.
	reconcile := func(turnOf int64) {
		if ctx.Err() != nil {
			return
		}
		var remote []managedConfig
		if err := hub.do(ctx, http.MethodGet, "/api/v1/scalesets/configs", nil, &remote); err != nil {
			_ = setReadiness(false)
			slog.Error("load dynamic scale-set configs", "error", err)
			return
		}
		nextDesired := map[string]managedConfig{}
		for _, item := range remote {
			if item.PoolID == "" || item.RegistrationURL == "" || item.Name == "" || item.AppInstallationID <= 0 {
				slog.Error("ignoring invalid dynamic scale-set config", "pool", item.PoolID, "registrationURL", item.RegistrationURL)
				continue
			}
			nextDesired[item.PoolID] = item
		}
		desired = nextDesired

		for key, running := range active {
			item, ok := desired[key]
			running.useInstallation(item.AppInstallationID)
			if !ok || configFingerprint(item) != running.fingerprint {
				if beginListenerStop(active, key) {
					delete(retries, key)
					if ok && running.closeDetail == "" {
						_ = hub.scaleSetStatus(ctx, key, "starting", "waiting for the previous message session to close")
					}
				}
				if !ok || running.closeDetail == "" {
					continue
				}
			}
			if !running.shouldReportStatus() {
				continue
			}
			_ = hub.reportStatus(ctx, running.report(key, time.Now()))
		}
		// Launch one new listener per GitHub App installation per cycle.
		// Starting every configured repository at once produces a burst of
		// scale-set auth/discovery calls on shared GitHub App credentials.
		poolIDs := startCandidates(desired, lastStarted, retries, turnOf)
		startedInstallations := map[int64]bool{}
		for _, key := range poolIDs {
			item := desired[key]
			identity := item.scaleSetIdentity()
			if !listenerMayClaimScaleSet(ctx, hub, active, key, identity) {
				continue
			}
			fingerprint := configFingerprint(item)
			if retry, ok := retries[key]; ok {
				if retry.fingerprint != fingerprint {
					delete(retries, key)
				} else if retry.nextAttempt.After(time.Now()) {
					_ = hub.scaleSetStatus(ctx, key, "backing_off", listenerRetryStatus(retry))
					continue
				}
			}
			tracker := trackerFor(item.AppInstallationID)
			if until, ok := tracker.cooldown(time.Now()); ok {
				detail := "GitHub rate-limit cooldown until " + until.UTC().Format(time.RFC3339)
				if rateDetail := tracker.detail(time.Now()); rateDetail != "" {
					detail += " (" + rateDetail + ")"
				}
				_ = hub.scaleSetStatus(ctx, key, "backing_off", detail)
				continue
			}
			if startedInstallations[item.AppInstallationID] {
				state, detail := listenerWaitingTurn(retries[key])
				_ = hub.scaleSetStatus(ctx, key, state, detail)
				continue
			}
			cfg := configFromManaged(base, item)
			cfg.rateLimit = tracker
			cfg.cleanupInstallation = &atomic.Int64{}
			cfg.jobStats = &jobStatsCell{}
			childCtx, childCancel := context.WithCancel(ctx)
			active[key] = managedListener{identity: identity, cancel: childCancel, fingerprint: fingerprint, installation: cfg.cleanupInstallation, jobStats: cfg.jobStats}
			startedInstallations[item.AppInstallationID] = true
			lastStarted[item.AppInstallationID] = key
			_ = hub.scaleSetStatus(ctx, key, "starting", "")
			slog.Info("starting managed scale-set listener", "pool", key, "repository", item.RegistrationURL, "name", item.Name)
			listeners.Add(1)
			go func(key, fingerprint string, cfg config) {
				defer listeners.Done()
				defer childCancel()
				sendResult := func(result listenerResult) {
					select {
					case results <- result:
					case <-ctx.Done():
					}
				}
				err := runListener(childCtx, ctx, cfg, func() {
					sendResult(listenerResult{key: key, fingerprint: fingerprint, ready: true})
				}, func(detail string) {
					sendResult(listenerResult{key: key, fingerprint: fingerprint, closeDetail: detail})
				})
				sendResult(listenerResult{key: key, fingerprint: fingerprint, err: err})
			}(key, fingerprint, cfg)
		}
		updateReadiness()
		slog.Info("scale-set manager reconciled", "desired", len(desired), "active", len(active), "ready", allDesiredListenersReady(desired, active))
	}

	if err := setReadiness(false); err != nil {
		slog.Error("clear initial scale-set readiness", "error", err)
	}
	reconcile(0)
	for {
		select {
		case <-ctx.Done():
			for _, running := range active {
				running.cancel()
			}
			_ = setReadiness(false)
			stopped := make(chan struct{})
			go func() {
				listeners.Wait()
				close(stopped)
			}()
			timer := time.NewTimer(8 * time.Second)
			defer timer.Stop()
			select {
			case <-stopped:
			case <-timer.C:
				slog.Warn("timed out waiting for scale-set message sessions to close during shutdown")
			}
			return ctx.Err()
		case <-ticker.C:
			reconcile(0)
		case result := <-results:
			running, ok := active[result.key]
			if !ok || running.fingerprint != result.fingerprint {
				continue
			}
			if result.closeDetail != "" {
				running.recordClosing(result.closeDetail, time.Now())
				active[result.key] = running
				// A slow control-plane POST must not keep local readiness green.
				updateReadiness()
				state, detail := running.status()
				_ = hub.scaleSetStatus(ctx, result.key, state, detail)
				continue
			}
			if result.ready {
				if running.stopping {
					continue
				}
				firstReady := !running.ready
				running.ready = true
				if retry, ok := retries[result.key]; ok && retry.fingerprint == result.fingerprint {
					running.recoveryDetail = listenerRecoveryStatus(retry, time.Now())
				}
				active[result.key] = running
				delete(retries, result.key)
				updateReadiness()
				_ = hub.reportStatus(ctx, running.report(result.key, time.Now()))
				if firstReady {
					// Give the next pool its turn now. With many pools, one start
					// per tick would leave the last without jobs for minutes after
					// every restart.
					reconcile(desired[result.key].AppInstallationID)
				}
				continue
			}
			if blockListenerOnSessionCloseFailure(active, result.key, result.err) {
				// Upstream Close errors can include request/credential material.
				// Never persist or log the raw error in a dashboard or audit entry.
				detail := blockedSessionCloseDetail(result.err)
				_ = hub.scaleSetStatus(ctx, result.key, "error", detail)
				slog.Error("blocking scale-set listener replacement after message session close failure", "pool", result.key, "failure", listenerFailureSummary(result.err))
				updateReadiness()
				continue
			}

			delete(active, result.key)
			if running.stopping {
				updateReadiness()
				// Do not start a replacement until runListener has returned, which
				// includes closing its GitHub message session.
				reconcile(0)
				continue
			}
			if result.err != nil && !errors.Is(result.err, context.Canceled) {
				prev := retries[result.key]
				attempt := prev.attempt + 1
				now := time.Now()
				retry := listenerRetryState{
					attempt: attempt, nextAttempt: running.retryAt(now, listenerRetryDelay(attempt, result.key)),
					fingerprint: result.fingerprint, lastFailure: listenerFailureSummary(result.err), firstFailure: prev.firstFailure,
				}
				if item, ok := desired[result.key]; ok {
					tracker := trackerFor(item.AppInstallationID)
					if until, limited := tracker.cooldown(now); limited && until.After(retry.nextAttempt) {
						retry.nextAttempt = until
					}
					retry.upstreamInfo = tracker.detail(now)
				}
				if retry.firstFailure.IsZero() {
					retry.firstFailure = now
				}
				retries[result.key] = retry
				_ = hub.scaleSetStatus(ctx, result.key, "backing_off", listenerRetryStatus(retry))
				slog.Error("managed scale-set listener stopped; backing off", "pool", result.key, "retryAt", retry.nextAttempt, "attempt", retry.attempt, "failure", retry.lastFailure)
			}
			updateReadiness()
		}
	}
}

func allDesiredListenersReady(desired map[string]managedConfig, active map[string]managedListener) bool {
	if len(desired) == 0 {
		return true
	}
	for key := range desired {
		listener, ok := active[key]
		if !ok || !listener.ready {
			return false
		}
	}
	return true
}

func configFingerprint(c managedConfig) string {
	b, _ := json.Marshal(c)
	return string(b)
}

func configFromManaged(base config, remote managedConfig) config {
	c := base
	c.RegistrationURL = remote.RegistrationURL
	c.Name = remote.Name
	c.Labels = remote.Labels
	c.RunnerGroup = remote.RunnerGroup
	c.RunnerGroupID = remote.RunnerGroupID
	c.AllowedRepositories = remote.AllowedRepositories
	if c.RunnerGroupID > 0 {
		// Managed organization pools require the verified App installation.
		c.PAT = ""
	}
	c.PoolID = remote.PoolID
	c.MinRunners = remote.MinRunners
	c.MaxRunners = remote.MaxRunners
	c.AppInstallationID = remote.AppInstallationID
	if c.RunnerGroup == "" {
		c.RunnerGroup = scaleset.DefaultRunnerGroup
	}
	return c
}

func runListener(ctx, managerCtx context.Context, c config, onReady func(), onClosing func(string)) (runErr error) {
	if c.MaxRunners < 1 || c.MinRunners < 0 || c.MinRunners > c.MaxRunners {
		return errors.New("invalid min/max runner values")
	}
	if err := requireProtectedURL(c.RegistrationURL, c.AllowInsecureHTTP, "GitHub registration"); err != nil {
		return err
	}
	allowed, err := c.organizationRepositories()
	if err != nil {
		return err
	}
	gh, err := c.client()
	if err != nil {
		return fmt.Errorf("github client: %w", err)
	}

	groupID, err := c.listenerGroupID(ctx, gh)
	if err != nil {
		return fmt.Errorf("runner group: %w", err)
	}

	labels := make([]scaleset.Label, 0, len(c.Labels))
	for _, l := range c.Labels {
		labels = append(labels, scaleset.Label{Name: l})
	}
	if len(labels) == 0 {
		labels = []scaleset.Label{{Name: c.Name}}
	}

	set, err := gh.GetRunnerScaleSet(ctx, groupID, c.Name)
	if err != nil {
		return fmt.Errorf("get scale set: %w", err)
	}
	if set == nil {
		set, err = gh.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          c.Name,
			RunnerGroupID: groupID,
			Labels:        labels,
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return fmt.Errorf("create scale set: %w", err)
		}
	}
	if err := validateExistingScaleSet(set, groupID, labels); err != nil {
		return fmt.Errorf("verify scale set: %w", err)
	}

	gh.SetSystemInfo(scaleset.SystemInfo{
		System:     "runnerhub",
		Subsystem:  "scaleset",
		Version:    "0.3.0",
		CommitSHA:  "unknown",
		ScaleSetID: set.ID,
	})

	registration, err := url.Parse(c.RegistrationURL)
	if err != nil {
		return errors.New("invalid registration URL")
	}
	hub := runnerHubClient{
		listenerScope: strings.Trim(registration.Path, "/"),
		runnerGroupID: groupID,
		base:          c.ControlURL,
		token:         c.ControlToken,
		poolID:        c.PoolID,
		http:          &http.Client{Timeout: 30 * time.Second},
	}
	limit, err := hub.poolLimit(ctx)
	if err != nil {
		return fmt.Errorf("runnerhub pool: %w", err)
	}
	if limit > 0 && c.MaxRunners > limit {
		slog.Warn("clamping scale-set max runners to pool max concurrency", "configured", c.MaxRunners, "poolMax", limit, "pool", c.PoolID)
		c.MaxRunners = limit
	}
	if c.MinRunners > c.MaxRunners {
		return errors.New("min runners exceeds effective pool maximum")
	}

	// Validate capacity support before creating a GitHub message session.
	// Older controllers missing capacityLimit must be upgraded first.
	initialCapacity, err := hub.advertisedCapacity(ctx, c.MaxRunners)
	if err != nil {
		return fmt.Errorf("initial scale-set capacity: %w", err)
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "runnerhub"
	}
	sessions, err := gh.MessageSessionClient(ctx, set.ID, hostname)
	if err != nil {
		return fmt.Errorf("message session: %w", err)
	}
	defer func() {
		retryDelay := func(attempt int) time.Duration {
			delay := listenerRetryDelay(attempt, c.PoolID)
			if until, limited := c.rateLimit.requestCooldown(time.Now(), false); limited {
				delay = max(delay, time.Until(until))
			}
			return delay
		}
		reportRetry := sessionCloseReporter(ctx, c.PoolID, set.ID, runErr, onClosing)
		if err := closeGitHubMessageSession(managerCtx, sessions.Session().SessionID.String(), sessions.Close, retryDelay, reportRetry); err != nil {
			slog.Warn("close GitHub scale-set message session", append(sessionCloseLogFields(err),
				"pool", c.PoolID, "scaleSetID", set.ID)...)
			runErr = messageSessionCloseResult(runErr, err)
		}
	}()

	journal, err := openRegistrationJournal(c, set.ID)
	if err != nil {
		return fmt.Errorf("open registration journal: %w", err)
	}
	sc := &scaler{
		allowedRepositories: allowed,

		journal:      journal,
		min:          c.MinRunners,
		max:          c.MaxRunners,
		scaleSetID:   set.ID,
		github:       gh,
		jobs:         sessions,
		hub:          hub,
		logger:       slog.Default(),
		jobStats:     c.jobStats,
		readScaleSet: gh.GetRunnerScaleSetByID,
	}

	capacity := &capacityPoller{Client: sessions, assigned: func() int { return sc.lastAssignedJobs }, capacity: initialCapacity}
	poller := &demandPoller{Client: capacity, scaler: sc}
	l, err := listener.New(poller, listener.Config{ScaleSetID: set.ID, MaxRunners: c.MaxRunners, Logger: slog.Default()})
	if err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	capacityCtx, stopCapacity := context.WithCancel(ctx)
	defer stopCapacity()
	go refreshAdvertisedCapacity(capacityCtx, hub, c.MaxRunners, capacity, initialCapacity, 10*time.Second)
	if err := sc.syncActiveWorkers(ctx); err != nil {
		return fmt.Errorf("recover registration owners: %w", err)
	}
	slog.Info("scale-set listener ready", "name", c.Name, "scaleSetID", set.ID, "pool", c.PoolID, "maxRunners", c.MaxRunners, "advertisedCapacity", initialCapacity)
	if onReady != nil {
		onReady()
	}
	if err := l.Run(ctx, sc); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

func validateExistingScaleSet(set *scaleset.RunnerScaleSet, groupID int, want []scaleset.Label) error {
	if set == nil || set.ID <= 0 {
		return errors.New("GitHub did not return a scale set ID")
	}
	if set.RunnerGroupID != groupID {
		return fmt.Errorf("runner group mismatch: existing=%d configured=%d", set.RunnerGroupID, groupID)
	}
	gotNames := make([]string, 0, len(set.Labels))
	wantNames := make([]string, 0, len(want))
	for _, l := range set.Labels {
		gotNames = append(gotNames, l.Name)
	}
	for _, l := range want {
		wantNames = append(wantNames, l.Name)
	}
	sort.Strings(gotNames)
	sort.Strings(wantNames)
	if strings.Join(gotNames, "\x00") != strings.Join(wantNames, "\x00") {
		return fmt.Errorf("label mismatch: existing=%v configured=%v", gotNames, wantNames)
	}
	return nil
}

func activeState(s string) bool {
	switch s {
	case "requested", "provisioning", "starting", "registering", "ready", "busy":
		return true
	}
	return false
}

func splitCSV(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func intEnv(k string, d int) (int, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", k, err)
	}
	return n, nil
}

func boolEnv(k string, d bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", k)
	}
	return b, nil
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requireProtectedURL(raw string, allow bool, label string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s URL is invalid", label)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && (allow || loopbackURL(raw))) {
		return nil
	}
	return fmt.Errorf("%s URL must use https; RUNNERHUB_ALLOW_INSECURE_HTTP is only for separately protected networks", label)
}

func repoName(owner, repo string) string {
	if owner == "" {
		return repo
	}
	if repo == "" {
		return owner
	}
	return owner + "/" + repo
}

// waitForSavedGitHubApp blocks until the control plane has saved a GitHub App
// created from the dashboard into dir (app.json plus private-key.pem).
func waitForSavedGitHubApp(ctx context.Context, dir string, poll time.Duration) (clientID, privateKey string, err error) {
	logged := false
	for {
		clientID, privateKey, ok, err := readSavedGitHubApp(dir)
		if err != nil {
			return "", "", err
		}
		if ok {
			slog.Info("using GitHub App created from the dashboard", "client_id", clientID)
			return clientID, privateKey, nil
		}
		if !logged {
			slog.Info("waiting for a GitHub App; create one from the RunnerHub dashboard", "dir", dir)
			logged = true
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(poll):
		}
	}
}

func readSavedGitHubApp(dir string) (clientID, privateKey string, ok bool, err error) {
	read := func(name string) ([]byte, error) {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path) // #nosec G703 -- trusted credential directory.
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s must be a regular file", path)
		}
		return os.ReadFile(path) // #nosec G304 G703 -- trusted credential directory.
	}
	// The control plane writes the key first; app.json marks a complete set.
	raw, err := read("app.json")
	if errors.Is(err, os.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var app struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(raw, &app); err != nil || strings.TrimSpace(app.ClientID) == "" {
		return "", "", false, fmt.Errorf("saved GitHub App in %s has no client id", dir)
	}
	key, err := read("private-key.pem")
	if err != nil {
		return "", "", false, err
	}
	return app.ClientID, string(key), true, nil
}
