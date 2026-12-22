package pidfile

import (
	"errors"
	"testing"
	"time"
)

func TestStableCommandWaitsForEnvLauncher(t *testing.T) {
	names := []string{"env", "env", "bash"}
	calls, sleeps := 0, 0
	got, err := stableCommand(func() (string, error) {
		n := names[calls]
		calls++
		return n, nil
	}, func(time.Duration) { sleeps++ })
	if err != nil || got != "bash" || sleeps != 2 {
		t.Fatalf("got %q, %v after %d sleeps", got, err, sleeps)
	}
}

func TestStableCommandBoundsRetriesAndPropagatesErrors(t *testing.T) {
	calls := 0
	got, err := stableCommand(func() (string, error) { calls++; return "env", nil }, func(time.Duration) {})
	if err != nil || got != "env" || calls != 20 {
		t.Fatalf("got %q, %v after %d reads", got, err, calls)
	}
	want := errors.New("boom")
	if _, err := stableCommand(func() (string, error) { return "env", want }, func(time.Duration) {}); !errors.Is(err, want) {
		t.Fatalf("error not propagated: %v", err)
	}
}
