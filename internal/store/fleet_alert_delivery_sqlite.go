//go:build !localtest

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

const fleetAlertDeliveryPruneBatch = 100

var _ FleetAlertDeliveryStore = (*SQLite)(nil)

func (s *SQLite) fleetAlertTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func saveFleetAlertTx(ctx context.Context, tx *sql.Tx, alert FleetAlert) error {
	data, err := marshal(alert)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fleet_alerts(id,data,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,updated_at=excluded.updated_at`,
		alert.ID, data, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// queueFleetAlertDeliveryTx queues d. An event with the same ID is left alone
// unless it had been withdrawn; then it is revived under that ID.
func queueFleetAlertDeliveryTx(ctx context.Context, tx *sql.Tx, d FleetAlertDelivery) error {
	existing, err := fleetAlertDeliveryTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE id=?`, d.ID)
	if errors.Is(err, ErrNotFound) {
		return insertFleetAlertDeliveryTx(ctx, tx, d)
	}
	if err != nil || existing.State != DeliveryCancelled {
		return err
	}
	// The receiver may already have it, and its request may still be running.
	d.Uncertain, d.LastAttemptAt = existing.Uncertain, existing.LastAttemptAt
	if retry := existing.LastAttemptAt.Add(time.Minute); retry.After(d.NextAttemptAt) {
		d.NextAttemptAt = retry
	}
	return updateFleetAlertDeliveryTx(ctx, tx, d)
}

func insertFleetAlertDeliveryTx(ctx context.Context, tx *sql.Tx, d FleetAlertDelivery) error {
	data, err := marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fleet_alert_deliveries(id,alert_id,incident_id,state,next_attempt_at,last_attempt_at,data) VALUES(?,?,?,?,?,?,?)`,
		d.ID, d.Alert.ID, d.IncidentID, d.State, unixMilli(d.NextAttemptAt), unixMilli(d.LastAttemptAt), data)
	return err
}

func updateFleetAlertDeliveryTx(ctx context.Context, tx *sql.Tx, d FleetAlertDelivery) error {
	data, err := marshal(d)
	if err != nil {
		return err
	}
	return requireOneRow(tx.ExecContext(ctx, `UPDATE fleet_alert_deliveries SET state=?,next_attempt_at=?,last_attempt_at=?,data=? WHERE id=?`,
		d.State, unixMilli(d.NextAttemptAt), unixMilli(d.LastAttemptAt), data, d.ID))
}

func fleetAlertDeliveryTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (FleetAlertDelivery, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, query, args...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetAlertDelivery{}, ErrNotFound
	}
	if err != nil {
		return FleetAlertDelivery{}, err
	}
	return decode[FleetAlertDelivery](data)
}

// maybeReceived reports whether the receiver has, or could have, the event.
func maybeReceived(d FleetAlertDelivery) bool {
	return d.State == DeliveryDelivered || d.Uncertain
}

// fleetAlertAnnouncements is what is known to have been announced for one
// incident. Only the transactions in this file write it.
type fleetAlertAnnouncements struct {
	Severity   string    `json:"severity,omitempty"`  // highest delivered, or given up on
	CriticalAt time.Time `json:"criticalAt,omitzero"` // last critical announcement
	Criticals  int       `json:"criticals,omitempty"` // numbers the next one
	Received   bool      `json:"received,omitempty"`  // an open event may have arrived
	Sources    []string  `json:"sources,omitempty"`   // named in an announcement
}

// allows reports whether announcing d would tell the receiver something new.
func (a fleetAlertAnnouncements) allows(d FleetAlertDelivery) bool {
	if a.Severity == "" || (d.Alert.Severity == "critical" && a.Severity != "critical") {
		return true
	}
	if len(a.Sources) > 0 && slices.ContainsFunc(d.Alert.Sources, func(source string) bool { return !slices.Contains(a.Sources, source) }) {
		return true
	}
	return d.Alert.Severity == "critical" && d.Alert.SeveritySince.After(a.CriticalAt) &&
		!d.CreatedAt.Before(a.CriticalAt.Add(FleetAlertCriticalRepeat))
}

// announcementKey is the row key of what one destination was told about an
// incident. Incident IDs never contain a "|".
func announcementKey(incidentID, destination string) string {
	if destination == "" {
		return incidentID
	}
	return incidentID + "|" + destination
}

func announcementsTx(ctx context.Context, tx *sql.Tx, incidentID, destination string) (fleetAlertAnnouncements, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT data FROM fleet_alert_announcements WHERE incident_id=?`, announcementKey(incidentID, destination)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return fleetAlertAnnouncements{}, nil
	}
	if err != nil {
		return fleetAlertAnnouncements{}, err
	}
	return decode[fleetAlertAnnouncements](data)
}

func saveAnnouncementsTx(ctx context.Context, tx *sql.Tx, d FleetAlertDelivery, a fleetAlertAnnouncements) error {
	data, err := marshal(a)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fleet_alert_announcements(incident_id,alert_id,data) VALUES(?,?,?) ON CONFLICT(incident_id) DO UPDATE SET data=excluded.data`, announcementKey(d.IncidentID, d.Destination), d.Alert.ID, data)
	return err
}

// recordAnnouncementTx notes an open event that was delivered or given up on.
func recordAnnouncementTx(ctx context.Context, tx *sql.Tx, d FleetAlertDelivery) error {
	a, err := announcementsTx(ctx, tx, d.IncidentID, d.Destination)
	if err != nil {
		return err
	}
	if d.Alert.Severity == "critical" {
		a.CriticalAt = d.LastAttemptAt
		a.Criticals++
	}
	if a.Severity != "critical" {
		a.Severity = d.Alert.Severity
	}
	a.Received = a.Received || maybeReceived(d)
	for _, source := range d.Alert.Sources {
		if !slices.Contains(a.Sources, source) {
			a.Sources = append(a.Sources, source)
		}
	}
	return saveAnnouncementsTx(ctx, tx, d, a)
}

// incidentReceivedTx reports whether the destination may have received any open
// event.
func incidentReceivedTx(ctx context.Context, tx *sql.Tx, incidentID, destination string) (bool, error) {
	a, err := announcementsTx(ctx, tx, incidentID, destination)
	if err != nil || a.Received {
		return a.Received, err
	}
	// A request may be running, or have ended without a result.
	events, err := fleetAlertDeliveriesTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE incident_id=?`, incidentID)
	return slices.ContainsFunc(events, func(d FleetAlertDelivery) bool {
		return d.Destination == destination && d.Event == FleetAlertEventOpen && maybeReceived(d)
	}), err
}

// withdrawOpenEventsTx cancels the open events among the pending ones selected.
func withdrawOpenEventsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	events, err := fleetAlertDeliveriesTx(ctx, tx, query, args...)
	if err != nil {
		return err
	}
	return cancelTx(ctx, tx, events, func(d FleetAlertDelivery) bool { return d.Event == FleetAlertEventOpen })
}

func cancelTx(ctx context.Context, tx *sql.Tx, events []FleetAlertDelivery, which func(FleetAlertDelivery) bool) error {
	for _, d := range events {
		if !which(d) {
			continue
		}
		d.State = DeliveryCancelled
		if err := updateFleetAlertDeliveryTx(ctx, tx, d); err != nil {
			return err
		}
	}
	return nil
}

func fleetAlertDeliveriesTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]FleetAlertDelivery, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FleetAlertDelivery
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		d, err := decode[FleetAlertDelivery](data)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// fleetAlertEventID is the stable ID of one event for one destination.
func fleetAlertEventID(destination string, parts ...string) string {
	if destination != "" {
		parts = append(parts, destination)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}

func (s *SQLite) SaveFleetAlertIncident(ctx context.Context, alert FleetAlert, incidentID string, events []FleetAlertDelivery) error {
	return s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		if err := saveFleetAlertTx(ctx, tx, alert); err != nil {
			return err
		}
		var keep []string
		for _, d := range events {
			announced, err := announcementsTx(ctx, tx, incidentID, d.Destination)
			if err != nil {
				return err
			}
			if !announced.allows(d) {
				continue
			}
			d.IncidentID = incidentID
			// The same announcement always has the same ID, however often it is
			// withdrawn and queued again.
			if d.ID == "" {
				d.ID = fleetAlertEventID(d.Destination, incidentID, d.Event, d.Alert.Severity, strconv.Itoa(announced.Criticals))
			}
			keep = append(keep, d.ID)
			if err := queueFleetAlertDeliveryTx(ctx, tx, d); err != nil {
				return err
			}
		}
		pending, err := fleetAlertDeliveriesTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE incident_id=? AND state='pending'`, incidentID)
		if err != nil {
			return err
		}
		return cancelTx(ctx, tx, pending, func(d FleetAlertDelivery) bool {
			return d.Event == FleetAlertEventOpen && !slices.Contains(keep, d.ID)
		})
	})
}

func (s *SQLite) ResolveFleetAlertIncident(ctx context.Context, alert FleetAlert, incidentID string, events []FleetAlertDelivery) error {
	return s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		if err := saveFleetAlertTx(ctx, tx, alert); err != nil {
			return err
		}
		if err := withdrawOpenEventsTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE incident_id=? AND state='pending'`, incidentID); err != nil {
			return err
		}
		for _, d := range events {
			received, err := incidentReceivedTx(ctx, tx, incidentID, d.Destination)
			if err != nil {
				return err
			}
			if !received {
				continue
			}
			d.IncidentID = incidentID
			if d.ID == "" {
				d.ID = fleetAlertEventID(d.Destination, incidentID, d.Event)
			}
			if err := queueFleetAlertDeliveryTx(ctx, tx, d); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQLite) ExpireFleetAlertDeliveries(ctx context.Context, configured []string, cutoff time.Time) error {
	return s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		pending, err := fleetAlertDeliveriesTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE state='pending' AND next_attempt_at<?`, cutoff.UnixMilli())
		if err != nil {
			return err
		}
		return cancelTx(ctx, tx, pending, func(d FleetAlertDelivery) bool { return !slices.Contains(configured, d.Destination) })
	})
}

func (s *SQLite) ClaimFleetAlertDelivery(ctx context.Context, destination string, now, retryAt time.Time) (FleetAlertDelivery, bool, error) {
	var claimed FleetAlertDelivery
	err := s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		d, err := fleetAlertDeliveryTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries AS d WHERE state='pending' AND next_attempt_at<=?
 AND COALESCE(json_extract(d.data,'$.destination'),'')=?
 AND NOT EXISTS(SELECT 1 FROM fleet_alert_deliveries AS e WHERE e.incident_id=d.incident_id AND e.state='pending' AND e.seq<d.seq
  AND COALESCE(json_extract(e.data,'$.destination'),'')=COALESCE(json_extract(d.data,'$.destination'),''))
 ORDER BY next_attempt_at,seq LIMIT 1`, now.UnixMilli(), destination)
		if err != nil {
			return err
		}
		claimed = d
		// Persist the pessimistic outcome; the caller gets the prior one so a
		// definite rejection can restore it.
		d.Attempts++
		d.LastAttemptAt = now
		d.NextAttemptAt = retryAt
		d.Uncertain = true
		claimed.Attempts, claimed.LastAttemptAt, claimed.NextAttemptAt = d.Attempts, d.LastAttemptAt, d.NextAttemptAt
		return updateFleetAlertDeliveryTx(ctx, tx, d)
	})
	if errors.Is(err, ErrNotFound) {
		return FleetAlertDelivery{}, false, nil
	}
	return claimed, err == nil, err
}

func (s *SQLite) FinishFleetAlertDelivery(ctx context.Context, d FleetAlertDelivery) error {
	return s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		current, err := fleetAlertDeliveryTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE id=?`, d.ID)
		switch {
		case errors.Is(err, ErrNotFound):
			err = insertFleetAlertDeliveryTx(ctx, tx, d)
		case err == nil:
			if current.State == DeliveryCancelled && d.State != DeliveryDelivered {
				d.State = DeliveryCancelled
			}
			err = updateFleetAlertDeliveryTx(ctx, tx, d)
		}
		if err != nil || d.Event != FleetAlertEventOpen {
			return err
		}
		if d.State == DeliveryDelivered || d.State == DeliveryFailed {
			if err := recordAnnouncementTx(ctx, tx, d); err != nil {
				return err
			}
		}
		if maybeReceived(d) {
			return nil
		}
		// Definitely rejected. If the incident ended during the request, its
		// resolve was queued in case the event arrived.
		received, err := incidentReceivedTx(ctx, tx, d.IncidentID, d.Destination)
		if err != nil || received {
			return err
		}
		resolves, err := fleetAlertDeliveriesTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE incident_id=? AND state='pending'`, d.IncidentID)
		if err != nil {
			return err
		}
		return cancelTx(ctx, tx, resolves, func(r FleetAlertDelivery) bool {
			return r.Destination == d.Destination && r.Event == FleetAlertEventResolve
		})
	})
}

func (s *SQLite) PruneFleetAlertDeliveries(ctx context.Context, now time.Time, keep int) (int, error) {
	pruned := 0
	err := s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		// A recently withdrawn event may still have a request in flight. The last
		// attempt for each destination is what the dashboard shows for it.
		old, err := fleetAlertDeliveriesTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE state!='pending'
 AND seq<=(SELECT seq FROM fleet_alert_deliveries WHERE state!='pending' ORDER BY seq DESC LIMIT 1 OFFSET ?)
 AND NOT(state='cancelled' AND last_attempt_at>?)
 AND id NOT IN (SELECT id FROM (SELECT id,ROW_NUMBER() OVER(PARTITION BY COALESCE(json_extract(data,'$.destination'),'') ORDER BY last_attempt_at DESC,seq DESC) AS nth
  FROM fleet_alert_deliveries WHERE state!='pending' AND last_attempt_at>0) WHERE nth=1)
 ORDER BY seq LIMIT ?`,
			keep, now.Add(-10*time.Minute).UnixMilli(), fleetAlertDeliveryPruneBatch)
		if err != nil {
			return err
		}
		for _, d := range old {
			// A withdrawn event that may have arrived is not recorded yet.
			if d.Event == FleetAlertEventOpen && maybeReceived(d) {
				a, err := announcementsTx(ctx, tx, d.IncidentID, d.Destination)
				if err != nil {
					return err
				}
				if !a.Received {
					a.Received = true
					if err := saveAnnouncementsTx(ctx, tx, d, a); err != nil {
						return err
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM fleet_alert_deliveries WHERE id=?`, d.ID); err != nil {
				return err
			}
		}
		pruned = len(old)
		// The incident ID is the key up to any "|"; see announcementKey.
		_, err = tx.ExecContext(ctx, `DELETE FROM fleet_alert_announcements WHERE incident_id IN (SELECT n.incident_id FROM fleet_alert_announcements n
 WHERE NOT EXISTS(SELECT 1 FROM fleet_alert_deliveries d WHERE d.incident_id IN (n.incident_id,substr(n.incident_id,1,instr(n.incident_id,'|')-1)) AND d.state='pending')
 AND NOT EXISTS(SELECT 1 FROM fleet_alerts a WHERE a.id=n.alert_id AND json_extract(a.data,'$.state') IN ('observing','active','resolving')) LIMIT ?)`, fleetAlertDeliveryPruneBatch)
		return err
	})
	return pruned, err
}

func (s *SQLite) LastFleetAlertDelivery(ctx context.Context, destination string) (FleetAlertDelivery, error) {
	var out FleetAlertDelivery
	err := s.fleetAlertTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = fleetAlertDeliveryTx(ctx, tx, `SELECT data FROM fleet_alert_deliveries WHERE last_attempt_at>0
 AND COALESCE(json_extract(data,'$.destination'),'')=? ORDER BY last_attempt_at DESC,seq DESC LIMIT 1`, destination)
		return err
	})
	return out, err
}

func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
