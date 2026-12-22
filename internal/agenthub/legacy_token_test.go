package agenthub

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// newLegacyEnv models a host enrolled by a release that issued "exp.sig"
// tokens and stored no credential generation.
func newLegacyEnv(t *testing.T) (*recoveryEnv, string) {
	t.Helper()
	e := newRecoveryEnv(t)
	e.updateHost(func(h *core.Host) { h.TokenGeneration, h.TokenExpiresAt = 0, time.Time{} })
	return e, e.legacyToken(e.host, e.now.Add(24*time.Hour))
}

func (e *recoveryEnv) legacyToken(host string, expires time.Time) string {
	return strconv.FormatInt(expires.Unix(), 10) + "." + e.hub.legacyTokenSignature(host, expires.Unix())
}

func (e *recoveryEnv) updateHost(change func(*core.Host)) {
	e.t.Helper()
	if _, err := e.db.UpdateHost(context.Background(), e.host, func(h *core.Host) error { change(h); return nil }); err != nil {
		e.t.Fatal(err)
	}
}

// The signature format is a wire contract with released agents; pin it.
func TestLegacyTokenMatchesReleasedFormat(t *testing.T) {
	e := newRecoveryEnv(t)
	const want = "1797898792.yEfuFndnw78Hi2lpxDf8WqymTDNC5heOp6lc0ip8WSQ"
	if got := e.legacyToken("host-legacy", time.Unix(1797898792, 0)); got != want {
		t.Fatalf("legacy token = %q, want %q", got, want)
	}
}

func TestLegacyTokenMigratesToGenerations(t *testing.T) {
	e, legacy := newLegacyEnv(t)
	other := e.legacyToken(e.host, e.now.Add(23*time.Hour))
	if !e.hub.Authenticate(e.host, legacy) {
		t.Fatal("agent from an older release was rejected")
	}
	t1 := e.rotate(legacy)
	if strings.Count(t1, ".") != 2 {
		t.Fatalf("rotation returned %q, want a generation token", t1)
	}
	// The response was lost: the agent keeps using the old token.
	e.now = e.now.Add(time.Minute)
	if !e.hub.Authenticate(e.host, legacy) || e.rotate(legacy) != t1 {
		t.Fatal("lost migration response was not recovered")
	}
	if !e.hub.Authenticate(e.host, t1) {
		t.Fatal("migrated token rejected")
	}
	if got := e.rotate(legacy); got != "" {
		t.Fatalf("legacy token obtained a used credential: %q", got)
	}
	e.now = e.now.Add(tokenOverlapWindow)
	for _, old := range []string{legacy, other} {
		if e.hub.Authenticate(e.host, old) || e.rotate(old) != "" {
			t.Fatal("legacy token outlived the overlap window")
		}
	}
	if !e.hub.Authenticate(e.host, e.rotate(t1)) {
		t.Fatal("rotation stopped working after migration")
	}
}

func TestLegacyTokenDiesOnSecondRotation(t *testing.T) {
	e, legacy := newLegacyEnv(t)
	t1 := e.rotate(legacy)
	e.rotate(t1)
	if e.hub.Authenticate(e.host, legacy) {
		t.Fatal("legacy token survived two rotations")
	}
}

func TestLegacyTokenRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*recoveryEnv, string) string
	}{
		{"expired", func(e *recoveryEnv, token string) string { e.now = e.now.Add(25 * time.Hour); return token }},
		{"another host", func(e *recoveryEnv, _ string) string { return e.legacyToken("host-other", e.now.Add(time.Hour)) }},
		{"tampered expiry", func(e *recoveryEnv, token string) string { return "9" + token }},
		{"generation signature", func(e *recoveryEnv, _ string) string {
			return strings.TrimPrefix(e.hub.token(e.host, 1, e.now.Add(time.Hour)), "1.")
		}},
		{"generation zero in current format", func(e *recoveryEnv, _ string) string { return e.hub.token(e.host, 0, e.now.Add(time.Hour)) }},
		{"host enrolled with generations", func(e *recoveryEnv, token string) string {
			e.updateHost(func(h *core.Host) { h.TokenGeneration = 1 })
			return token
		}},
		{"revoked", func(e *recoveryEnv, token string) string {
			if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
				e.t.Fatal(err)
			}
			return token
		}},
		{"revoked during overlap", func(e *recoveryEnv, token string) string {
			e.rotate(token)
			if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
				e.t.Fatal(err)
			}
			return token
		}},
		{"archived", func(e *recoveryEnv, token string) string {
			e.updateHost(func(h *core.Host) { h.State = core.HostArchived })
			return token
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, legacy := newLegacyEnv(t)
			token := tc.setup(e, legacy)
			if e.hub.Authenticate(e.host, token) {
				t.Fatal("token was accepted")
			}
			if got, _ := e.hub.RotateToken(context.Background(), e.host, token); got != "" {
				t.Fatalf("token was exchanged for %q", got)
			}
		})
	}
}
