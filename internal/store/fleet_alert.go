package store

import (
	"context"
	"time"
)

// FleetAlert is a durable observation of one stable fleet condition.
type FleetAlert struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Detail       string `json:"detail"`
	Href         string `json:"href"`
	Severity     string `json:"severity"`
	Cause        string `json:"cause"`
	AffectedType string `json:"affectedType,omitempty"`
	AffectedID   string `json:"affectedId,omitempty"`
	// AffectedName is the display name of the affected host or pool, if known.
	AffectedName      string    `json:"affectedName,omitempty"`
	Repository        string    `json:"repository,omitempty"`
	State             string    `json:"state"`
	FirstSeenAt       time.Time `json:"firstSeenAt"`
	LastSeenAt        time.Time `json:"lastSeenAt"`
	RecoveryStartedAt time.Time `json:"recoveryStartedAt,omitempty"`
	ResolvedAt        time.Time `json:"resolvedAt,omitempty"`
	AcknowledgedAt    time.Time `json:"acknowledgedAt,omitempty"`
	MutedUntil        time.Time `json:"mutedUntil,omitempty"`
	// SeveritySince is when Severity last changed; zero means FirstSeenAt.
	SeveritySince time.Time `json:"severitySince,omitzero"`
	// AcknowledgedSeverity is the severity the operator acknowledged. A later,
	// higher severity notifies again. Empty (older rows) covers every severity.
	AcknowledgedSeverity string `json:"acknowledgedSeverity,omitempty"`
	// Sources are the public repositories this incident has named so far. One
	// more ends the acknowledgment and notifies again.
	Sources []string `json:"sources,omitempty"`
	// Announced means a notification was queued for this incident at some point.
	// What the receiver actually got is recorded by the delivery store.
	Announced bool `json:"announced,omitempty"`
	// Individual marks a listener alert that became active on its own. Rows
	// from before listener grouping lack it.
	Individual    bool             `json:"individual,omitempty"`
	AffectedPools []FleetAlertPool `json:"affectedPools,omitempty"`
}

// FleetAlertStore is optional so lightweight Store implementations used by
// tests and tools do not have to persist alert state.
type FleetAlertStore interface {
	UpsertFleetAlert(context.Context, FleetAlert) error
	GetFleetAlert(context.Context, string) (FleetAlert, error)
	ListFleetAlerts(context.Context) ([]FleetAlert, error)
	ListOpenFleetAlerts(context.Context) ([]FleetAlert, error)
}

// Fleet alert states. Grouped is terminal: the observation was folded into the
// fleet-wide listener incident before it became an alert of its own.
const (
	FleetAlertObserving = "observing"
	FleetAlertActive    = "active"
	FleetAlertResolving = "resolving"
	FleetAlertResolved  = "resolved"
	FleetAlertGrouped   = "grouped"
)

// Open reports whether the alert is still being tracked.
func (a FleetAlert) Open() bool {
	return a.State == FleetAlertObserving || a.State == FleetAlertActive || a.State == FleetAlertResolving
}

// FleetAlertPool is one runner pool covered by a fleet-wide incident.
type FleetAlertPool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Since is when the pool's current failure was first seen; zero while its
	// listener is healthy but the incident is still confirming recovery.
	Since time.Time `json:"since,omitzero"`
}

// Outbound notification events and delivery states.
const (
	FleetAlertEventOpen    = "open"
	FleetAlertEventResolve = "resolve"
	FleetAlertEventTest    = "test"

	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
	DeliveryCancelled = "cancelled"
)

// FleetAlertDelivery is one outbound notification. Alert is a snapshot, so
// every retry sends the same content under the same ID.
type FleetAlertDelivery struct {
	ID         string `json:"id"`
	IncidentID string `json:"incidentId"`
	// Destination names the receiver. Each one has its own events and its own
	// record of what was announced. Empty is the one set by
	// RUNNERHUB_ALERT_WEBHOOK_URL, as in rows from before there were several.
	Destination   string     `json:"destination,omitempty"`
	Event         string     `json:"event"`
	State         string     `json:"state"`
	Alert         FleetAlert `json:"alert"`
	CreatedAt     time.Time  `json:"createdAt"`
	NextAttemptAt time.Time  `json:"nextAttemptAt,omitzero"`
	LastAttemptAt time.Time  `json:"lastAttemptAt,omitzero"`
	Attempts      int        `json:"attempts"`
	// Uncertain means some attempt may have reached the receiver without a
	// confirmed response (timeout, or a restart during the request).
	Uncertain bool `json:"uncertain,omitempty"`
	// LastStatus and LastError are sanitized: never a URL, token or body.
	LastStatus int    `json:"lastStatus,omitempty"`
	LastError  string `json:"lastError,omitempty"`
}

const (
	// FleetAlertCriticalRepeat is the least time between two critical
	// announcements of one incident whose severity goes down and up again.
	FleetAlertCriticalRepeat = 4 * time.Hour
	// FleetAlertDeliveryHistory is how many finished events are kept.
	FleetAlertDeliveryHistory = 500
)

// FleetAlertDeliveryStore is the durable outbox. Each method is one short
// transaction; none may be held open across an HTTP request.
//
// The caller states what should be announced now, from the latest sample. The
// store alone knows what was announced: it keeps a small record per incident
// and destination, apart from the pending events and the prunable history.
type FleetAlertDeliveryStore interface {
	// SaveFleetAlertIncident saves an open alert and makes events, at most one
	// per destination, the only open events waiting to be sent for it. None
	// withdraws all. An event whose severity was already announced to its
	// destination is not queued again; a critical one may repeat after
	// FleetAlertCriticalRepeat if the severity rose again since. An event with a
	// source that was not announced yet is always queued.
	SaveFleetAlertIncident(ctx context.Context, alert FleetAlert, incidentID string, events []FleetAlertDelivery) error
	// ResolveFleetAlertIncident saves a closed alert, withdraws its waiting open
	// events, and queues each of events only if its destination may have
	// received an open event.
	ResolveFleetAlertIncident(ctx context.Context, alert FleetAlert, incidentID string, events []FleetAlertDelivery) error
	// ClaimFleetAlertDelivery takes the destination's next due event and pushes
	// its next attempt to retryAt, so a crash mid-request leads to a retry.
	// Events of one incident are claimed strictly in order.
	ClaimFleetAlertDelivery(ctx context.Context, destination string, now, retryAt time.Time) (FleetAlertDelivery, bool, error)
	// FinishFleetAlertDelivery records an attempt. An event withdrawn during the
	// request stays withdrawn unless it was delivered. If an open event was
	// definitely rejected, a resolve waiting on it alone is withdrawn too.
	FinishFleetAlertDelivery(ctx context.Context, delivery FleetAlertDelivery) error
	// PruneFleetAlertDeliveries removes one bounded batch of finished events
	// beyond the newest keep, and returns its size. Pending events, the last
	// finished event of each destination and the records of open incidents are
	// never removed.
	PruneFleetAlertDeliveries(ctx context.Context, now time.Time, keep int) (int, error)
	// LastFleetAlertDelivery returns the destination's most recently attempted
	// event.
	LastFleetAlertDelivery(ctx context.Context, destination string) (FleetAlertDelivery, error)
	// ExpireFleetAlertDeliveries cancels events that were due before cutoff and
	// wait for a destination not in configured. Newer ones stay, because the
	// destination may be missing by mistake.
	ExpireFleetAlertDeliveries(ctx context.Context, configured []string, cutoff time.Time) error
}
