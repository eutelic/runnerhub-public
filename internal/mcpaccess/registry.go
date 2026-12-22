// Package mcpaccess manages administrator-approved, scoped MCP connections.
// Client secrets never persist on the server: only their SHA-256 digests do.
package mcpaccess

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	pendingTTL = 10 * time.Minute
	maxPending = 40
	maxActive  = 100

	attemptWindow = 5 * time.Minute
	// perSourceAttempts bounds one client source; globalAttempts bounds all
	// sources together so unauthenticated traffic cannot churn the disk or the
	// pending queue without limit. Rejected requests never spend either budget,
	// so one noisy source cannot consume the global budget beyond its own
	// perSourceAttempts share.
	perSourceAttempts = 8
	globalAttempts    = 64
	maxAttemptSources = 256
)

var (
	// ErrRateLimited means the source or the registry as a whole is over its
	// pairing request budget. Callers should retry later.
	ErrRateLimited = errors.New("too many connection requests")
	// ErrCapacity means the pending or active device table is full.
	ErrCapacity = errors.New("MCP connection limit reached")
)

type Entry struct {
	Name      string    `json:"name"`
	Scope     string    `json:"scope"`
	RequestID string    `json:"request_id"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires,omitempty"`
	Approved  bool      `json:"approved"`
}

func (e Entry) Code() string {
	if len(e.RequestID) < 6 {
		return e.RequestID
	}
	return e.RequestID[:6]
}

type persisted struct {
	Version int              `json:"version"`
	Entries map[string]Entry `json:"entries"`
}
type Registry struct {
	mu       sync.Mutex
	path     string
	entries  map[string]Entry
	attempts map[string][]time.Time
	// global holds the timestamps of every accepted request in the window.
	global []time.Time
	now    func() time.Time
}

func New(path string) (*Registry, error) {
	r := &Registry{path: path, entries: make(map[string]Entry), attempts: make(map[string][]time.Time), now: time.Now}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	var snapshot persisted
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("invalid MCP grants: %w", err)
	}
	if snapshot.Version != 1 || snapshot.Entries == nil {
		return nil, errors.New("unsupported MCP grants format")
	}
	seen := make(map[string]struct{}, len(snapshot.Entries))
	for _, e := range snapshot.Entries {
		if !ValidRequestID(e.RequestID) {
			return nil, errors.New("invalid MCP grants: malformed request id")
		}
		if _, dup := seen[e.RequestID]; dup {
			return nil, errors.New("invalid MCP grants: duplicate request id")
		}
		seen[e.RequestID] = struct{}{}
	}
	r.entries = snapshot.Entries
	return r, nil
}

// ValidRequestID reports whether id has exactly the format Request generates:
// 24 random bytes in canonical unpadded base64url (32 characters).
func ValidRequestID(id string) bool {
	if len(id) != 32 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(id)
	return err == nil && len(raw) == 24 && base64.RawURLEncoding.EncodeToString(raw) == id
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func validToken(token string) bool {
	if len(token) < 40 || len(token) > 128 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil
}

func (r *Registry) lookupLocked(token string) (Entry, bool) {
	if !validToken(token) {
		return Entry{}, false
	}
	e, ok := r.entries[tokenDigest(token)]
	if !ok || (!e.Approved && !e.Expires.After(r.now())) {
		return Entry{}, false
	}
	return e, true
}

// Status never reveals another client's name, key, or grant.
func (r *Registry) Status(token string) string {
	status, _ := r.Pairing(token)
	return status
}

// Pairing returns only the request associated with the presented secret.
func (r *Registry) Pairing(token string) (string, Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.lookupLocked(token)
	if !ok {
		return "unregistered", Entry{}
	}
	if e.Approved {
		return "approved", e
	}
	return "pending", e
}

// Lookup validates the grant on each API call so revocation is immediate.
func (r *Registry) Lookup(token string) (name, scope string, ok bool) {
	_, name, scope, ok = r.LookupGrant(token)
	return name, scope, ok
}

// LookupGrant is Lookup plus the grant's unique request ID. Display names are
// not unique; security decisions must bind to the ID.
func (r *Registry) LookupGrant(token string) (id, name, scope string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.lookupLocked(token)
	if !ok || !e.Approved || !ValidRequestID(e.RequestID) || (e.Scope != "viewer" && e.Scope != "operator") {
		return "", "", "", false
	}
	return e.RequestID, e.Name, e.Scope, true
}

func (r *Registry) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(r.path), ".mcp-grants-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if err := json.NewEncoder(f).Encode(persisted{Version: 1, Entries: r.entries}); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), r.path)
}

func (r *Registry) purgeLocked(now time.Time) {
	for key, e := range r.entries {
		if !e.Approved && !e.Expires.After(now) {
			delete(r.entries, key)
		}
	}
}

func (r *Registry) Request(token, name, source string) (string, error) {
	if !validToken(token) || len(name) == 0 || len(name) > 80 || strings.TrimSpace(name) == "" {
		return "", errors.New("invalid MCP client token or name")
	}
	name = strings.TrimSpace(name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.lookupLocked(token); ok {
		if e.Approved {
			return "approved", nil
		}
		return "pending", nil
	}
	now := r.now()
	r.purgeLocked(now)
	if err := r.checkAttemptLocked(source, now); err != nil {
		return "", err
	}
	pending, active := 0, 0
	for _, e := range r.entries {
		if e.Approved {
			active++
		} else {
			pending++
		}
	}
	if pending >= maxPending || active >= maxActive {
		return "", ErrCapacity
	}
	requestIDBytes := make([]byte, 24)
	if _, err := rand.Read(requestIDBytes); err != nil {
		return "", err
	}
	digest := tokenDigest(token)
	r.entries[digest] = Entry{
		Name: name, RequestID: base64.RawURLEncoding.EncodeToString(requestIDBytes),
		Created: now, Expires: now.Add(pendingTTL),
	}
	if err := r.saveLocked(); err != nil {
		delete(r.entries, digest)
		return "", err
	}
	r.recordAttemptLocked(source, now)
	return "pending", nil
}

// checkAttemptLocked enforces the per-source, shared, and source-table limits
// without recording an attempt yet so capacity or persistence failures never
// spend rate-limit budget.
func (r *Registry) checkAttemptLocked(source string, now time.Time) error {
	r.pruneAttemptsLocked(now)
	if len(r.attempts[source]) >= perSourceAttempts || len(r.global) >= globalAttempts {
		return ErrRateLimited
	}
	if _, known := r.attempts[source]; !known && len(r.attempts) >= maxAttemptSources {
		return ErrRateLimited
	}
	return nil
}

func (r *Registry) recordAttemptLocked(source string, now time.Time) {
	r.attempts[source] = append(r.attempts[source], now)
	r.global = append(r.global, now)
}

// pruneAttemptsLocked drops expired timestamps and sources with no remaining
// activity, so the attempt table cannot grow without bound.
func (r *Registry) pruneAttemptsLocked(now time.Time) {
	cutoff := now.Add(-attemptWindow)
	for source, times := range r.attempts {
		kept := times[:0]
		for _, t := range times {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(r.attempts, source)
			continue
		}
		r.attempts[source] = kept
	}
	kept := r.global[:0]
	for _, t := range r.global {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	r.global = kept
}

func (r *Registry) List() []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.purgeLocked(r.now())
	out := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	// Small bounded collection; deterministic newest-first dashboard.
	sortEntries(out)
	return out
}

func (r *Registry) Decide(id, action string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.purgeLocked(r.now())
	for digest, e := range r.entries {
		if e.RequestID != id || id == "" {
			continue
		}
		old := e
		switch action {
		case "approve-viewer", "approve-operator":
			if e.Approved {
				return errors.New("already approved")
			}
			e.Approved = true
			e.Scope = strings.TrimPrefix(action, "approve-")
			e.Expires = time.Time{}
			r.entries[digest] = e
		case "deny":
			if e.Approved {
				return errors.New("cannot deny an approved connection")
			}
			delete(r.entries, digest)
		case "revoke":
			if !e.Approved {
				return errors.New("connection is not approved")
			}
			delete(r.entries, digest)
		default:
			return errors.New("invalid action")
		}
		if err := r.saveLocked(); err != nil {
			r.entries[digest] = old
			return err
		}
		return nil
	}
	return errors.New("unknown or expired request")
}

func sortEntries(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Created.After(entries[j].Created) })
}
