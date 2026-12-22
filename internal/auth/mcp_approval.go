package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MCPWorkerApprovalHeader carries the short-lived, single-use approval token
	// required for paired MCP operator credentials to start a worker.
	// #nosec G101 -- HTTP header name, not a credential.
	MCPWorkerApprovalHeader = "X-RunnerHub-MCP-Approval"

	defaultWorkerApprovalTTL  = 2 * time.Minute
	maxPendingWorkerApprovals = 64
	// maxPendingWorkerApprovalsPerDevice keeps one paired device from filling
	// the shared store and blocking worker starts for every other device.
	maxPendingWorkerApprovalsPerDevice = 4
	maxWorkerApprovalFieldLen          = 256
)

var (
	// ErrWorkerApprovalDeviceLimit means the requesting device already has its
	// share of pending approvals.
	ErrWorkerApprovalDeviceLimit = errors.New("too many pending worker approvals for this device")
	// ErrWorkerApprovalLimit means the store as a whole is full.
	ErrWorkerApprovalLimit = errors.New("too many pending worker approvals")
)

// WorkerApproval tracks a single-use MCP worker-start approval bound to a
// paired device, pool, and canonical request payload.
type WorkerApproval struct {
	ID            string    `json:"id"`
	Code          string    `json:"code"`
	Device        string    `json:"device"`
	PoolID        string    `json:"pool_id"`
	Repository    string    `json:"repository,omitempty"`
	Workflow      string    `json:"workflow,omitempty"`
	Public        bool      `json:"public,omitempty"`
	RequestDigest string    `json:"request_digest"`
	Status        string    `json:"status"`
	Created       time.Time `json:"created"`
	Expires       time.Time `json:"expires_at"`

	// owner is the unique grant ID (mcpaccess RequestID) of the paired device
	// that requested the approval. Display names are not unique, so ownership,
	// dedup, per-requester limits and token consumption bind to this value.
	owner       string
	tokenDigest [32]byte
	token       string
}

// WorkerApprovalStore manages short-lived, single-use MCP worker-start approvals.
type WorkerApprovalStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	entries map[string]*WorkerApproval
}

// NewWorkerApprovalStore creates an in-memory store for MCP worker-start approvals.
func NewWorkerApprovalStore() *WorkerApprovalStore {
	return &WorkerApprovalStore{
		ttl:     defaultWorkerApprovalTTL,
		now:     time.Now,
		entries: make(map[string]*WorkerApproval),
	}
}

// WorkerStartRequestDigest returns a canonical SHA-256 hex digest binding an
// approval to the exact pool and worker-start request parameters.
func WorkerStartRequestDigest(poolID, repository, workflow string, public bool) string {
	payload, _ := json.Marshal(struct {
		PoolID     string `json:"pool_id"`
		Repository string `json:"repository"`
		Workflow   string `json:"workflow"`
		Public     bool   `json:"public"`
	}{
		PoolID:     strings.TrimSpace(poolID),
		Repository: strings.TrimSpace(repository),
		Workflow:   strings.TrimSpace(workflow),
		Public:     public,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (s *WorkerApprovalStore) purgeLocked(now time.Time) {
	for id, entry := range s.entries {
		if !now.Before(entry.Expires) || entry.Status == "consumed" || entry.Status == "denied" {
			delete(s.entries, id)
		}
	}
}

// ValidWorkerApprovalID reports whether id matches the base32 token format
// generated for worker-start approvals.
func ValidWorkerApprovalID(id string) bool {
	return len(id) >= 26 && len(id) <= 64 && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

// ValidateWorkerApprovalField validates a bounded, single-line metadata field
// for a worker-start approval request and returns the trimmed value.
func ValidateWorkerApprovalField(name, value string) (string, error) {
	if !utf8.ValidString(value) || hasControlChar(value) {
		return "", fmt.Errorf("%s contains invalid characters", name)
	}
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > maxWorkerApprovalFieldLen || len(value) > maxWorkerApprovalFieldLen {
		return "", fmt.Errorf("%s exceeds %d bytes", name, maxWorkerApprovalFieldLen)
	}
	return trimmed, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// validWorkerApprovalOwner reports whether id is usable as a grant identity.
func validWorkerApprovalOwner(id string) bool {
	return id != "" && strings.TrimSpace(id) == id && len(id) <= 128 && utf8.ValidString(id) && !hasControlChar(id)
}

// CanonicalWorkerStart validates and canonicalizes the pool and request
// fields of a worker start. Creation and consumption both use it so the bytes
// that are approved are the bytes that are used.
func CanonicalWorkerStart(poolID, repository, workflow string) (string, string, string, error) {
	var err error
	if poolID, err = ValidateWorkerApprovalField("pool_id", poolID); err != nil {
		return "", "", "", err
	}
	if repository, err = ValidateWorkerApprovalField("repository", repository); err != nil {
		return "", "", "", err
	}
	if workflow, err = ValidateWorkerApprovalField("workflow", workflow); err != nil {
		return "", "", "", err
	}
	if poolID == "" || strings.Contains(poolID, "/") {
		return "", "", "", errors.New("valid pool_id is required")
	}
	return poolID, repository, workflow, nil
}

// Request creates a pending worker-start approval owned by the paired grant
// ownerID. device is the display name only.
func (s *WorkerApprovalStore) Request(ownerID, device, poolID, repository, workflow string, public bool) (WorkerApproval, error) {
	if !validWorkerApprovalOwner(ownerID) {
		return WorkerApproval{}, errors.New("authenticated grant identity is required")
	}
	var err error
	if device, err = ValidateWorkerApprovalField("device", device); err != nil {
		return WorkerApproval{}, err
	}
	if device == "" {
		return WorkerApproval{}, errors.New("device and valid pool_id are required")
	}
	if poolID, repository, workflow, err = CanonicalWorkerStart(poolID, repository, workflow); err != nil {
		return WorkerApproval{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	digest := WorkerStartRequestDigest(poolID, repository, workflow, public)
	perDevice := 0
	for _, existing := range s.entries {
		if existing.owner != ownerID {
			continue
		}
		// A repeated identical request reuses the pending approval instead of
		// consuming another slot.
		if existing.Status == "pending" && existing.RequestDigest == digest {
			return *existing, nil
		}
		perDevice++
	}
	if perDevice >= maxPendingWorkerApprovalsPerDevice {
		return WorkerApproval{}, ErrWorkerApprovalDeviceLimit
	}
	if len(s.entries) >= maxPendingWorkerApprovals {
		return WorkerApproval{}, ErrWorkerApprovalLimit
	}
	id := rand.Text()
	code := id
	if len(code) > 6 {
		code = code[:6]
	}
	entry := &WorkerApproval{
		ID:            id,
		Code:          code,
		Device:        device,
		owner:         ownerID,
		PoolID:        poolID,
		Repository:    repository,
		Workflow:      workflow,
		Public:        public,
		RequestDigest: digest,
		Status:        "pending",
		Created:       now,
		Expires:       now.Add(s.ttl),
	}
	s.entries[id] = entry
	return *entry, nil
}

// GetForOwner returns a non-expired approval owned by the grant ownerID, along
// with the approval token if approved.
func (s *WorkerApprovalStore) GetForOwner(id, ownerID string) (WorkerApproval, string, bool) {
	if !validWorkerApprovalOwner(ownerID) {
		return WorkerApproval{}, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	entry, ok := s.entries[id]
	if !ok || entry.owner != ownerID || !now.Before(entry.Expires) {
		return WorkerApproval{}, "", false
	}
	return *entry, entry.token, true
}

// GetPending returns one non-expired approval that still awaits a decision.
func (s *WorkerApprovalStore) GetPending(id string) (WorkerApproval, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	entry, ok := s.entries[id]
	if !ok || entry.Status != "pending" || !now.Before(entry.Expires) {
		return WorkerApproval{}, false
	}
	return *entry, true
}

// ListPending returns all non-expired pending approvals, oldest first.
func (s *WorkerApprovalStore) ListPending() []WorkerApproval {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	out := make([]WorkerApproval, 0, len(s.entries))
	for _, entry := range s.entries {
		if entry.Status == "pending" {
			out = append(out, *entry)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Decide approves or denies a pending worker-start approval.
func (s *WorkerApprovalStore) Decide(id, action string) (WorkerApproval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	entry, ok := s.entries[id]
	if !ok || entry.Status != "pending" || !now.Before(entry.Expires) {
		return WorkerApproval{}, errors.New("unknown or expired worker approval")
	}
	switch action {
	case "approve":
		token := rand.Text()
		entry.token = token
		entry.tokenDigest = sha256.Sum256([]byte(token))
		entry.Status = "approved"
		entry.Expires = now.Add(s.ttl)
	case "deny":
		entry.Status = "denied"
		delete(s.entries, id)
	default:
		return WorkerApproval{}, errors.New("action must be approve or deny")
	}
	return *entry, nil
}

// IssueApproved creates and immediately approves a single-use approval token.
func (s *WorkerApprovalStore) IssueApproved(ownerID, device, poolID, repository, workflow string, public bool) (string, error) {
	app, err := s.Request(ownerID, device, poolID, repository, workflow, public)
	if err != nil {
		return "", err
	}
	decided, err := s.Decide(app.ID, "approve")
	if err != nil {
		return "", err
	}
	return decided.token, nil
}

// Consume validates and atomically consumes an approval token bound to the
// grant ownerID, poolID, and requestDigest.
func (s *WorkerApprovalStore) Consume(token, ownerID, poolID, requestDigest string) bool {
	if token == "" || !validWorkerApprovalOwner(ownerID) || poolID == "" || requestDigest == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	s.purgeLocked(now)
	for id, entry := range s.entries {
		if entry.Status != "approved" || !now.Before(entry.Expires) {
			continue
		}
		if subtle.ConstantTimeCompare(sum[:], entry.tokenDigest[:]) == 1 {
			if entry.owner != ownerID || entry.PoolID != poolID || entry.RequestDigest != requestDigest {
				return false
			}
			entry.Status = "consumed"
			entry.token = ""
			delete(s.entries, id)
			return true
		}
	}
	return false
}
