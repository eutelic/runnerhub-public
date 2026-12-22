package mcpaccess

import (
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func rateToken(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%032d", n)))
}

func newRateRegistry(t *testing.T) (*Registry, *time.Time) {
	t.Helper()
	r, err := New(filepath.Join(t.TempDir(), "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	r.now = func() time.Time { return clock }
	return r, &clock
}

func TestPerSourceLimitDoesNotBlockOtherSources(t *testing.T) {
	r, _ := newRateRegistry(t)
	for i := 0; i < perSourceAttempts; i++ {
		if _, err := r.Request(rateToken(i), "noisy", "198.51.100.1"); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if _, err := r.Request(rateToken(100), "noisy", "198.51.100.1"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("noisy source not limited: %v", err)
	}
	if _, err := r.Request(rateToken(101), "legit", "203.0.113.7"); err != nil {
		t.Fatalf("one source locked out a different source: %v", err)
	}
	// Re-polling an existing pending token never spends budget.
	if _, err := r.Request(rateToken(0), "noisy", "198.51.100.1"); err != nil {
		t.Fatalf("existing request was rate limited: %v", err)
	}
}

func TestGlobalBudgetIsBoundedAndRefills(t *testing.T) {
	r, clock := newRateRegistry(t)
	var limited error
	for i := 0; i < globalAttempts+10 && limited == nil; i++ {
		// Distinct sources, each well under the per-source limit.
		_, err := r.Request(rateToken(i), "n", fmt.Sprintf("192.0.2.%d", i%maxAttemptSources))
		if errors.Is(err, ErrCapacity) {
			// Pending cap is a different limit; clear it to test the budget.
			r.entries = map[string]Entry{}
			continue
		}
		limited = err
	}
	if !errors.Is(limited, ErrRateLimited) {
		t.Fatalf("global budget never applied: %v", limited)
	}
	if len(r.global) > globalAttempts {
		t.Fatalf("global budget grew past its bound: %d", len(r.global))
	}
	*clock = clock.Add(attemptWindow + time.Second)
	if _, err := r.Request(rateToken(5000), "later", "203.0.113.9"); err != nil {
		t.Fatalf("budget did not refill: %v", err)
	}
}

func TestAttemptTablePrunedAndBounded(t *testing.T) {
	r, clock := newRateRegistry(t)
	for i := 0; i < 5; i++ {
		if _, err := r.Request(rateToken(i), "n", fmt.Sprintf("192.0.2.%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.attempts) != 5 {
		t.Fatalf("attempts = %d", len(r.attempts))
	}
	*clock = clock.Add(attemptWindow + time.Second)
	if _, err := r.Request(rateToken(99), "n", "198.51.100.200"); err != nil {
		t.Fatal(err)
	}
	if len(r.attempts) != 1 || len(r.global) != 1 {
		t.Fatalf("stale sources were not pruned: attempts=%d global=%d", len(r.attempts), len(r.global))
	}
	// Even with a hostile number of sources the table stays bounded.
	for i := 0; i < maxAttemptSources*4; i++ {
		r.entries = map[string]Entry{}
		r.global = nil
		_, _ = r.Request(rateToken(10000+i), "n", fmt.Sprintf("10.%d.%d.1", i/250, i%250))
	}
	if len(r.attempts) > maxAttemptSources {
		t.Fatalf("attempt table unbounded: %d", len(r.attempts))
	}
}

func TestCapacityRejectionDoesNotSpendRateBudget(t *testing.T) {
	r, _ := newRateRegistry(t)
	for i := 0; i < maxPending; i++ {
		if _, err := r.Request(rateToken(i), "fill", fmt.Sprintf("198.51.100.%d", i)); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	for i := 0; i < perSourceAttempts+4; i++ {
		if _, err := r.Request(rateToken(1000+i), "blocked", "203.0.113.50"); !errors.Is(err, ErrCapacity) {
			t.Fatalf("attempt %d: got %v want ErrCapacity", i, err)
		}
	}
	if len(r.attempts["203.0.113.50"]) != 0 {
		t.Fatalf("ErrCapacity spent per-source budget: %d", len(r.attempts["203.0.113.50"]))
	}
	if len(r.global) != maxPending {
		t.Fatalf("ErrCapacity spent global budget: got %d want %d", len(r.global), maxPending)
	}
	r.entries = map[string]Entry{}
	for i := 0; i < perSourceAttempts; i++ {
		if _, err := r.Request(rateToken(2000+i), "after-clear", "203.0.113.50"); err != nil {
			t.Fatalf("after capacity cleared attempt %d: %v", i, err)
		}
	}
}

func TestRegistryUsesInjectedClockConsistently(t *testing.T) {
	r, clock := newRateRegistry(t)
	tok := rateToken(42)
	if _, err := r.Request(tok, "clock-test", "198.51.100.1"); err != nil {
		t.Fatal(err)
	}
	list := r.List()
	if len(list) != 1 {
		t.Fatalf("List before expiry = %d", len(list))
	}
	id := list[0].RequestID
	*clock = clock.Add(pendingTTL + time.Second)
	if status := r.Status(tok); status != "unregistered" {
		t.Fatalf("Status after injected expiry = %q, want unregistered", status)
	}
	if got := r.List(); len(got) != 0 {
		t.Fatalf("List after injected expiry = %d, want 0", len(got))
	}
	if err := r.Decide(id, "approve-viewer"); err == nil {
		t.Fatal("Decide succeeded after injected expiry")
	}
}
