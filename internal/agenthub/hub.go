package agenthub

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ResultHandler func(context.Context, string, agent.CommandResult) error
type enrollmentGrant struct {
	Name        string
	Tags        map[string]string
	EnrolledBy  string
	ExpiresAt   time.Time
	attemptDone <-chan struct{}
	bootstrap   *BootstrapEnrollment
}
type Hub struct {
	store            store.Store
	enrollSecret     []byte
	agentSecret      []byte
	aead             cipher.AEAD
	mu               sync.Mutex
	caps             map[string]agent.HostView
	enrollmentGrants map[string]enrollmentGrant
	onResult         ResultHandler
	now              func() time.Time
	lease            time.Duration
}

func New(st store.Store, enrollmentSecret, agentSecret string) (*Hub, error) {
	if st == nil {
		return nil, errors.New("store required")
	}
	if len(enrollmentSecret) < 16 || len(agentSecret) < 32 {
		return nil, errors.New("enrollment secret must be >=16 chars and agent secret >=32 chars")
	}
	key := sha256.Sum256([]byte("runnerhub/durable-command/v1\x00" + agentSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Hub{store: st, enrollSecret: []byte(enrollmentSecret), agentSecret: []byte(agentSecret), aead: aead, caps: map[string]agent.HostView{}, enrollmentGrants: map[string]enrollmentGrant{}, now: time.Now, lease: time.Minute}, nil
}
func (h *Hub) SetResultHandler(fn ResultHandler) { h.onResult = fn }

// IssueEnrollmentToken binds a single use to the lifetime of this bootstrap.
func (h *Hub) IssueEnrollmentToken(ctx context.Context, name string, tags map[string]string, ttl time.Duration) (string, error) {
	return h.issueEnrollmentToken(ctx, name, tags, "", ttl, nil)
}

// BootstrapEnrollment belongs to one SSH grant, even if other agents use
// the same host name. Closing done publishes the result to both the normal
// waiter and the failure path.
type BootstrapEnrollment struct {
	done   chan struct{}
	host   core.Host
	revoke func()
}

// Poll reports only the host persisted by this grant.
func (b *BootstrapEnrollment) Poll() (core.Host, bool, error) {
	select {
	case <-b.done:
		if b.host.ID == "" {
			return core.Host{}, false, errors.New("bootstrap grant retired without enrollment")
		}
		return b.host, true, nil
	default:
		return core.Host{}, false, nil
	}
}

// Finish retires an unused grant or waits for its in-flight, bounded host
// write. No hub lock is held while waiting for the store.
func (b *BootstrapEnrollment) Finish() core.Host {
	b.revoke()
	<-b.done
	return b.host
}

// IssueBootstrapToken issues a grant for one SSH enrollment started by
// enrolledBy, which is recorded on the host.
func (h *Hub) IssueBootstrapToken(ctx context.Context, name string, tags map[string]string, enrolledBy string, ttl time.Duration) (string, *BootstrapEnrollment, error) {
	b := &BootstrapEnrollment{done: make(chan struct{})}
	token, err := h.issueEnrollmentToken(ctx, name, tags, enrolledBy, ttl, b)
	if err != nil {
		return "", nil, err
	}
	b.revoke = func() { h.RevokeEnrollmentToken(token) }
	return token, b, nil
}

func (h *Hub) issueEnrollmentToken(ctx context.Context, name string, tags map[string]string, enrolledBy string, ttl time.Duration, bootstrap *BootstrapEnrollment) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("host name required")
	}
	if ttl <= 0 || ttl > 15*time.Minute {
		ttl = 5 * time.Minute
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for k, g := range h.enrollmentGrants {
		if !g.ExpiresAt.After(now) {
			h.retireGrant(k)
		}
	}
	h.enrollmentGrants[token] = enrollmentGrant{Name: name, Tags: cloneLabels(tags), EnrolledBy: enrolledBy, ExpiresAt: now.Add(ttl), attemptDone: ctx.Done(), bootstrap: bootstrap}
	return token, nil
}

// RevokeEnrollmentToken is idempotent and serialized with consumption. It
// affects only an outstanding grant, never an already-issued host credential.
func (h *Hub) RevokeEnrollmentToken(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.retireGrant(token)
}

// Called under h.mu. Once consumed, only Enroll can finish the grant.
func (h *Hub) retireGrant(token string) {
	if b := h.enrollmentGrants[token].bootstrap; b != nil {
		close(b.done)
	}
	delete(h.enrollmentGrants, token)
}

func (h *Hub) consumeEnrollmentGrant(token string) (enrollmentGrant, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g, ok := h.enrollmentGrants[token]
	if !ok {
		return enrollmentGrant{}, false
	}
	if !g.ExpiresAt.After(h.now()) {
		h.retireGrant(token)
		return enrollmentGrant{}, false
	}
	// Check cancellation synchronously. The SSH worker can still be blocked
	// in remote setup or rollback, before it gets a chance to revoke.
	select {
	case <-g.attemptDone:
		h.retireGrant(token)
		return enrollmentGrant{}, false
	default:
		delete(h.enrollmentGrants, token)
		return g, true
	}
}
func agentLabels(labels map[string]string) map[string]string {
	tags := cloneLabels(labels)
	// Agent-reported labels are untrusted input. The untrusted-dedication flag
	// is control-plane state and must never come from the host itself.
	for k := range tags {
		if core.ReservedControlPlaneTag(k) {
			delete(tags, k)
		}
	}
	return tags
}

func filteredCapabilities(c provider.Capabilities) provider.Capabilities {
	c.Labels = agentLabels(c.Labels)
	return c
}

func capabilityTags(c provider.Capabilities) map[string]string {
	tags := agentLabels(c.Labels)
	for _, m := range c.IsolationModes {
		if tags == nil {
			tags = map[string]string{}
		}
		tags["isolation."+string(m)] = "true"
	}
	for name, enabled := range c.Features {
		if !enabled {
			continue
		}
		if tags == nil {
			tags = map[string]string{}
		}
		tags["feature."+name] = "true"
	}
	return tags
}

// Enrollment outcomes for a token that was accepted but whose host could not
// be stored. Callers must not answer as if the token were invalid.
// ErrEnrollmentUnavailable is retryable: the global token still works.
// ErrEnrollmentGrantSpent is not: a one-time grant is consumed before the
// write, so the operator has to start a new bootstrap.
var (
	ErrEnrollmentUnavailable = errors.New("enrollment temporarily unavailable")
	ErrEnrollmentGrantSpent  = errors.New("enrollment could not be stored and the one-time token is spent")
)

func (h *Hub) Enroll(ctx context.Context, presented string, r agent.EnrollRequest) (agent.EnrollResponse, error) {
	grant := enrollmentGrant{}
	global := hmac.Equal([]byte(presented), h.enrollSecret)
	if !global {
		var ok bool
		grant, ok = h.consumeEnrollmentGrant(presented)
		if !ok {
			return agent.EnrollResponse{}, errors.New("invalid enrollment token")
		}
	}
	if grant.bootstrap != nil {
		defer close(grant.bootstrap.done)
		// Rollback waits for a consumed grant to finish its single host write.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return agent.EnrollResponse{}, errors.New("host name required")
	}
	r.PlacementDomainID = strings.TrimSpace(r.PlacementDomainID)
	if len(r.PlacementDomainID) > 128 {
		return agent.EnrollResponse{}, errors.New("placement domain ID must be 128 characters or fewer")
	}
	if !global && grant.Name != "" && grant.Name != r.Name {
		return agent.EnrollResponse{}, errors.New("enrollment token is bound to a different host name")
	}
	id := "host-" + randomID()
	systemTags := capabilityTags(r.Capabilities)
	userTags := cloneLabels(grant.Tags)
	now := h.now().UTC()
	host := core.Host{ID: id, Name: r.Name, Provider: r.Provider, PlacementDomainID: r.PlacementDomainID, State: core.HostOnline, OS: r.Capabilities.OS, Architecture: r.Capabilities.Architecture, SystemTags: systemTags, UserTags: userTags, Tags: core.MergeHostTags(systemTags, userTags), Capacity: r.Capabilities.Capacity, AgentVersion: r.AgentVersion, EnrolledBy: grant.EnrolledBy, LastSeenAt: now, TokenGeneration: 1, TokenExpiresAt: now.Add(tokenTTL).Truncate(time.Second)}
	// Never expose an SSH enrollment to scheduling before finalization.
	host.SchedulingDisabled = grant.bootstrap != nil
	if err := h.store.UpsertHost(ctx, host); err != nil {
		if !global {
			return agent.EnrollResponse{}, fmt.Errorf("%w: %w", ErrEnrollmentGrantSpent, err)
		}
		return agent.EnrollResponse{}, fmt.Errorf("%w: %w", ErrEnrollmentUnavailable, err)
	}
	if grant.bootstrap != nil {
		grant.bootstrap.host = host
	}
	h.mu.Lock()
	h.caps[id] = agent.HostView{Host: host, Capabilities: filteredCapabilities(r.Capabilities)}
	h.mu.Unlock()
	return agent.EnrollResponse{HostID: id, AgentToken: h.token(id, host.TokenGeneration, host.TokenExpiresAt), PollIntervalSeconds: 2}, nil
}

const (
	tokenTTL           = 24 * time.Hour
	tokenOverlapWindow = 5 * time.Minute
)

var errSupersededToken = errors.New("agent token has already been rotated")

// legacyTokenGeneration stands for tokens issued before credentials carried a
// generation ("exp.sig"). Hosts enrolled by those releases have no stored
// generation, so the ordinary generation checks apply unchanged: the token is
// current until the host's first rotation, valid for one overlap window after
// it, and dead once the host rotates again or its credentials are revoked.
const legacyTokenGeneration int64 = 0

func (h *Hub) parseToken(hostID, token string) (int64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) == 2 {
		return legacyTokenGeneration, h.validLegacyToken(hostID, parts[0], parts[1])
	}
	if len(parts) != 3 {
		return 0, false
	}
	gen, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || gen <= 0 {
		return 0, false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || h.now().Unix() > exp {
		return 0, false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(h.tokenSignature(hostID, gen, exp))) {
		return 0, false
	}
	return gen, true
}

func (h *Hub) validLegacyToken(hostID, expires, signature string) bool {
	exp, err := strconv.ParseInt(expires, 10, 64)
	if err != nil || h.now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(signature), []byte(h.legacyTokenSignature(hostID, exp)))
}

// Authentication outcomes. ErrAgentAuthUnavailable means the credential could
// not be judged because storage failed; callers must answer with a retryable
// status so the agent keeps its credential instead of treating it as invalid.
var (
	ErrAgentUnauthorized    = errors.New("unauthorized agent")
	ErrAgentAuthUnavailable = errors.New("agent authentication temporarily unavailable")
	errAuthNoWrite          = errors.New("authentication needs no write")
)

type credentialClass int

const (
	credentialInvalid credentialClass = iota
	credentialCurrent
	credentialPrevious
)

// classifyCredential decides which generation of a host's credentials a token
// generation is. It is pure so it can run inside a store transaction.
func (h *Hub) classifyCredential(host core.Host, gen int64) credentialClass {
	if host.State == core.HostArchived {
		return credentialInvalid
	}
	if gen == legacyTokenGeneration && !host.CredentialsRevokedAt.IsZero() {
		return credentialInvalid
	}
	if gen == host.TokenGeneration {
		return credentialCurrent
	}
	// Enrollment and revocation leave PreviousTokenExpiresAt zero, so a host
	// that never held a legacy token cannot match generation 0 here.
	if gen == host.PreviousTokenGeneration &&
		!host.PreviousTokenExpiresAt.IsZero() &&
		!h.now().After(host.PreviousTokenExpiresAt) {
		return credentialPrevious
	}
	return credentialInvalid
}

// Authenticate reports whether the token is currently valid. Storage failures
// count as not authenticated; HTTP handlers use AuthenticateAgent so they can
// tell an invalid credential from a transient storage failure.
func (h *Hub) Authenticate(hostID, token string) bool {
	return h.AuthenticateAgent(context.Background(), hostID, token) == nil
}

// AuthenticateAgent returns nil when the token is valid, ErrAgentUnauthorized
// when it is not, and an error wrapping ErrAgentAuthUnavailable when storage
// failed.
//
// The first presentation of a credential generation is recorded durably
// (TokenUsedAt) in the same store transaction that re-checks the token's
// generation, and is accepted only if that write succeeded. Recovery of a lost
// rotation response (RotateToken) checks TokenUsedAt in the same kind of
// transaction, so no sequence of crashes, retries or concurrent control-plane
// instances can let the current credential be used and then also re-delivered
// to a previous-generation holder.
func (h *Hub) AuthenticateAgent(ctx context.Context, hostID, token string) error {
	gen, ok := h.parseToken(hostID, token)
	if !ok {
		return ErrAgentUnauthorized
	}
	host, err := h.store.GetHost(ctx, hostID)
	if err != nil {
		return authStorageError(err)
	}
	switch h.classifyCredential(host, gen) {
	case credentialPrevious:
		return nil
	case credentialCurrent:
		if !host.TokenUsedAt.IsZero() {
			return nil
		}
		return h.recordFirstUse(ctx, hostID, gen)
	default:
		return ErrAgentUnauthorized
	}
}

func authStorageError(err error) error {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrHostArchived) {
		return ErrAgentUnauthorized
	}
	return fmt.Errorf("%w: %v", ErrAgentAuthUnavailable, err)
}

// recordFirstUse atomically re-checks that gen is still the host's current
// generation and stamps TokenUsedAt. It succeeds only when the stamp (or an
// earlier one) is durable.
func (h *Hub) recordFirstUse(ctx context.Context, hostID string, gen int64) error {
	class := credentialInvalid
	mutate := func(current *core.Host) error {
		class = h.classifyCredential(*current, gen)
		if class != credentialCurrent || !current.TokenUsedAt.IsZero() {
			return errAuthNoWrite
		}
		current.TokenUsedAt = h.now().UTC()
		return nil
	}
	var err error
	if updater, ok := h.store.(store.HostUpdater); ok {
		_, err = updater.UpdateHost(ctx, hostID, mutate)
	} else {
		var current core.Host
		if current, err = h.store.GetHost(ctx, hostID); err == nil {
			if err = mutate(&current); err == nil {
				err = h.store.UpsertHost(ctx, current)
			}
		}
	}
	if err != nil && !errors.Is(err, errAuthNoWrite) {
		return authStorageError(err)
	}
	// errAuthNoWrite: nothing to persist; the transaction saw either an already
	// durable first use, a previous-generation token, or an invalid one.
	if class == credentialInvalid {
		return ErrAgentUnauthorized
	}
	return nil
}

// RotateToken advances the host's credential generation when presented with its
// current token, keeping the previous generation valid for a short overlap
// window. A superseded token in its overlap window is not allowed to mint a
// new generation.
//
// Recovery: if the rotation response was lost, the agent still holds the
// previous generation. While that generation is within its overlap window and
// nobody has yet durably recorded a use of the current generation, the current
// token is re-delivered unchanged (same generation, same expiry, no new overlap window)
// instead of rotating again. Once the current generation has authenticated, or
// the overlap has expired, a previous-generation token gets nothing.
func (h *Hub) RotateToken(ctx context.Context, hostID, presentedToken string) (string, error) {
	gen, ok := h.parseToken(hostID, presentedToken)
	if !ok {
		return "", errors.New("invalid agent token")
	}
	var nextGen int64
	var nextExpires time.Time
	mutate := func(current *core.Host) error {
		if current.State == core.HostArchived {
			return errArchivedHeartbeat
		}
		if h.classifyCredential(*current, gen) == credentialInvalid {
			return errSupersededToken
		}
		now := h.now().UTC()
		if gen != current.TokenGeneration {
			if !h.canRedeliverCurrent(gen, current, now) {
				return errSupersededToken
			}
			nextGen, nextExpires = current.TokenGeneration, current.TokenExpiresAt
			return nil
		}
		current.PreviousTokenGeneration = current.TokenGeneration
		current.PreviousTokenExpiresAt = now.Add(tokenOverlapWindow)
		current.TokenGeneration++
		current.TokenExpiresAt = now.Add(tokenTTL).Truncate(time.Second)
		current.TokenUsedAt = time.Time{}
		nextGen, nextExpires = current.TokenGeneration, current.TokenExpiresAt
		return nil
	}
	var err error
	if updater, ok := h.store.(store.HostUpdater); ok {
		_, err = updater.UpdateHost(ctx, hostID, mutate)
	} else {
		var current core.Host
		current, err = h.store.GetHost(ctx, hostID)
		if err == nil {
			if err = mutate(&current); err == nil {
				err = h.store.UpsertHost(ctx, current)
			}
		}
	}
	if errors.Is(err, errSupersededToken) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return h.token(hostID, nextGen, nextExpires), nil
}

// canRedeliverCurrent reports whether a presented previous-generation token may
// be answered with the unchanged current-generation token. Every condition
// must hold; anything missing (legacy rows without a recorded expiry, an
// expired overlap, a used or possibly used current generation) fails closed.
func (h *Hub) canRedeliverCurrent(presented int64, host *core.Host, now time.Time) bool {
	return presented == host.PreviousTokenGeneration &&
		presented == host.TokenGeneration-1 &&
		!host.PreviousTokenExpiresAt.IsZero() &&
		!now.After(host.PreviousTokenExpiresAt) &&
		!host.TokenExpiresAt.IsZero() &&
		now.Before(host.TokenExpiresAt) &&
		host.TokenUsedAt.IsZero()
}

// RevokeHostCredentials immediately invalidates all issued agent tokens for
// hostID, including any in-flight overlap token.
func (h *Hub) RevokeHostCredentials(ctx context.Context, hostID string) (core.Host, error) {
	mutate := func(current *core.Host) error {
		if current.State == core.HostArchived {
			return store.ErrHostArchived
		}
		if current.TokenGeneration <= 0 {
			current.TokenGeneration = 1
		} else {
			current.TokenGeneration++
		}
		current.PreviousTokenGeneration = 0
		current.PreviousTokenExpiresAt = time.Time{}
		current.TokenExpiresAt = time.Time{}
		current.TokenUsedAt = time.Time{}
		current.CredentialsRevokedAt = h.now().UTC()
		return nil
	}
	if updater, ok := h.store.(store.HostUpdater); ok {
		return updater.UpdateHost(ctx, hostID, mutate)
	}
	current, err := h.store.GetHost(ctx, hostID)
	if err != nil {
		return core.Host{}, err
	}
	if err := mutate(&current); err != nil {
		return core.Host{}, err
	}
	if err := h.store.UpsertHost(ctx, current); err != nil {
		return core.Host{}, err
	}
	return current, nil
}

var errArchivedHeartbeat = errors.New("archived host cannot heartbeat")

// applyHeartbeat updates only heartbeat-owned host fields. Operator-managed
// fields (drain state, user tags, priority, placement domain, scheduling
// switch, CPU overcommit) are left as they are in the row being updated.
func (h *Hub) applyHeartbeat(host *core.Host, b agent.Heartbeat) error {
	if host.State == core.HostArchived {
		return errArchivedHeartbeat
	}
	host.LastSeenAt = h.now().UTC()
	if host.Provider == "docker" && b.ResourceAudit.Valid(host.LastSeenAt) &&
		(host.ResourceAudit == nil || b.ResourceAudit.CollectedAt.After(host.ResourceAudit.CollectedAt)) {
		host.ResourceAudit = b.ResourceAudit
	}
	// A heartbeat only brings a host back online. Operator states (draining,
	// error) are left alone so a heartbeat cannot undo them.
	switch host.State {
	case core.HostOffline, core.HostEnrolling:
		host.State = core.HostOnline
	}
	host.EndWakeAttempt()
	host.OS = b.Capabilities.OS
	host.Architecture = b.Capabilities.Architecture
	host.Capacity = b.Capabilities.Capacity
	host.ObserveCPUBusy(b.HostCPUBusyPercent)
	if strings.TrimSpace(b.AgentVersion) != "" {
		host.AgentVersion = b.AgentVersion
	}
	host.SystemTags = capabilityTags(b.Capabilities)
	host.Tags = core.MergeHostTags(host.SystemTags, host.UserTags)
	host.MachineFingerprints = core.SanitizeMachineFingerprints(b.MachineFingerprints)
	return nil
}

func (h *Hub) Heartbeat(ctx context.Context, b agent.Heartbeat) error {
	var host core.Host
	var woken *core.WakeAttempt
	if updater, ok := h.store.(store.HostUpdater); ok {
		updated, err := updater.UpdateHost(ctx, b.HostID, func(current *core.Host) error {
			woken = current.WakeAttempt
			return h.applyHeartbeat(current, b)
		})
		if errors.Is(err, store.ErrHostArchived) {
			return errArchivedHeartbeat
		}
		if err != nil {
			return err
		}
		host = updated
	} else {
		current, err := h.store.GetHost(ctx, b.HostID)
		if err != nil {
			return err
		}
		if err := h.applyHeartbeat(&current, b); err != nil {
			return err
		}
		if err := h.store.UpsertHost(ctx, current); err != nil {
			return err
		}
		host = current
	}
	if woken != nil {
		// Withdraw the wake command if no agent has answered it yet.
		_ = h.store.AckCommand(ctx, woken.CommandID, h.now().UTC())
	}
	h.mu.Lock()
	h.caps[b.HostID] = agent.HostView{Host: host, Capabilities: filteredCapabilities(b.Capabilities)}
	h.mu.Unlock()
	return nil
}
func (h *Hub) Enqueue(hostID string, c agent.Command) error {
	sealed, err := h.prepareCommand(c)
	if err != nil {
		return err
	}
	return h.store.EnqueueCommand(context.Background(), hostID, sealed)
}

// EnqueueReport reports whether the store inserted a new command.
func (h *Hub) EnqueueReport(hostID string, c agent.Command) (bool, error) {
	sealed, err := h.prepareCommand(c)
	if err != nil {
		return false, err
	}
	return h.store.EnqueueCommandReport(context.Background(), hostID, sealed)
}

func (h *Hub) EnqueueWorkerCreate(ctx context.Context, worker core.Worker, spec provider.WorkerSpec) error {
	sealed, err := h.prepareCommand(agent.Command{Type: agent.CommandCreate, WorkerID: worker.ID, Provider: worker.ProviderID, Spec: &spec})
	if err != nil {
		return err
	}
	return h.store.CreateWorkerWithCommand(ctx, worker, sealed)
}

func (h *Hub) prepareCommand(c agent.Command) (agent.Command, error) {
	if c.ID == "" {
		c.ID = randomID()
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = h.now().UTC()
	}
	return h.sealCommand(c)
}

// wakeCommandTTL keeps an agent that was away from waking a host long after
// someone asked for it.
const wakeCommandTTL = 2 * time.Minute

// PollOptions controls how many commands a poll leases and whether non-inspect
// commands are deferred while a mutation is already running on the agent.
type PollOptions struct {
	Limit               int
	InspectOnly         bool
	ReserveMutationSlot bool
}

// NextContext leases up to one pending command for hostID and returns any store
// error instead of masking it as an empty queue.
func (h *Hub) NextContext(ctx context.Context, hostID string) ([]agent.Command, error) {
	return h.NextWithOptionsContext(ctx, hostID, PollOptions{Limit: 1})
}

// NextWithOptions is NextWithOptionsContext for callers without a request
// context; store errors are logged and reported as an empty queue.
func (h *Hub) NextWithOptions(hostID string, opts PollOptions) []agent.Command {
	cmds, err := h.NextWithOptionsContext(context.Background(), hostID, opts)
	if err != nil {
		log.Printf("agenthub: lease commands for host %s: %v", hostID, err)
		return nil
	}
	return cmds
}

// NextWithOptionsContext leases pending commands for hostID according to opts
// and returns any store error instead of masking it as an empty queue.
func (h *Hub) NextWithOptionsContext(ctx context.Context, hostID string, opts PollOptions) ([]agent.Command, error) {
	if opts.Limit <= 0 {
		opts.Limit = 1
	}
	if opts.Limit > 100 {
		opts.Limit = 100
	}
	now := h.now().UTC()
	var leased []agent.Command
	var err error
	if filtered, ok := h.store.(store.FilteredCommandLeaser); ok {
		leased, err = filtered.LeaseCommandsFiltered(ctx, hostID, now, now.Add(h.lease), store.CommandLeaseFilter{
			Limit:               opts.Limit,
			InspectOnly:         opts.InspectOnly,
			MaxMutations:        1,
			ReserveMutationSlot: opts.ReserveMutationSlot,
		})
	} else if !opts.InspectOnly && (!opts.ReserveMutationSlot || opts.Limit > 1) {
		leased, err = h.store.LeaseCommands(ctx, hostID, now, now.Add(h.lease), 1)
	}
	if err != nil {
		return nil, err
	}
	out := make([]agent.Command, 0, len(leased))
	for _, c := range leased {
		if c.Type == agent.CommandWakeHost && now.Sub(c.CreatedAt) > wakeCommandTTL {
			reason := "the sending agent collected the wake command too late"
			if c.LeaseAttempt > 1 {
				reason = "the sending agent collected the wake command but did not confirm sending the packet"
			}
			if h.onResult != nil {
				_ = h.onResult(ctx, hostID, agent.CommandResult{CommandID: c.ID, WorkerID: c.WorkerID, SafeError: reason, At: now})
			}
			_ = h.store.AckCommand(ctx, c.ID, now)
			continue
		}
		opened, err := h.openCommand(c)
		if err == nil {
			out = append(out, opened)
			continue
		}
		safe := "durable command payload could not be decrypted"
		if h.onResult != nil {
			_ = h.onResult(ctx, hostID, agent.CommandResult{CommandID: c.ID, WorkerID: c.WorkerID, OK: false, SafeError: safe, At: now})
		}
		_ = h.store.AppendAudit(ctx, core.AuditEvent{Actor: "agenthub", Action: "decrypt_command", ResourceType: "worker", ResourceID: c.WorkerID, Result: "error", SafeDetail: safe, CreatedAt: now})
		_ = h.store.AckCommand(ctx, c.ID, now)
	}
	return out, nil
}

func (h *Hub) Next(hostID string) []agent.Command {
	cmds, err := h.NextContext(context.Background(), hostID)
	if err != nil {
		log.Printf("agenthub: lease commands for host %s: %v", hostID, err)
		return nil
	}
	return cmds
}
func (h *Hub) ExpireUndeliveredCreates(ctx context.Context, now time.Time) error {
	return h.store.ExpireUndeliveredCreates(ctx, now)
}

func (h *Hub) RenewCommandLease(ctx context.Context, hostID, commandID string, attempt int) (bool, error) {
	now := h.now().UTC()
	return h.store.RenewCommandLease(ctx, hostID, commandID, attempt, now, now.Add(h.lease))
}

func (h *Hub) HandleResult(ctx context.Context, hostID string, r agent.CommandResult) error {
	if strings.TrimSpace(r.CommandID) == "" {
		return errors.New("command id required")
	}
	rec, err := h.store.GetCommand(ctx, r.CommandID)
	if err != nil {
		return err
	}
	if rec.HostID != hostID || rec.Command.WorkerID != r.WorkerID {
		return errors.New("command result identity mismatch")
	}
	cleanFailure := rec.Command.Type == agent.CommandCreate && !r.OK && r.Handle == nil
	if !rec.AckedAt.IsZero() {
		if rec.Expired && cleanFailure {
			return h.store.ReleaseFailedCreate(ctx, hostID, r.WorkerID, r.CommandID, h.now().UTC())
		}
		// A late handle may need cleanup unless quarantine has taken over.
		if rec.Command.Type == agent.CommandCreate && r.Handle != nil && strings.TrimSpace(r.Handle.ProviderID) != "" && rec.Expired && h.onResult != nil {
			return h.onResult(ctx, hostID, r)
		}
		return nil
	}
	if !r.OK && r.Handle != nil && rec.Command.Type != agent.CommandCreate {
		return errors.New("cleanup handle requires a create command")
	}
	if h.onResult != nil {
		if err := h.onResult(ctx, hostID, r); err != nil {
			return err
		}
	}
	now := h.now().UTC()
	if err := h.store.AckCommand(ctx, r.CommandID, now); err != nil {
		return err
	}
	// Expiry may have won the race between GetCommand and AckCommand.
	if cleanFailure {
		return h.store.ReleaseFailedCreate(ctx, hostID, r.WorkerID, r.CommandID, now)
	}
	return nil
}

var errHostNotStale = errors.New("host is not stale")

func hostStale(host core.Host, now time.Time, maxAge time.Duration) bool {
	switch host.State {
	case core.HostDraining, core.HostError, core.HostArchived, core.HostOffline:
		return false
	}
	return host.LastSeenAt.IsZero() || now.Sub(host.LastSeenAt) > maxAge
}

// MarkStale marks hosts offline when their last heartbeat is older than
// maxAge. Archived, draining, errored and already-offline hosts are skipped, and one
// host's failure never stops the others from being evaluated. When the store
// supports atomic host updates, staleness is re-checked against the current
// row and only State is changed, so a heartbeat or drain that lands
// concurrently is never overwritten.
func (h *Hub) MarkStale(ctx context.Context, maxAge time.Duration) error {
	hosts, err := h.store.ListHosts(ctx)
	if err != nil {
		return err
	}
	now := h.now()
	updater, atomic := h.store.(store.HostUpdater)
	var errs []error
	for _, host := range hosts {
		if !hostStale(host, now, maxAge) {
			continue
		}
		if atomic {
			_, err = updater.UpdateHost(ctx, host.ID, func(current *core.Host) error {
				if !hostStale(*current, now, maxAge) {
					return errHostNotStale
				}
				current.State = core.HostOffline
				return nil
			})
		} else {
			host.State = core.HostOffline
			err = h.store.UpsertHost(ctx, host)
		}
		if err == nil || errors.Is(err, errHostNotStale) || errors.Is(err, store.ErrHostArchived) || errors.Is(err, store.ErrNotFound) {
			continue
		}
		errs = append(errs, fmt.Errorf("mark host %s offline: %w", host.ID, err))
	}
	return errors.Join(errs...)
}
func (h *Hub) sealCommand(c agent.Command) (agent.Command, error) {
	if c.Spec == nil || c.Spec.JITConfig == "" {
		return c, nil
	}
	spec := *c.Spec
	plaintext := []byte(spec.JITConfig)
	nonce := make([]byte, h.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return agent.Command{}, err
	}
	sealed := h.aead.Seal(nil, nonce, plaintext, []byte(c.ID))
	payload := append(nonce, sealed...)
	spec.JITConfig = "enc:v1:" + base64.RawURLEncoding.EncodeToString(payload)
	c.Spec = &spec
	return c, nil
}
func (h *Hub) openCommand(c agent.Command) (agent.Command, error) {
	if c.Spec == nil || !strings.HasPrefix(c.Spec.JITConfig, "enc:v1:") {
		return c, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(c.Spec.JITConfig, "enc:v1:"))
	if err != nil {
		return agent.Command{}, errors.New("decode encrypted command")
	}
	n := h.aead.NonceSize()
	if len(raw) <= n {
		return agent.Command{}, errors.New("encrypted command is truncated")
	}
	plain, err := h.aead.Open(nil, raw[:n], raw[n:], []byte(c.ID))
	if err != nil {
		return agent.Command{}, errors.New("decrypt command")
	}
	spec := *c.Spec
	spec.JITConfig = string(plain)
	c.Spec = &spec
	return c, nil
}
func (h *Hub) token(id string, gen int64, expires time.Time) string {
	exp := expires.Unix()
	return strconv.FormatInt(gen, 10) + "." + strconv.FormatInt(exp, 10) + "." + h.tokenSignature(id, gen, exp)
}
func (h *Hub) tokenSignature(id string, gen, exp int64) string {
	m := hmac.New(sha256.New, h.agentSecret)
	_, _ = m.Write([]byte(id + "." + strconv.FormatInt(gen, 10) + "." + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// legacyTokenSignature only verifies tokens from older releases. Nothing
// issues them any more.
func (h *Hub) legacyTokenSignature(id string, exp int64) string {
	m := hmac.New(sha256.New, h.agentSecret)
	_, _ = m.Write([]byte(id + "." + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}
func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
func cloneLabels(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
