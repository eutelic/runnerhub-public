// Package readiness decides whether the control plane can do its job: its
// database is readable and writable, and its essential loops keep moving.
//
// It is separate from liveness (/healthz) on purpose. Container health checks
// restart on failure, and restarting cannot repair a database, so only
// redeploys and monitoring should act on readiness.
package readiness

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Status is the only detail returned to unauthenticated callers.
type Status string

const (
	Ready Status = "ready"
	// Starting means a loop has not finished its first step yet and is still
	// within the startup grace.
	Starting Status = "starting"
	Unready  Status = "unready"
)

const (
	startupGrace = 2 * time.Minute
	// probeEvery bounds database probes no matter how often callers ask.
	probeEvery   = 10 * time.Second
	probeTimeout = 3 * time.Second
)

var errProbeTimeout = errors.New("database probe timed out")

type loop struct {
	name   string
	maxAge time.Duration
	last   atomic.Pointer[time.Time]
}

type probeFlight struct {
	started time.Time
	done    chan struct{}
}

// Checker evaluates readiness. Register loops before serving requests.
type Checker struct {
	probe   func(context.Context) error
	now     func() time.Time
	timeout time.Duration
	started time.Time
	loops   []*loop

	mu       sync.Mutex
	flight   *probeFlight
	probedAt time.Time
	probeErr error
	reported string
}

// New returns a checker that uses probe to verify the database.
func New(probe func(context.Context) error) *Checker {
	return &Checker{probe: probe, now: time.Now, timeout: probeTimeout, started: time.Now()}
}

// Loop registers an essential background loop and returns the function it must
// call as it progresses. Set maxAge above the longest single step the loop can
// legitimately take, including a slow or unreachable GitHub.
func (c *Checker) Loop(name string, maxAge time.Duration) func() {
	l := &loop{name: name, maxAge: maxAge}
	c.loops = append(c.loops, l)
	return func() {
		now := c.now()
		l.last.Store(&now)
	}
}

// Check reports the current status. Reasons are logged when they change and
// never returned, because callers may be unauthenticated.
func (c *Checker) Check(ctx context.Context) Status {
	dbErr := c.database(ctx)
	if dbErr != nil && ctx.Err() != nil {
		return Unready // The caller left. This says nothing about the database.
	}
	now := c.now()
	status := Ready
	var reasons []string
	if dbErr != nil {
		status = Unready
		reasons = append(reasons, "database: "+dbErr.Error())
	}
	for _, l := range c.loops {
		last := l.last.Load()
		switch {
		case last == nil && now.Sub(c.started) <= startupGrace:
			if status == Ready {
				status = Starting
			}
		case last == nil:
			status = Unready
			reasons = append(reasons, l.name+" loop never made progress")
		case now.Sub(*last) > l.maxAge:
			status = Unready
			reasons = append(reasons, l.name+" loop made no progress for over "+l.maxAge.String())
		}
	}
	c.report(strings.Join(reasons, "; "))
	return status
}

// database returns the cached probe result, or joins the single probe in
// flight. A probe stuck past its timeout is never joined by a second one.
func (c *Checker) database(ctx context.Context) error {
	c.mu.Lock()
	now := c.now()
	if c.flight == nil {
		if !c.probedAt.IsZero() && now.Sub(c.probedAt) < probeEvery {
			defer c.mu.Unlock()
			return c.probeErr
		}
		c.flight = &probeFlight{started: now, done: make(chan struct{})}
		// The result is shared, so one caller leaving must not cancel it.
		go c.runProbe(context.WithoutCancel(ctx), c.flight)
	}
	flight := c.flight
	c.mu.Unlock()

	timer := time.NewTimer(c.timeout - now.Sub(flight.started))
	defer timer.Stop()
	select {
	case <-flight.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.probeErr
	case <-timer.C:
		return errProbeTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Checker) runProbe(ctx context.Context, flight *probeFlight) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	err := c.probe(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probeErr, c.probedAt, c.flight = err, c.now(), nil
	close(flight.done)
}

func (c *Checker) report(reasons string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reasons == c.reported {
		return
	}
	c.reported = reasons
	if reasons == "" {
		log.Print("readiness: earlier problems have cleared")
		return
	}
	log.Printf("readiness: control plane is not ready: %s", reasons)
}

// ServeHTTP answers 200 when ready and 503 otherwise.
func (c *Checker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status := c.Check(r.Context())
	code := http.StatusOK
	if status != Ready {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]Status{"status": status})
}
