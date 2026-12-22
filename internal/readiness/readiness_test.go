package readiness

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func ok(context.Context) error { return nil }

func get(c *Checker) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec
}

func TestStartupGraceThenLoopProgressAndStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(ok)
		beat := c.Loop("reconciler", 5*time.Minute)
		if got := c.Check(t.Context()); got != Starting {
			t.Fatalf("before first progress: %s", got)
		}
		time.Sleep(startupGrace + time.Second)
		if got := c.Check(t.Context()); got != Unready {
			t.Fatalf("loop that never ran after grace: %s", got)
		}
		beat()
		if got := c.Check(t.Context()); got != Ready {
			t.Fatalf("after progress: %s", got)
		}
		time.Sleep(5 * time.Minute)
		if got := c.Check(t.Context()); got != Ready {
			t.Fatalf("at the stall limit: %s", got)
		}
		time.Sleep(time.Second)
		if got := c.Check(t.Context()); got != Unready {
			t.Fatalf("stalled loop: %s", got)
		}
		beat()
		if got := c.Check(t.Context()); got != Ready {
			t.Fatalf("recovered loop: %s", got)
		}
	})
}

func TestBrokenDatabaseIsUnreadyEvenDuringStartupAndDoesNotLeakDetails(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	c := New(func(context.Context) error { return errors.New("open /data/secret-host/runnerhub.db: disk I/O error") })
	c.Loop("reconciler", time.Minute)
	rec := get(c)
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"status":"unready"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	get(c)
	if got := strings.Count(logs.String(), "disk I/O error"); got != 1 {
		t.Fatalf("the reason must be logged once per change, got %d:\n%s", got, logs.String())
	}
}

func TestProbesAreCachedAndShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probes atomic.Int32
		c := New(func(context.Context) error {
			probes.Add(1)
			time.Sleep(time.Second)
			return nil
		})
		burst := func() {
			var wg sync.WaitGroup
			for range 50 {
				wg.Go(func() {
					if rec := get(c); rec.Code != http.StatusOK {
						t.Errorf("status %d", rec.Code)
					}
				})
			}
			wg.Wait()
		}
		burst()
		burst()
		if n := probes.Load(); n != 1 {
			t.Fatalf("100 requests ran %d probes, want 1", n)
		}
		time.Sleep(probeEvery)
		burst()
		if n := probes.Load(); n != 2 {
			t.Fatalf("probes after expiry = %d, want 2", n)
		}
	})
}

// A probe blocked in the kernel ignores its context. It must not hold callers
// past the timeout or pile up behind repeated requests.
func TestStuckProbeTimesOutWithoutPilingUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probes atomic.Int32
		release := make(chan struct{})
		c := New(func(context.Context) error {
			probes.Add(1)
			<-release
			return nil
		})
		begin := time.Now()
		if got := c.Check(t.Context()); got != Unready || time.Since(begin) != probeTimeout {
			t.Fatalf("status %s after %s", got, time.Since(begin))
		}
		time.Sleep(time.Hour)
		begin = time.Now()
		if got := c.Check(t.Context()); got != Unready || time.Since(begin) != 0 {
			t.Fatalf("second check: status %s after %s", got, time.Since(begin))
		}
		if probes.Load() != 1 {
			t.Fatalf("probes piled up: %d", probes.Load())
		}
		close(release)
		synctest.Wait()
		if got := c.Check(t.Context()); got != Ready {
			t.Fatalf("after recovery: %s", got)
		}
	})
}

func TestDisconnectedCallerIsNotReportedAsDatabaseFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(func(context.Context) error { time.Sleep(time.Second); return nil })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.Check(ctx)
		if c.reported != "" {
			t.Fatalf("logged a canceled request as %q", c.reported)
		}
		if got := c.Check(t.Context()); got != Ready {
			t.Fatalf("next caller: %s", got)
		}
	})
}
