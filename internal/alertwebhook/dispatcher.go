package alertwebhook

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

// removedGrace is how long events wait for a destination that is no longer
// configured. A resolve is never queued twice, so a misspelled name must not
// lose it before someone notices.
const removedGrace = 7 * 24 * time.Hour

// ErrTestInProgress is returned while another test notification is being sent.
var ErrTestInProgress = errors.New("a test notification is already being sent")

// Dispatcher runs one Notifier per destination. Each has its own queue, so one
// that is slow or down does not hold up the others.
type Dispatcher struct {
	destinations []*Notifier
	store        store.FleetAlertDeliveryStore
	testMu       sync.Mutex
}

// New validates the destinations, at least one, and returns their Dispatcher.
// Call Run to start delivery.
func New(cfgs []Config, st store.Store) (*Dispatcher, error) {
	cfgs, err := validateAll(cfgs)
	if err != nil {
		return nil, err
	}
	if len(cfgs) == 0 {
		return nil, errors.New("alert webhook delivery requires a destination")
	}
	d := &Dispatcher{}
	for _, cfg := range cfgs {
		n, err := newNotifier(cfg, st)
		if err != nil {
			return nil, err
		}
		d.destinations, d.store = append(d.destinations, n), n.store
	}
	return d, nil
}

// Destinations returns the notifiers in configured order.
func (d *Dispatcher) Destinations() []*Notifier { return d.destinations }

// Delay is how long a problem must last before it is sent anywhere.
func (d *Dispatcher) Delay() time.Duration { return d.destinations[0].cfg.Delay }

// Wake asks Run to look for due events now. It never blocks.
func (d *Dispatcher) Wake() {
	for _, n := range d.destinations {
		n.Wake()
	}
}

// Run delivers due events until ctx ends. It returns only once the results of
// requests in flight are saved, so wait for it before closing the store. While
// held reports true, events stay queued; held may be nil.
func (d *Dispatcher) Run(ctx context.Context, held func(context.Context) bool) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, n := range d.destinations {
		wg.Go(func() { n.run(ctx, held) })
	}
	names := make([]string, 0, len(d.destinations))
	for _, n := range d.destinations {
		names = append(names, n.cfg.Name)
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if err := d.store.ExpireFleetAlertDeliveries(ctx, names, time.Now().Add(-removedGrace)); err != nil && ctx.Err() == nil {
			log.Printf("alert webhook: drop events of removed destinations: %v", err)
		}
		if _, err := d.store.PruneFleetAlertDeliveries(ctx, time.Now().UTC(), store.FleetAlertDeliveryHistory); err != nil && ctx.Err() == nil {
			log.Printf("alert webhook: prune history: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SendTest makes one attempt to send a test event to every destination,
// whatever its filters, and records the outcomes in configured order.
func (d *Dispatcher) SendTest(ctx context.Context) ([]store.FleetAlertDelivery, error) {
	if !d.testMu.TryLock() {
		return nil, ErrTestInProgress
	}
	defer d.testMu.Unlock()
	sent := make([]store.FleetAlertDelivery, len(d.destinations))
	errs := make([]error, len(d.destinations))
	var wg sync.WaitGroup
	for i, n := range d.destinations {
		wg.Go(func() { sent[i], errs[i] = n.sendTest(ctx) })
	}
	wg.Wait()
	return sent, errors.Join(errs...)
}
