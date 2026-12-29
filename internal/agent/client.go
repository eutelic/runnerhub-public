package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/hostinfo"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type AgentUpdater interface {
	Launch(context.Context, AgentUpdateSpec) error
}
type HostPortProber interface {
	ProbeHostPort(context.Context, int) (HostPortProbeResult, error)
}

// EgressChecker verifies in the background whether this host can enforce
// internet-only egress. RequestEgressCheck must not block.
type EgressChecker interface {
	RequestEgressCheck()
}

// JobDiagnosticsCollector returns evidence for a worker that failed after it
// was given a job, or nil. observed is the inspection that just ended the
// worker, or nil when the worker is about to be deleted.
type JobDiagnosticsCollector interface {
	CollectJobDiagnostics(ctx context.Context, handle provider.WorkerHandle, observed *provider.WorkerState) *core.JobDiagnostics
	// MarkJobDiagnosticsDelete replaces that last call when nothing is wanted.
	// A retried delete must know that an earlier one touched the containers.
	MarkJobDiagnosticsDelete(ctx context.Context, handle provider.WorkerHandle)
}
type ClientConfig struct {
	ControlPlaneURL   string
	EnrollmentToken   string
	CredentialFile    string
	Name              string
	Provider          string
	AgentVersion      string
	PlacementDomainID string
	// MachineFingerprints is collected once at startup; see
	// CollectMachineFingerprints.
	MachineFingerprints []core.MachineFingerprint
	HTTPClient          *http.Client
	AllowInsecureHTTP   bool
	PollInterval        time.Duration
	Updater             AgentUpdater
	HostPortProber      HostPortProber
	EgressChecker       EgressChecker
	// SendWakePacket replaces the network in tests.
	SendWakePacket func(ctx context.Context, mac string) error
	// JobDiagnostics is nil unless the host opted in.
	JobDiagnostics JobDiagnosticsCollector
	// Sleep is nil unless the host opted in.
	Sleep *SleepConfig
	// MachineClock reads the machine's clock for heartbeats; nil reports none.
	MachineClock func() *core.MachineClock
}
type storedCredential struct {
	HostID string `json:"hostId"`
	Token  string `json:"token"`
}
type Client struct {
	cfg       ClientConfig
	http      *http.Client
	providers map[string]provider.Provider

	mu                    sync.Mutex
	hostID                string
	token                 string
	poll                  time.Duration
	acceptsResourceAudit  bool
	acceptsHostCPU        bool
	acceptsJobDiagnostics bool
	acceptsMirrorAudit    bool
	acceptsMachineClock   bool
	// capturedJobs holds the provider IDs of workers whose capture the control
	// plane already has, until they are deleted.
	capturedJobs map[string]struct{}
	hostCPU      hostinfo.CPUSampler
	// acceptsMachineFingerprints follows the latest heartbeat response so a
	// rollback to an older controller stops the field after one rejection.
	acceptsMachineFingerprints bool
	acceptsCommandConcurrency  bool
	lastResourceAuditAt        time.Time
	// credentialUnsaved (guarded by mu) is set when the server rotated the
	// credential but writing it to CredentialFile failed. The in-memory token
	// stays authoritative (the server has already moved on) and persistence
	// is retried at the start of every heartbeat.
	credentialUnsaved bool
	// rejected is the stored credential the control plane refused. Enrollment
	// presents it so that machine setup does not create a second identity.
	rejected storedCredential
	// rejoinSettled is set by the first accepted heartbeat, which carried the
	// rejoin proof if there was one to give.
	rejoinSettled bool

	hbMu sync.Mutex

	workerMu    sync.Mutex
	workerTails map[string]chan struct{}
}

func NewClient(cfg ClientConfig, providers map[string]provider.Provider) (*Client, error) {
	if cfg.ControlPlaneURL == "" || cfg.Name == "" {
		return nil, errors.New("control plane url and name required")
	}
	u, err := url.Parse(cfg.ControlPlaneURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("control plane url must contain scheme, host, and optional path")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (cfg.AllowInsecureHTTP || loopbackHost(u.Hostname()))) {
		return nil, errors.New("control plane url must use https; to use http, only on a separately protected network, set RUNNERHUB_ALLOW_INSECURE_HTTP=true")
	}
	cfg.ControlPlaneURL = strings.TrimRight(cfg.ControlPlaneURL, "/")
	h := cfg.HTTPClient
	if h == nil {
		h = &http.Client{Timeout: 30 * time.Second}
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = 2 * time.Second
	}
	c := &Client{cfg: cfg, http: h, providers: providers, poll: poll}
	if cfg.CredentialFile != "" {
		cred, err := loadCredential(cfg.CredentialFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("load agent credential: %w", err)
		}
		if err == nil {
			c.hostID, c.token = cred.HostID, cred.Token
		}
	}
	if (c.hostID == "" || c.token == "") && strings.TrimSpace(cfg.EnrollmentToken) == "" {
		return nil, errors.New("enrollment token is required until a stored agent credential exists")
	}
	return c, nil
}

const maxConcurrentInspects = 8

func (c *Client) credentials() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hostID, c.token
}

func (c *Client) hasCredentials() bool {
	hostID, token := c.credentials()
	return hostID != "" && token != ""
}

func (c *Client) clearCredentials() {
	c.mu.Lock()
	if c.hostID != "" && c.token != "" {
		c.rejected = storedCredential{HostID: c.hostID, Token: c.token}
	}
	c.hostID, c.token = "", ""
	c.credentialUnsaved = false
	c.mu.Unlock()
}

// rejoinProof returns the proof for heartbeats of an agent that started with
// both a stored credential and an enrollment token, until one is accepted.
func (c *Client) rejoinProof() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rejoinSettled || c.hostID == "" || strings.TrimSpace(c.cfg.EnrollmentToken) == "" {
		return ""
	}
	return RejoinProof(c.cfg.EnrollmentToken, c.hostID)
}

func (c *Client) pollInterval() time.Duration {
	c.mu.Lock()
	d := c.poll
	c.mu.Unlock()
	if d <= 0 {
		return 2 * time.Second
	}
	return d
}

func (c *Client) supportsCommandConcurrency() bool {
	c.mu.Lock()
	ok := c.acceptsCommandConcurrency
	c.mu.Unlock()
	return ok
}

func isUnauthorizedError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "returned 401")
}

func (c *Client) Run(ctx context.Context) error {
	p := c.providers[c.cfg.Provider]
	if p == nil {
		return fmt.Errorf("provider %q not configured", c.cfg.Provider)
	}
	backoff := time.Second
	for {
		if !c.hasCredentials() {
			if strings.TrimSpace(c.cfg.EnrollmentToken) == "" {
				return errors.New("agent credential unavailable or rejected; provide RUNNERHUB_ENROLLMENT_TOKEN to re-enroll")
			}
			if err := c.enroll(ctx, p); err != nil {
				log.Printf("agent enrollment attempt failed: %v; retrying in %s", err, backoff)
				if err := waitBackoff(ctx, backoff); err != nil {
					return err
				}
				backoff = minDuration(backoff*2, 30*time.Second)
				continue
			}
			backoff = time.Second
		}
		err := c.runSession(ctx, p)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			if isUnauthorizedError(err) {
				c.clearCredentials()
				if strings.TrimSpace(c.cfg.EnrollmentToken) == "" {
					return errors.New("stored agent credential was rejected; provide RUNNERHUB_ENROLLMENT_TOKEN to re-enroll")
				}
			}
			if err := waitBackoff(ctx, backoff); err != nil {
				return err
			}
			backoff = minDuration(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
	}
}

func (c *Client) runSession(ctx context.Context, p provider.Provider) error {
	if err := c.sendHeartbeat(ctx, p); err != nil {
		return err
	}
	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	sessionErrCh := make(chan error, 1)
	reportFatal := func(err error) {
		if err == nil {
			return
		}
		select {
		case sessionErrCh <- err:
		default:
		}
		// A 401 after retrying any rotated token ends authorization for
		// the entire session, including in-flight creates and deletes.
		// Wait for provider cancellation and rollback before re-enrolling.
		cancelSession()
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.runHeartbeatLoop(sessionCtx, p, reportFatal)
	}()

	c.runCommandLoop(sessionCtx, p, &wg, reportFatal)
	wg.Wait()

	select {
	case err := <-sessionErrCh:
		return err
	default:
		return ctx.Err()
	}
}

func (c *Client) runHeartbeatLoop(ctx context.Context, p provider.Provider, reportFatal func(error)) {
	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()
	backoff := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := c.sendHeartbeat(ctx, p)
		if err == nil {
			backoff = time.Second
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if isUnauthorizedError(err) {
			reportFatal(err)
			return
		}
		log.Printf("agent heartbeat failed: %v; retrying in %s", err, backoff)
		if err := waitBackoff(ctx, backoff); err != nil {
			return
		}
		backoff = minDuration(backoff*2, 30*time.Second)
	}
}

type commandTracker struct {
	mu                sync.Mutex
	mutationsInFlight int
	inspectsInFlight  int
	slotFree          chan struct{}
	mutationDone      chan struct{}
}

func newCommandTracker() *commandTracker {
	return &commandTracker{
		slotFree:     make(chan struct{}, 1),
		mutationDone: make(chan struct{}, 1),
	}
}

func (t *commandTracker) pollQuery(concurrency bool) (limit int, inspectOnly, canPoll bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !concurrency {
		if t.mutationsInFlight > 0 || t.inspectsInFlight > 0 {
			return 0, false, false
		}
		return 1, false, true
	}
	availInspects := maxConcurrentInspects - t.inspectsInFlight
	if t.mutationsInFlight > 0 {
		if availInspects <= 0 {
			return 0, true, false
		}
		return availInspects, true, true
	}
	return availInspects + 1, false, true
}

func (t *commandTracker) start(typ CommandType) {
	t.mu.Lock()
	if !typ.UsesMutationSlot() {
		t.inspectsInFlight++
	} else {
		t.mutationsInFlight++
	}
	t.mu.Unlock()
}

func (t *commandTracker) finish(typ CommandType) {
	t.mu.Lock()
	mutationFinished := false
	if !typ.UsesMutationSlot() {
		t.inspectsInFlight--
	} else {
		t.mutationsInFlight--
		mutationFinished = t.mutationsInFlight == 0
	}
	t.mu.Unlock()
	if mutationFinished {
		select {
		case t.mutationDone <- struct{}{}:
		default:
		}
	}
	select {
	case t.slotFree <- struct{}{}:
	default:
	}
}

func (t *commandTracker) drainMutationDone() {
	select {
	case <-t.mutationDone:
	default:
	}
}

func (c *Client) runCommandLoop(ctx context.Context, p provider.Provider, wg *sync.WaitGroup, reportFatal func(error)) {
	tracker := newCommandTracker()
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		concurrency := c.supportsCommandConcurrency()
		limit, inspectOnly, canPoll := tracker.pollQuery(concurrency)
		if !canPoll {
			select {
			case <-ctx.Done():
				return
			case <-tracker.slotFree:
			case <-tracker.mutationDone:
			}
			continue
		}
		tracker.drainMutationDone()
		cmds, err := c.fetchCommands(ctx, concurrency, limit, inspectOnly)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if isUnauthorizedError(err) {
				reportFatal(err)
				return
			}
			log.Printf("agent command poll failed: %v; retrying in %s", err, backoff)
			if err := waitBackoff(ctx, backoff); err != nil {
				return
			}
			backoff = minDuration(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		for _, cmd := range cmds {
			prev, releaseWorker := c.reserveWorkerTurn(cmd.WorkerID)
			tracker.start(cmd.Type)
			wg.Add(1)
			go c.executeLeasedCommand(ctx, p, cmd, prev, releaseWorker, tracker, wg, reportFatal)
		}
		if concurrency && len(cmds) >= limit && limit > 0 {
			continue
		}
		timer := time.NewTimer(c.pollInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-tracker.mutationDone:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (c *Client) fetchCommands(ctx context.Context, concurrency bool, limit int, inspectOnly bool) ([]Command, error) {
	hostID, _ := c.credentials()
	path := "/api/v1/agent/commands?host_id=" + url.QueryEscape(hostID)
	if concurrency {
		path = fmt.Sprintf("%s&limit=%d", path, limit)
		if inspectOnly {
			path += "&inspect_only=1"
		}
	}
	var cmds []Command
	if err := c.doAuth(ctx, http.MethodGet, path, nil, &cmds); err != nil {
		return nil, err
	}
	return cmds, nil
}

func (c *Client) reserveWorkerTurn(workerID string) (<-chan struct{}, func()) {
	if workerID == "" {
		return nil, func() {}
	}
	c.workerMu.Lock()
	if c.workerTails == nil {
		c.workerTails = make(map[string]chan struct{})
	}
	prev := c.workerTails[workerID]
	next := make(chan struct{})
	c.workerTails[workerID] = next
	c.workerMu.Unlock()

	var once sync.Once
	return prev, func() {
		once.Do(func() {
			close(next)
			c.workerMu.Lock()
			if c.workerTails[workerID] == next {
				delete(c.workerTails, workerID)
			}
			c.workerMu.Unlock()
		})
	}
}

func (c *Client) executeLeasedCommand(
	ctx context.Context,
	p provider.Provider,
	cmd Command,
	prev <-chan struct{},
	releaseWorker func(),
	tracker *commandTracker,
	wg *sync.WaitGroup,
	reportFatal func(error),
) {
	defer wg.Done()
	defer tracker.finish(cmd.Type)
	defer releaseWorker()

	if prev != nil {
		select {
		case <-prev:
		case <-ctx.Done():
			c.handBackCommand(ctx, cmd)
			return
		}
	}
	err := c.runCommand(ctx, p, cmd, provider.Capabilities{})
	if err != nil && ctx.Err() != nil {
		c.handBackCommand(ctx, cmd)
		return
	}
	if err != nil {
		// A control plane that was rolled back answers 401 to the result of a
		// wake or sleep command, because it does not know the type. If the
		// credential really is revoked, the next heartbeat finds out.
		if isUnauthorizedError(err) && cmd.Type != CommandWakeHost && cmd.Type != CommandSleepHost {
			reportFatal(err)
			return
		}
		log.Printf("agent command %s (%s) failed: %v", cmd.ID, cmd.Type, err)
	}
}

func (c *Client) enroll(ctx context.Context, p provider.Provider) error {
	cap, err := c.capabilities(ctx, p)
	if err != nil {
		return err
	}
	c.mu.Lock()
	rejected := c.rejected
	c.mu.Unlock()
	var enrolled EnrollResponse
	if err := c.do(ctx, http.MethodPost, "/api/v1/agent/enroll", EnrollRequest{Name: c.cfg.Name, Provider: c.cfg.Provider, Capabilities: cap, AgentVersion: c.cfg.AgentVersion, PlacementDomainID: c.cfg.PlacementDomainID, StoredHostID: rejected.HostID, StoredToken: rejected.Token}, &enrolled, c.cfg.EnrollmentToken); err != nil {
		return err
	}
	if enrolled.HostID == "" || enrolled.AgentToken == "" {
		return errors.New("control plane returned incomplete agent credentials")
	}
	c.mu.Lock()
	c.hostID, c.token = enrolled.HostID, enrolled.AgentToken
	c.rejected = storedCredential{}
	c.lastResourceAuditAt = time.Time{}
	if c.cfg.PollInterval <= 0 && enrolled.PollIntervalSeconds > 0 {
		c.poll = time.Duration(enrolled.PollIntervalSeconds) * time.Second
	}
	err = c.saveCredentialLocked()
	c.mu.Unlock()
	if err != nil {
		return fmt.Errorf("persist enrolled agent credential: %w", err)
	}
	// Drop the bootstrap enrollment secret from client state and process
	// environment once the rotating per-host credential is persisted.
	c.cfg.EnrollmentToken = ""
	_ = os.Unsetenv("RUNNERHUB_ENROLLMENT_TOKEN")
	_ = os.Unsetenv("RUNNERHUB_ENROLLMENT_TOKEN_FILE")
	return nil
}

func (c *Client) sendHeartbeat(ctx context.Context, p provider.Provider) error {
	c.hbMu.Lock()
	defer c.hbMu.Unlock()

	c.persistPendingCredential()
	cap, err := c.capabilities(ctx, p)
	if err != nil {
		return err
	}
	c.mu.Lock()
	hostID := c.hostID
	acceptsFingerprints := c.acceptsMachineFingerprints
	acceptsAudit := c.acceptsResourceAudit
	acceptsHostCPU := c.acceptsHostCPU
	acceptsMirrorAudit := c.acceptsMirrorAudit
	acceptsClock := c.acceptsMachineClock
	lastAuditAt := c.lastResourceAuditAt
	c.mu.Unlock()

	heartbeat := Heartbeat{HostID: hostID, At: time.Now().UTC(), AgentVersion: c.cfg.AgentVersion, Capabilities: cap}
	if acceptsFingerprints {
		heartbeat.MachineFingerprints = c.cfg.MachineFingerprints
	}
	if acceptsClock && c.cfg.MachineClock != nil {
		heartbeat.MachineClock = c.cfg.MachineClock()
	}
	if acceptsAudit && cap.ResourceAudit != nil && cap.ResourceAudit.CollectedAt.After(lastAuditAt) {
		heartbeat.ResourceAudit = cap.ResourceAudit
		if !acceptsMirrorAudit && cap.ResourceAudit.RegistryMirror != nil {
			audit := *cap.ResourceAudit
			audit.RegistryMirror = nil
			heartbeat.ResourceAudit = &audit
		}
	}
	// A Proxmox agent schedules a remote node, so its local CPU is irrelevant.
	if cap.Provider != "proxmox" {
		if busy, ok := c.hostCPU.Sample(time.Now()); ok && acceptsHostCPU {
			heartbeat.HostCPUBusyPercent = &busy
		}
	}
	if err := c.doAuth(ctx, http.MethodPost, "/api/v1/agent/heartbeat", heartbeat, nil); err != nil {
		return err
	}
	if heartbeat.ResourceAudit != nil {
		c.mu.Lock()
		if c.acceptsResourceAudit && heartbeat.ResourceAudit.CollectedAt.After(c.lastResourceAuditAt) {
			c.lastResourceAuditAt = heartbeat.ResourceAudit.CollectedAt
		}
		c.mu.Unlock()
	}
	return nil
}

func (c *Client) executeHostDiagnostics(ctx context.Context, cmd Command, capabilities provider.Capabilities) CommandResult {
	hostID, _ := c.credentials()
	result := CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, At: time.Now().UTC()}
	if c.cfg.Provider != cmd.Provider || cmd.HostDiagnostics == nil || cmd.HostDiagnostics.HostID != hostID || capabilities.Provider != c.cfg.Provider {
		result.SafeError = "host diagnostics request does not match this enrolled provider"
		return result
	}
	result.OK = true
	result.HostDiagnostics = &HostDiagnosticsResult{
		HostID: hostID, ObservedAt: time.Now().UTC(), Capabilities: capabilities,
		Network: probeHostDiagnosticsNetwork(ctx),
	}
	return result
}

func probeHostDiagnosticsNetwork(ctx context.Context) []HostNetworkProbeResult {
	targets := []struct {
		name    string
		address string
	}{
		{name: "github-api", address: "api.github.com:443"},
		{name: "github-web", address: "github.com:443"},
		{name: "container-registry", address: "ghcr.io:443"},
	}
	results := make([]HostNetworkProbeResult, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(index int, target struct {
			name    string
			address string
		}) {
			defer wg.Done()
			started := time.Now()
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			conn, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", target.address)
			status := "unreachable"
			if err == nil {
				status = "reachable"
				_ = conn.Close()
			}
			results[index] = HostNetworkProbeResult{Target: target.name, Status: status, DurationMillis: time.Since(started).Milliseconds()}
		}(i, target)
	}
	wg.Wait()
	return results
}
func (c *Client) postResult(ctx context.Context, res CommandResult) error {
	delay := 250 * time.Millisecond
	var last error
	for attempt := 0; attempt < 5; attempt++ {
		if err := c.doAuth(ctx, http.MethodPost, "/api/v1/agent/results", res, nil); err == nil {
			return nil
		} else {
			last = err
			if isUnauthorizedError(err) {
				return err
			}
		}
		if err := waitBackoff(ctx, delay); err != nil {
			return err
		}
		delay = minDuration(delay*2, 4*time.Second)
	}
	return last
}
func (c *Client) execute(ctx context.Context, p provider.Provider, cmd Command) CommandResult {
	r := CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, At: time.Now().UTC()}
	switch cmd.Type {
	case CommandCreate:
		if cmd.Spec == nil {
			r.SafeError = "missing worker spec"
			return r
		}
		h, err := p.Create(ctx, *cmd.Spec)
		if err == nil || h.ProviderID != "" {
			r.Handle = &h
		}
		if err != nil {
			r.SafeError = safe(err)
			return r
		}
		r.OK = true
	case CommandInspect:
		if cmd.Handle == nil {
			r.SafeError = "missing worker handle"
			return r
		}
		s, err := p.Inspect(ctx, *cmd.Handle)
		if err != nil {
			r.SafeError = safe(err)
			return r
		}
		r.OK = true
		r.State = &s
		if s.State == core.WorkerFailed || s.State == core.WorkerCompleted {
			r.JobDiagnostics = c.collectJobDiagnostics(ctx, *cmd.Handle, &s)
		}
	case CommandStop:
		if cmd.Handle == nil {
			r.SafeError = "missing worker handle"
			return r
		}
		if err := p.Stop(ctx, *cmd.Handle); err != nil {
			r.SafeError = safe(err)
			return r
		}
		r.OK = true
	case CommandDelete:
		if cmd.Handle == nil {
			r.SafeError = "missing worker handle"
			return r
		}
		// GitHub can report a crashed job before the next inspection, and the
		// logs go away with the container.
		r.JobDiagnostics = c.collectJobDiagnostics(ctx, *cmd.Handle, nil)
		started := time.Now()
		err := p.Delete(ctx, *cmd.Handle)
		r.ProviderDeleteDurationNanos = time.Since(started).Nanoseconds()
		if err != nil {
			r.SafeError = safe(err)
			return r
		}
		r.OK = true
	case CommandUpdateAgent:
		// An update can overlap read-only inspects. If replacement
		// interrupts one, the controller can lease it again.
		hostID, _ := c.credentials()
		if c.cfg.Provider != "docker" || cmd.AgentUpdate == nil || cmd.AgentUpdate.HostID != hostID || cmd.AgentUpdate.OperationID == "" || cmd.AgentUpdate.OperationID != cmd.WorkerID {
			r.SafeError = "agent update command does not match enrolled Docker host and operation"
			return r
		}
		if c.cfg.Updater == nil {
			r.SafeError = "detached Docker updater unavailable on this host"
			return r
		}
		if err := c.cfg.Updater.Launch(ctx, *cmd.AgentUpdate); err != nil {
			r.SafeError = safe(err)
			return r
		}
		r.OK = true
	case CommandHostPortProbe:
		return c.executeHostPortProbe(ctx, cmd, r)
	case CommandWakeHost:
		return c.executeWakeHost(ctx, cmd, r)
	default:
		r.SafeError = UnsupportedCommandError
	}
	return r
}

func (c *Client) collectJobDiagnostics(ctx context.Context, handle provider.WorkerHandle, observed *provider.WorkerState) *core.JobDiagnostics {
	if c.cfg.JobDiagnostics == nil {
		return nil
	}
	c.mu.Lock()
	accepted := c.acceptsJobDiagnostics
	_, captured := c.capturedJobs[handle.ProviderID]
	c.mu.Unlock()
	if !accepted || captured {
		if observed == nil {
			c.cfg.JobDiagnostics.MarkJobDiagnosticsDelete(ctx, handle)
		}
		return nil
	}
	return c.cfg.JobDiagnostics.CollectJobDiagnostics(ctx, handle, observed)
}

// noteDeliveredJobDiagnostics runs after the control plane accepted a result.
// A capture without logs does not count, because a later one can replace it.
func (c *Client) noteDeliveredJobDiagnostics(cmd Command, result CommandResult) {
	if c.cfg.JobDiagnostics == nil || cmd.Handle == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case cmd.Type == CommandDelete && result.OK:
		delete(c.capturedJobs, cmd.Handle.ProviderID)
	case result.JobDiagnostics != nil && result.JobDiagnostics.Dropped == "":
		if c.capturedJobs == nil {
			c.capturedJobs = map[string]struct{}{}
		}
		c.capturedJobs[cmd.Handle.ProviderID] = struct{}{}
	}
}

// executeHostPortProbe is restricted to the enrolled Docker host and accepts
// only an explicit port, never a user-selected command or image.
func (c *Client) executeHostPortProbe(ctx context.Context, cmd Command, r CommandResult) CommandResult {
	hostID, _ := c.credentials()
	if c.cfg.Provider != "docker" || cmd.HostPortProbe == nil || cmd.HostPortProbe.HostID != hostID || cmd.HostPortProbe.Port < 1024 || cmd.HostPortProbe.Port > 65535 {
		r.SafeError = "host port probe command does not match this enrolled Docker host"
		return r
	}
	if c.cfg.HostPortProber == nil {
		r.SafeError = "host port probe is unavailable on this host"
		r.HostPortProbe = &HostPortProbeResult{Port: cmd.HostPortProbe.Port, Status: "unknown"}
		return r
	}
	probe, err := c.cfg.HostPortProber.ProbeHostPort(ctx, cmd.HostPortProbe.Port)
	if err != nil || probe.Port != cmd.HostPortProbe.Port || (probe.Status != "available" && probe.Status != "occupied") {
		r.SafeError = "host port could not be verified"
		r.HostPortProbe = &HostPortProbeResult{Port: cmd.HostPortProbe.Port, Status: "unknown"}
		return r
	}
	r.OK = true
	r.HostPortProbe = &probe
	return r
}

func (c *Client) doAuth(ctx context.Context, method, path string, body any, out any) error {
	_, token := c.credentials()
	for {
		err := c.do(ctx, method, path, body, out, token)
		if !isUnauthorizedError(err) {
			return err
		}
		// Heartbeats rotate the token, so a slow request can be overtaken, and
		// so can its retry. A 401 only counts against the newest token. That
		// ends the loop: a rejected credential gets no further rotation.
		_, latest := c.credentials()
		if latest == "" || latest == token {
			return err
		}
		token = latest
	}
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any, bearer string) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.ControlPlaneURL+path, rd)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if enroll, ok := body.(EnrollRequest); ok && enroll.StoredHostID != "" {
		req.Header.Set(StoredCredentialHeader, enroll.StoredHostID+":"+enroll.StoredToken)
	}
	if path == "/api/v1/agent/heartbeat" {
		if proof := c.rejoinProof(); proof != "" {
			req.Header.Set(RejoinProofHeader, proof)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if path == "/api/v1/agent/heartbeat" {
		// Older controllers reject unknown JSON fields. Wait for the controller
		// to advertise support, and stop sending the field after a rollback.
		c.mu.Lock()
		c.acceptsResourceAudit = resp.Header.Get(ResourceAuditHeader) == "1"
		c.acceptsMirrorAudit = resp.Header.Get(RegistryMirrorAuditHeader) == "1"
		c.acceptsMachineClock = resp.Header.Get(MachineClockHeader) == "1"
		c.acceptsHostCPU = resp.Header.Get(HostCPUHeader) == "1"
		c.acceptsJobDiagnostics = resp.Header.Get(JobDiagnosticsHeader) == "1"
		c.acceptsMachineFingerprints = resp.Header.Get(MachineFingerprintHeader) == "1"
		c.acceptsCommandConcurrency = resp.Header.Get(CommandConcurrencyHeader) == "1"
		if !c.acceptsResourceAudit {
			c.lastResourceAuditAt = time.Time{}
		}
		if resp.StatusCode < 300 {
			c.rejoinSettled = true
			if resp.Header.Get(RejoinProofHeader) == "1" {
				// Machine setup has spent its one-time token.
				c.cfg.EnrollmentToken = ""
			}
		}
		c.mu.Unlock()
		if c.cfg.EgressChecker != nil && resp.Header.Get(EgressCheckHeader) == "1" {
			c.cfg.EgressChecker.RequestEgressCheck()
		}
	}
	// The control plane authenticates before it rotates, so a token sent with a
	// 401 is not ours to adopt. Other failures can follow a real rotation.
	if refreshed := strings.TrimSpace(resp.Header.Get("X-RunnerHub-Agent-Token")); refreshed != "" && resp.StatusCode != http.StatusUnauthorized {
		c.mu.Lock()
		// Only adopt a refresh answering the current token: a late response
		// to a request made with a superseded token must not clobber a newer
		// credential. The server has already rotated, so never revert to the
		// previous token even when it cannot be persisted right now.
		if bearer != "" && bearer == c.token && refreshed != c.token {
			c.token = refreshed
			c.credentialUnsaved = true
			c.persistPendingCredentialLocked()
		}
		c.mu.Unlock()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("control plane returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// persistPendingCredential retries writing a rotated credential that could not
// be saved earlier. Failures are logged without the token and leave the
// in-memory credential in place.
func (c *Client) persistPendingCredential() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.persistPendingCredentialLocked()
}

// persistPendingCredentialLocked is persistPendingCredential for callers that
// already hold c.mu.
func (c *Client) persistPendingCredentialLocked() {
	if !c.credentialUnsaved || c.hostID == "" || c.token == "" {
		return
	}
	if err := c.saveCredentialLocked(); err != nil {
		log.Printf("agent could not persist refreshed credential (will retry; keeping new credential in memory): %v", err)
		return
	}
	c.credentialUnsaved = false
}
func (c *Client) saveCredential() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveCredentialLocked()
}
func (c *Client) saveCredentialLocked() error {
	if c.cfg.CredentialFile == "" {
		return nil
	}
	return writeCredential(c.cfg.CredentialFile, storedCredential{HostID: c.hostID, Token: c.token})
}
func loadCredential(path string) (storedCredential, error) {
	stat, err := os.Lstat(path)
	if err != nil {
		return storedCredential{}, err
	}
	if !stat.Mode().IsRegular() {
		return storedCredential{}, errors.New("agent credential file must be a regular file")
	}
	if runtime.GOOS != "windows" && stat.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0600); err != nil {
			return storedCredential{}, fmt.Errorf("tighten agent credential permissions: %w", err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return storedCredential{}, err
	}
	var c storedCredential
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if strings.TrimSpace(c.HostID) == "" || strings.TrimSpace(c.Token) == "" {
		return c, errors.New("stored agent credential is incomplete")
	}
	return c, nil
}
func writeCredential(path string, c storedCredential) error {
	if strings.TrimSpace(c.HostID) == "" || strings.TrimSpace(c.Token) == "" {
		return errors.New("agent credential is incomplete")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" && shouldTightenCredentialDir(dir) {
		if err := os.Chmod(dir, 0700); err != nil {
			return fmt.Errorf("tighten agent credential directory permissions: %w", err)
		}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".runnerhub-agent-credential-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func shouldTightenCredentialDir(dir string) bool {
	clean := filepath.Clean(dir)
	switch clean {
	case ".", "/", "/tmp", "/var", "/etc", "/home", filepath.Clean(os.TempDir()):
		return false
	default:
		return true
	}
}
func safe(err error) string {
	// The control plane shows viewers a fixed reason, and logs this text.
	s := publicerr.Redact(err.Error())
	if len(s) > 512 {
		s = s[:512]
	}
	return s
}
func waitBackoff(ctx context.Context, d time.Duration) error {
	maxJitter := maxDuration(d/4, time.Millisecond)
	jitter := time.Duration(0)
	if n, err := rand.Int(rand.Reader, big.NewInt(int64(maxJitter))); err == nil {
		jitter = time.Duration(n.Int64())
	}
	t := time.NewTimer(d + jitter)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
