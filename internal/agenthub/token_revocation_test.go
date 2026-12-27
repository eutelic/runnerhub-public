package agenthub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestTokenGenerationOverlapAndImmediateRevocation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hub, err := New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	hub.now = func() time.Time { return now }

	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute-1", Provider: "docker",
		Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t1 := enrolled.AgentToken
	if !hub.Authenticate(enrolled.HostID, t1) {
		t.Fatal("initial enrolled token should authenticate")
	}

	// Legacy 2-part tokens without generation must be rejected.
	exp := now.Add(time.Hour).Unix()
	m := hmac.New(sha256.New, hub.agentSecret)
	_, _ = m.Write([]byte(enrolled.HostID + "." + strconv.FormatInt(exp, 10)))
	legacy := strconv.FormatInt(exp, 10) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if hub.Authenticate(enrolled.HostID, legacy) {
		t.Fatal("legacy 2-part token without generation must be rejected")
	}

	// Rotate t1 -> t2. Both t2 and t1 (within overlap window) are valid.
	t2, err := hub.RotateToken(ctx, enrolled.HostID, t1)
	if err != nil || t2 == "" || t2 == t1 {
		t.Fatalf("rotate t1: token=%q err=%v", t2, err)
	}
	if !hub.Authenticate(enrolled.HostID, t2) {
		t.Fatal("rotated token t2 should authenticate")
	}
	if !hub.Authenticate(enrolled.HostID, t1) {
		t.Fatal("superseded token t1 should remain valid within overlap window")
	}

	// Superseded token t1 cannot mint another token during overlap window.
	if minted, err := hub.RotateToken(ctx, enrolled.HostID, t1); err != nil || minted != "" {
		t.Fatalf("superseded token t1 must not mint a new token, got %q err=%v", minted, err)
	}

	// Advance past the overlap window: t1 must now be rejected, t2 remains valid.
	now = now.Add(tokenOverlapWindow + time.Second)
	if hub.Authenticate(enrolled.HostID, t1) {
		t.Fatal("superseded token t1 must be rejected after overlap window")
	}
	if !hub.Authenticate(enrolled.HostID, t2) {
		t.Fatal("current token t2 should still authenticate")
	}

	// Rotate t2 -> t3, then immediately revoke host credentials.
	t3, err := hub.RotateToken(ctx, enrolled.HostID, t2)
	if err != nil || t3 == "" {
		t.Fatalf("rotate t2: token=%q err=%v", t3, err)
	}
	if !hub.Authenticate(enrolled.HostID, t2) || !hub.Authenticate(enrolled.HostID, t3) {
		t.Fatal("both t2 (in overlap) and t3 should authenticate before revocation")
	}
	if _, err := hub.RevokeHostCredentials(ctx, enrolled.HostID); err != nil {
		t.Fatalf("revoke credentials: %v", err)
	}
	if hub.Authenticate(enrolled.HostID, t3) {
		t.Fatal("current token t3 must be rejected immediately after revocation")
	}
	if hub.Authenticate(enrolled.HostID, t2) {
		t.Fatal("overlap token t2 must be rejected immediately after revocation")
	}
}

// A restored backup can be one rotation behind its agent. Revoking then reaches
// the generation of the agent's credential, which must not make it valid.
func TestRevocationAfterRestoreRefusesTheNewerCredential(t *testing.T) {
	ctx := t.Context()
	h, st := newTestHub(t)
	defer st.Close()
	token, err := h.IssueEnrollmentToken(ctx, "compute", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := h.Enroll(ctx, token, agent.EnrollRequest{Name: "compute", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	backup, err := st.GetHost(ctx, enrolled.HostID)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := h.RotateToken(ctx, enrolled.HostID, enrolled.AgentToken)
	if err != nil || newer == "" {
		t.Fatalf("rotate: %q %v", newer, err)
	}
	if err := st.UpsertHost(ctx, backup); err != nil {
		t.Fatal(err)
	}
	revoked, err := h.RevokeHostCredentials(ctx, enrolled.HostID)
	if err != nil {
		t.Fatal(err)
	}
	gen, expires, ok := h.verifyToken(enrolled.HostID, newer)
	if !ok || gen != revoked.TokenGeneration {
		t.Fatalf("the test needs a credential of the new generation: %d, host has %d", gen, revoked.TokenGeneration)
	}
	if h.Authenticate(enrolled.HostID, newer) || h.canRenew(revoked, gen, expires) {
		t.Fatal("a revoked credential works again")
	}
}
