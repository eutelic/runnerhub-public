package pidfile

import (
	"errors"
	"os"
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

func TestAwaitIdentityOutlastsASlowExec(t *testing.T) {
	calls := 0
	got, err := awaitIdentity(func() (identity, error) {
		if calls++; calls < 4 {
			return identity{}, errIdentityUnavailable
		}
		return identity{PID: 7}, nil
	}, time.Minute)
	if err != nil || got.PID != 7 || calls != 4 {
		t.Fatalf("got %+v, %v after %d snapshots", got, err, calls)
	}
}

func TestAwaitIdentityIsBoundedAndPropagatesErrors(t *testing.T) {
	calls := 0
	unavailable := func() (identity, error) { calls++; return identity{}, errIdentityUnavailable }
	if _, err := awaitIdentity(unavailable, 0); !errors.Is(err, errIdentityUnavailable) || calls != 1 {
		t.Fatalf("got %v after %d snapshots", err, calls)
	}
	if _, err := awaitIdentity(func() (identity, error) { return identity{}, os.ErrProcessDone }, time.Minute); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("an exited child was not reported: %v", err)
	}
}
