//go:build !localtest

package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/migrations"
	"log"
	_ "modernc.org/sqlite"
	"os"
	"strings"
	"time"
)

type SQLite struct {
	db      *sql.DB
	reports *sql.DB
	// Now is the clock for host availability schedules; nil means time.Now.
	Now func() time.Time
}

// workerRecord is the persisted form of core.Worker. Job diagnostics are
// excluded from core.Worker's JSON so API responses never expose them, but the
// store must persist them.
type workerRecord struct {
	core.Worker
	JobDiagnostics *core.JobDiagnostics `json:"jobDiagnostics,omitempty"`
}

// connectionSettings returns path with the settings that SQLite keeps for each
// connection. database/sql replaces the connection when a query is cancelled,
// for example because the client went away, and only the driver's _pragma
// options are also applied to the new one.
func connectionSettings(path string) string {
	if path == "" { // A temporary database, which takes no options.
		return path
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(normal)"
}

// createPrivate makes a new database readable only by its owner. SQLite would
// apply the umask, and gives its journal files the database's own mode. path
// may be a link to a file that does not exist yet. An existing file keeps its
// mode, a "file:" URI is left to SQLite, and SQLite reports errors.
func createPrivate(path string) {
	name, _, _ := strings.Cut(path, "?")
	if name == "" || name == ":memory:" || strings.HasPrefix(name, "file:") {
		return
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		return
	}
	if f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE, 0o600); err == nil { // #nosec G304 -- configured data path.
		_ = f.Close()
	}
}

func OpenSQLite(path string) (*SQLite, error) {
	createPrivate(path)
	db, err := sql.Open("sqlite", connectionSettings(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &SQLite{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(migrations.PoolTrustUp); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate pool trust: %w", err)
	}
	if err := s.migrateCommandTimestamps(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateOperations(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateAgentUpdateLeases(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateJobTimeline(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateUnmatchedScaleEvents(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateLifecycleRetention(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateStuckJobs(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateInfraRetries(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateUnconfirmedCreates(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Keep long history scans off the connection that admits jobs and saves
	// heartbeats. WAL readers see a committed snapshot while writes continue.
	// Temporary and in-memory databases need the original connection.
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.reports = db
	if mode == "wal" {
		s.reports, err = sql.Open("sqlite", connectionSettings(path)+"&_pragma=query_only(1)")
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		s.reports.SetMaxOpenConns(1)
	}
	return s, nil
}
func (s *SQLite) Close() error {
	if s.reports != s.db {
		return errors.Join(s.reports.Close(), s.db.Close())
	}
	return s.db.Close()
}

func (s *SQLite) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS hosts(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS pools(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS workers(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS fleet_alerts(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
-- Outbound alert notifications; seq keeps the events of one incident in order. Times are Unix milliseconds.
CREATE TABLE IF NOT EXISTS fleet_alert_deliveries(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, alert_id TEXT NOT NULL, incident_id TEXT NOT NULL, state TEXT NOT NULL, next_attempt_at INTEGER NOT NULL, last_attempt_at INTEGER NOT NULL DEFAULT 0, data BLOB NOT NULL);
-- What was announced for each open incident, independent of the prunable history above.
CREATE TABLE IF NOT EXISTS fleet_alert_announcements(incident_id TEXT PRIMARY KEY, alert_id TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS idx_fleet_alert_deliveries_incident ON fleet_alert_deliveries(incident_id,seq);
CREATE INDEX IF NOT EXISTS idx_workers_updated_history ON workers(updated_at DESC,id DESC);
-- Live control-plane paths must never scan historical deleted workers.
CREATE INDEX IF NOT EXISTS idx_workers_non_deleted ON workers(updated_at DESC,id DESC) WHERE COALESCE(json_extract(data,'$.state'),'') != 'deleted';
CREATE INDEX IF NOT EXISTS idx_workers_deregister_due ON workers(julianday(json_extract(data,'$.githubDeregistrationRetry.nextAttemptAt')),id) WHERE json_extract(data,'$.state') = 'deleted' AND json_type(data,'$.githubDeregistrationRetry') = 'object';
-- Include deleted rows so an old GitHub JIT runner cannot be created twice after restart.
CREATE INDEX IF NOT EXISTS idx_workers_scale_identity ON workers(json_extract(data,'$.poolId'),json_extract(data,'$.runnerName')) WHERE COALESCE(json_extract(data,'$.runnerName'),'') != '';
CREATE INDEX IF NOT EXISTS idx_workers_pool_history ON workers(json_extract(data,'$.poolId'),updated_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS idx_workers_host_history ON workers(json_extract(data,'$.hostId'),updated_at DESC,id DESC);
-- Host-supplied runners only, so container workers do not pay for it.
DROP INDEX IF EXISTS idx_workers_host_runner; -- an earlier version creates it again
CREATE INDEX IF NOT EXISTS idx_workers_host_isolation_runner ON workers(json_extract(data,'$.poolId'),json_extract(data,'$.hostId'),json_extract(data,'$.isolation'),updated_at DESC,id DESC) WHERE json_extract(data,'$.isolation') IN ('host-persistent','microvm','vm-provider') AND (COALESCE(json_extract(data,'$.githubRunnerVersion'),'') != '' OR COALESCE(json_extract(data,'$.refusedRunnerVersion'),'') != '');
CREATE INDEX IF NOT EXISTS idx_workers_ci_candidates ON workers(julianday(CASE WHEN COALESCE(json_extract(data,'$.completedAt'),'') NOT IN ('','0001-01-01T00:00:00Z') THEN json_extract(data,'$.completedAt') ELSE json_extract(data,'$.failedAt') END)) WHERE COALESCE(json_extract(data,'$.repository'),'') != '' AND CAST(COALESCE(json_extract(data,'$.workflowRunId'),0) AS INTEGER)>0 AND COALESCE(json_extract(data,'$.startedAt'),'') != '' AND (CASE WHEN COALESCE(json_extract(data,'$.completedAt'),'') NOT IN ('','0001-01-01T00:00:00Z') THEN json_extract(data,'$.completedAt') ELSE json_extract(data,'$.failedAt') END) != '';
CREATE TABLE IF NOT EXISTS audit_events(id INTEGER PRIMARY KEY AUTOINCREMENT, actor TEXT NOT NULL, action TEXT NOT NULL, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL, result TEXT NOT NULL, safe_detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
-- Retain command IDs for durable, exactly-once result observation across retries/restarts.
CREATE TABLE IF NOT EXISTS provider_delete_results(command_id TEXT PRIMARY KEY, observed_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_audit_created_at ON audit_events(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_provider_delete ON audit_events(id) WHERE action='provider_delete_result';
CREATE INDEX IF NOT EXISTS idx_worker_delete_reports ON audit_events(resource_id,actor,id DESC) WHERE action='provider_delete_result';
CREATE TABLE IF NOT EXISTS agent_commands(id TEXT PRIMARY KEY, host_id TEXT NOT NULL, worker_id TEXT NOT NULL, command_type TEXT NOT NULL, payload BLOB NOT NULL, created_at TEXT NOT NULL, lease_until TEXT, attempts INTEGER NOT NULL DEFAULT 0, acked_at TEXT);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_commands_active_semantic ON agent_commands(host_id, worker_id, command_type) WHERE acked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_agent_commands_delivery ON agent_commands(host_id, acked_at, lease_until, created_at);
CREATE INDEX IF NOT EXISTS idx_undelivered_creates ON agent_commands(created_at) WHERE command_type='create' AND attempts=0 AND acked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_worker_command_history ON agent_commands(worker_id,host_id,command_type);
-- The global admission gate persists across self-redeployment.
CREATE TABLE IF NOT EXISTS deployment_maintenance(id INTEGER PRIMARY KEY CHECK(id=1), data BLOB NOT NULL);
-- One row, overwritten by each readiness probe.
CREATE TABLE IF NOT EXISTS readiness_probe(id INTEGER PRIMARY KEY CHECK(id=1), checked_at TEXT NOT NULL);
-- One row: since when the control plane has been listening, and when it last said so.
CREATE TABLE IF NOT EXISTS control_plane_listening(id INTEGER PRIMARY KEY CHECK(id=1), data BLOB NOT NULL);`)
	return err
}
func marshal(v any) ([]byte, error) {
	if w, ok := v.(core.Worker); ok {
		v = workerRecord{Worker: w, JobDiagnostics: w.JobDiagnostics}
	}
	return json.Marshal(v)
}
func decode[T any](b []byte) (T, error) {
	var v T
	if w, ok := any(&v).(*core.Worker); ok {
		var r workerRecord
		err := json.Unmarshal(b, &r)
		*w = r.Worker
		w.JobDiagnostics = r.JobDiagnostics
		return v, err
	}
	err := json.Unmarshal(b, &v)
	return v, err
}
func upsert(ctx context.Context, db workerDB, table, id string, v any) error {
	b, err := marshal(v)
	if err != nil {
		return err
	}
	q := fmt.Sprintf("INSERT INTO %s(id,data,updated_at) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,updated_at=excluded.updated_at", table)
	_, err = db.ExecContext(ctx, q, id, b, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}
func get[T any](ctx context.Context, db workerDB, table, id string) (T, error) {
	var b []byte
	q := fmt.Sprintf("SELECT data FROM %s WHERE id=?", table)
	err := db.QueryRowContext(ctx, q, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		var z T
		return z, ErrNotFound
	}
	if err != nil {
		var z T
		return z, err
	}
	return decode[T](b)
}
func list[T any](ctx context.Context, db *sql.DB, table string) ([]T, error) {
	return listOrdered[T](ctx, db, table, "updated_at DESC")
}

func listOrdered[T any](ctx context.Context, db *sql.DB, table, order string) ([]T, error) {
	q := fmt.Sprintf("SELECT data FROM %s ORDER BY %s", table, order)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		v, err := decode[T](b)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// UpsertHost preserves the stored placement domain so a heartbeat's stale
// read-modify-write cannot revert an operator assignment.
func (s *SQLite) UpsertHost(ctx context.Context, v core.Host) error {
	return s.upsertHost(ctx, v, false)
}

// UpsertHostWithPlacementDomain writes v including its placement domain in
// one statement, for operator edits that change the domain with other fields.
func (s *SQLite) UpsertHostWithPlacementDomain(ctx context.Context, v core.Host) error {
	return s.upsertHost(ctx, v, true)
}

func (s *SQLite) upsertHost(ctx context.Context, v core.Host, setDomain bool) error {
	b, err := encodeHost(v)
	if err != nil {
		return err
	}
	keepDomain := 1
	if setDomain {
		keepDomain = 0
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO hosts(id,data,updated_at) VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET
 data=json_set(excluded.data,
  '$.placementDomainId',CASE WHEN ?4=1 THEN COALESCE(json_extract(hosts.data,'$.placementDomainId'),'')
    ELSE COALESCE(json_extract(excluded.data,'$.placementDomainId'),'') END,
  '$.schedulingDisabled',json(CASE WHEN COALESCE(json_extract(hosts.data,'$.schedulingDisabled'),0)=1 THEN 'true' ELSE 'false' END),
  '$.cpuOvercommitPercent',COALESCE(json_extract(hosts.data,'$.cpuOvercommitPercent'),0),
  '$.availabilitySchedule',json(COALESCE(json_extract(hosts.data,'$.availabilitySchedule'),'null')),
  '$.maintenanceWindow',json(COALESCE(json_extract(hosts.data,'$.maintenanceWindow'),'null')),
  '$.wakeSettings',json(COALESCE(json_extract(hosts.data,'$.wakeSettings'),'null')),
  '$.wakeAttempt',json(COALESCE(json_extract(hosts.data,'$.wakeAttempt'),'null')),
  '$.lastAutoWake',json(COALESCE(json_extract(hosts.data,'$.lastAutoWake'),'null')),
  '$.wokeAt',COALESCE(json_extract(hosts.data,'$.wokeAt'),'0001-01-01T00:00:00Z'),
  '$.idleSleep',json(COALESCE(json_extract(hosts.data,'$.idleSleep'),'null')),
  '$.wakeVerified',json(COALESCE(json_extract(hosts.data,'$.wakeVerified'),'null')),
  '$.wakeVerifiedMachine',json(COALESCE(json_extract(hosts.data,'$.wakeVerifiedMachine'),'null')),
  '$.sleep',json(COALESCE(json_extract(hosts.data,'$.sleep'),'null')),
  '$.sleepEnded',json(COALESCE(json_extract(hosts.data,'$.sleepEnded'),'null')),
  '$.idleSleepStoppedAt',COALESCE(json_extract(hosts.data,'$.idleSleepStoppedAt'),'0001-01-01T00:00:00Z'),
  '$.idleSleepStoppedReason',COALESCE(json_extract(hosts.data,'$.idleSleepStoppedReason'),''),
  '$.wakeUnproven',json(COALESCE(json_extract(hosts.data,'$.wakeUnproven'),'null')),
  '$.machineClock',json(COALESCE(json_extract(hosts.data,'$.machineClock'),'null')),
  '$.rejoin',json(COALESCE(json_extract(hosts.data,'$.rejoin'),'null')),
  '$.pendingLostCleanup',json(COALESCE(json_extract(hosts.data,'$.pendingLostCleanup'),'null')),
  '$.resourceAudit',json(CASE WHEN julianday(json_extract(excluded.data,'$.resourceAudit.collectedAt')) >
    COALESCE(julianday(json_extract(hosts.data,'$.resourceAudit.collectedAt')),0)
    THEN json_extract(excluded.data,'$.resourceAudit') ELSE json_extract(hosts.data,'$.resourceAudit') END)),
 updated_at=excluded.updated_at
 WHERE json_extract(hosts.data,'$.state') != 'archived'`, v.ID, b, time.Now().UTC().Format(time.RFC3339Nano), keepDomain)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrHostArchived
	}
	return nil
}
func (s *SQLite) GetHost(ctx context.Context, id string) (core.Host, error) {
	rec, err := get[hostRecord](ctx, s.db, "hosts", id)
	return s.withAvailability(rec.host()), err
}

// UpdateHost applies mutate to the current host row and persists the result
// only if no other writer changed the row in between, retrying otherwise.
// Callers modify only the fields they own, so concurrent operator edits such
// as a drain are never overwritten with a stale snapshot. Archived hosts are
// rejected with ErrHostArchived.
func (s *SQLite) UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	// Every lost attempt means that another writer saved a change. Giving up can
	// waste a one-time enrollment token, so leave room for many writers at once.
	const attempts = 25
	for range attempts {
		var raw []byte
		err := s.db.QueryRowContext(ctx, "SELECT data FROM hosts WHERE id=?", id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return core.Host{}, ErrNotFound
		}
		if err != nil {
			return core.Host{}, err
		}
		var host core.Host
		if err := decodeHostInto(raw, &host); err != nil {
			return core.Host{}, err
		}
		if host.State == core.HostArchived {
			return core.Host{}, ErrHostArchived
		}
		if err := mutate(&host); err != nil {
			return core.Host{}, err
		}
		if host.ID != id {
			return core.Host{}, errors.New("host identity changed during update")
		}
		b, err := encodeHost(host)
		if err != nil {
			return core.Host{}, err
		}
		// Match the original bytes so a concurrent writer forces a retry. UpsertHost
		// stores json_set output as TEXT, so compare and store as TEXT: SQLite never
		// treats a TEXT value as equal to a BLOB parameter.
		res, err := s.db.ExecContext(ctx, "UPDATE hosts SET data=?,updated_at=? WHERE id=? AND CAST(data AS TEXT)=?",
			string(b), time.Now().UTC().Format(time.RFC3339Nano), id, string(raw))
		if err != nil {
			return core.Host{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return core.Host{}, err
		}
		if n == 1 {
			return s.withAvailability(host), nil
		}
		if err := ctx.Err(); err != nil {
			return core.Host{}, err
		}
	}
	return core.Host{}, fmt.Errorf("host %s changed concurrently during %d update attempts", id, attempts)
}
func (s *SQLite) ListHosts(ctx context.Context) ([]core.Host, error) {
	recs, err := list[hostRecord](ctx, s.db, "hosts")
	if err != nil {
		return nil, err
	}
	out := make([]core.Host, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.withAvailability(rec.host()))
	}
	return out, nil
}
func (s *SQLite) UpsertPool(ctx context.Context, v core.RunnerPool) error {
	v.TrustClass = v.EffectiveTrust()
	return upsert(ctx, s.db, "pools", v.ID, v)
}

// UpsertPools implements PoolBatchWriter.
func (s *SQLite) UpsertPools(ctx context.Context, pools []core.RunnerPool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, v := range pools {
		v.TrustClass = v.EffectiveTrust()
		if err := upsert(ctx, tx, "pools", v.ID, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *SQLite) GetPool(ctx context.Context, id string) (core.RunnerPool, error) {
	return get[core.RunnerPool](ctx, s.db, "pools", id)
}
func (s *SQLite) ListPools(ctx context.Context) ([]core.RunnerPool, error) {
	return list[core.RunnerPool](ctx, s.db, "pools")
}
func (s *SQLite) UpsertWorker(ctx context.Context, v core.Worker) error {
	return upsert(ctx, s.db, "workers", v.ID, v)
}

type workerDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *SQLite) UpdateWorkerIfUnchanged(ctx context.Context, before, after core.Worker) (bool, error) {
	return updateWorkerIfUnchanged(ctx, s.db, before, after)
}

func updateWorkerIfUnchanged(ctx context.Context, db workerDB, before, after core.Worker) (bool, error) {
	if before.ID != after.ID {
		return false, errors.New("worker identity changed during update")
	}
	var raw []byte
	if err := db.QueryRowContext(ctx, "SELECT data FROM workers WHERE id=?", before.ID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	current, err := decode[core.Worker](raw)
	if err != nil {
		return false, err
	}
	currentData, err := marshal(current)
	if err != nil {
		return false, err
	}
	beforeData, err := marshal(before)
	if err != nil || !bytes.Equal(currentData, beforeData) {
		return false, err
	}
	afterData, err := marshal(after)
	if err != nil {
		return false, err
	}
	// Match the original bytes so another writer cannot change the row between
	// comparison and persistence, including changes that share a timestamp.
	res, err := db.ExecContext(ctx, "UPDATE workers SET data=?,updated_at=CASE WHEN ? THEN updated_at ELSE ? END WHERE id=? AND data=?",
		afterData, before.UpdatedAt.Equal(after.UpdatedAt), time.Now().UTC().Format(time.RFC3339Nano), before.ID, raw)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
func (s *SQLite) GetWorker(ctx context.Context, id string) (core.Worker, error) {
	return get[core.Worker](ctx, s.db, "workers", id)
}
func (s *SQLite) ListWorkers(ctx context.Context) ([]core.Worker, error) {
	return list[core.Worker](ctx, s.db, "workers")
}

const nonDeletedWorkersQuery = "SELECT data FROM workers WHERE COALESCE(json_extract(data,'$.state'),'') != 'deleted' ORDER BY updated_at DESC,id DESC"

const recentWorkersWindowQuery = `SELECT data FROM (
  SELECT id, data, updated_at FROM workers WHERE COALESCE(json_extract(data,'$.state'),'') != 'deleted'
  UNION ALL
  SELECT id, data, updated_at FROM workers WHERE COALESCE(json_extract(data,'$.state'),'') = 'deleted' AND updated_at >= ?
) ORDER BY updated_at DESC, id DESC`

// ListNonDeletedWorkers is the indexed snapshot for live reconciliation and
// scale-set recovery. ListWorkers still includes the full historical ledger.
func (s *SQLite) ListNonDeletedWorkers(ctx context.Context) ([]core.Worker, error) {
	return s.queryWorkers(ctx, nonDeletedWorkersQuery)
}

// ListDeletedWorkersDueForGitHubDeregistration uses the pending retry index,
// leaving pre-retry deleted history and future attempts out of the tick.
func (s *SQLite) ListDeletedWorkersDueForGitHubDeregistration(ctx context.Context, now time.Time, limit int) ([]core.Worker, error) {
	return s.queryWorkers(ctx, `SELECT data FROM workers
WHERE json_extract(data,'$.state') = 'deleted' AND json_type(data,'$.githubDeregistrationRetry') = 'object'
AND julianday(json_extract(data,'$.githubDeregistrationRetry.nextAttemptAt')) <= julianday(?)
ORDER BY julianday(json_extract(data,'$.githubDeregistrationRetry.nextAttemptAt')),id LIMIT ?`, now.UTC().Format(time.RFC3339Nano), limit)
}

func windowCutoff(cutoff time.Time) string {
	// Format with fixed 9-digit fractional seconds so RFC3339Nano timestamps
	// without fractional seconds ('...05Z') or with fractional seconds
	// ('...05.1Z') both sort >= '...05.000000000Z' instead of '.' < 'Z'
	// causing '...05.1Z' to compare less than '...05Z'.
	return cutoff.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// ListWorkersForWindow returns all non-deleted workers of any age plus any
// deleted workers with updated_at >= cutoff, ordered by updated_at DESC, id DESC.
func (s *SQLite) ListWorkersForWindow(ctx context.Context, cutoff time.Time) ([]core.Worker, error) {
	return s.queryWorkers(ctx, recentWorkersWindowQuery, windowCutoff(cutoff))
}

// ListWorkersForReport is ListWorkersForWindow on the connection for reports.
func (s *SQLite) ListWorkersForReport(ctx context.Context, cutoff time.Time) ([]core.Worker, error) {
	rows, err := s.reports.QueryContext(ctx, recentWorkersWindowQuery, windowCutoff(cutoff))
	if err != nil {
		return nil, err
	}
	return scanWorkers(rows)
}

const recentPoolWorkersQuery = "SELECT data FROM workers WHERE json_extract(data,'$.poolId')=? ORDER BY updated_at DESC,id DESC LIMIT ?"

// ListRecentPoolWorkers returns the pool's most recently updated workers,
// deleted ones included.
func (s *SQLite) ListRecentPoolWorkers(ctx context.Context, poolID string, limit int) ([]core.Worker, error) {
	return s.queryWorkers(ctx, recentPoolWorkersQuery, poolID, limit)
}

const recentHostWorkersQuery = "SELECT data FROM workers WHERE json_extract(data,'$.hostId')=? ORDER BY updated_at DESC,id DESC LIMIT ?"

// ListRecentHostWorkers returns the host's most recently updated workers,
// deleted ones included.
func (s *SQLite) ListRecentHostWorkers(ctx context.Context, hostID string, limit int) ([]core.Worker, error) {
	return s.queryWorkers(ctx, recentHostWorkersQuery, hostID, limit)
}

const (
	workersPageQuery     = "SELECT data FROM workers WHERE id>? ORDER BY id LIMIT ?"
	poolWorkersPageQuery = "SELECT data FROM workers WHERE id>? AND json_extract(data,'$.poolId')=? ORDER BY id LIMIT ?"
)

// ListWorkersPage implements WorkerPageReader.
func (s *SQLite) ListWorkersPage(ctx context.Context, poolID, after string, limit int) ([]core.Worker, error) {
	if poolID == "" {
		return s.queryWorkers(ctx, workersPageQuery, after, limit)
	}
	return s.queryWorkers(ctx, poolWorkersPageQuery, after, poolID, limit)
}

// +h.id drops the column's text affinity, which would rule out the index.
const latestHostRunnersQuery = `SELECT w.data FROM hosts h
CROSS JOIN (SELECT 'host-persistent' AS isolation UNION ALL SELECT 'microvm' UNION ALL SELECT 'vm-provider') i
CROSS JOIN workers w ON w.id=(SELECT id FROM workers
WHERE json_extract(data,'$.poolId')=? AND json_extract(data,'$.hostId')=+h.id AND json_extract(data,'$.isolation')=i.isolation
AND json_extract(data,'$.isolation') IN ('host-persistent','microvm','vm-provider')
AND (COALESCE(json_extract(data,'$.githubRunnerVersion'),'') != '' OR COALESCE(json_extract(data,'$.refusedRunnerVersion'),'') != '')
ORDER BY updated_at DESC,id DESC LIMIT 1)`

// ListLatestHostRunners implements PoolHistoryReader.
func (s *SQLite) ListLatestHostRunners(ctx context.Context, poolID string) ([]core.Worker, error) {
	return s.queryWorkers(ctx, latestHostRunnersQuery, poolID)
}

const scanPoolWorkersQuery = "SELECT data,updated_at FROM workers WHERE json_extract(data,'$.poolId')=? AND updated_at>=? ORDER BY updated_at DESC,id DESC"

// ScanPoolWorkers implements PoolHistoryReader.
func (s *SQLite) ScanPoolWorkers(ctx context.Context, poolID string, cutoff time.Time, visit func(core.Worker, time.Time) bool) error {
	rows, err := s.db.QueryContext(ctx, scanPoolWorkersQuery, poolID, windowCutoff(cutoff))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var updated string
		if err := rows.Scan(&raw, &updated); err != nil {
			return err
		}
		worker, err := decode[core.Worker](raw)
		if err != nil {
			return err
		}
		updatedAt, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			updatedAt = time.Now() // an odd row must neither fail nor end the scan
		}
		if !visit(worker, updatedAt) {
			break
		}
	}
	return rows.Err()
}

func (s *SQLite) queryWorkers(ctx context.Context, query string, args ...any) ([]core.Worker, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanWorkers(rows)
}

// scanWorkers reads and closes rows of one data column.
func scanWorkers(rows *sql.Rows) ([]core.Worker, error) {
	defer rows.Close()
	out := []core.Worker{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		worker, err := decode[core.Worker](raw)
		if err != nil {
			return nil, err
		}
		out = append(out, worker)
	}
	return out, rows.Err()
}
func (s *SQLite) AppendAudit(ctx context.Context, e core.AuditEvent) error {
	return insertAudit(ctx, s.db, e)
}

func insertAudit(ctx context.Context, db execer, e core.AuditEvent) error {
	// Callers pass fixed text. This is the last chance to catch a secret.
	e.SafeDetail = publicerr.Redact(e.SafeDetail)
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	return requireOneRow(db.ExecContext(ctx, "INSERT INTO audit_events(actor,action,resource_type,resource_id,result,safe_detail,created_at) VALUES(?,?,?,?,?,?,?)", e.Actor, e.Action, e.ResourceType, e.ResourceID, e.Result, e.SafeDetail, e.CreatedAt.Format(time.RFC3339Nano)))
}

// A trigger can silently ignore a write. A transaction that requires this
// mutation must roll back even when SQLite returned no execution error.
func requireOneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("expected one row to change, got %d", n)
	}
	return err
}

func (s *SQLite) ListAudit(ctx context.Context, limit int) ([]core.AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,actor,action,resource_type,resource_id,result,safe_detail,created_at FROM audit_events ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.AuditEvent
	for rows.Next() {
		var e core.AuditEvent
		var created string
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.ResourceType, &e.ResourceID, &e.Result, &e.SafeDetail, &created); err != nil {
			return nil, err
		}
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecordProviderDeleteResult claims a delete command exactly once and inserts
// its audit event in the same SQLite transaction. A post-callback ACK failure
// cannot create duplicate audit evidence on redelivery.
func (s *SQLite) RecordProviderDeleteResult(ctx context.Context, commandID, hostID, workerID string, event core.AuditEvent) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	at := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO provider_delete_results(command_id,observed_at)
SELECT id,? FROM agent_commands WHERE id=? AND host_id=? AND worker_id=? AND command_type=? AND acked_at IS NULL`, at.Format(time.RFC3339Nano), commandID, hostID, workerID, string(agent.CommandDelete))
	if err != nil {
		return false, err
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if inserted == 0 {
		return false, nil
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = at
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO audit_events(actor,action,resource_type,resource_id,result,safe_detail,created_at) VALUES(?,?,?,?,?,?,?)`,
		event.Actor, event.Action, event.ResourceType, event.ResourceID, event.Result, event.SafeDetail, event.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLite) ProviderDeleteSummary(ctx context.Context) (ProviderDeleteSummary, error) {
	// A sweep moves reports from the live ledger to the rollup atomically.
	// Read both from one snapshot so no report disappears between reads.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ProviderDeleteSummary{}, err
	}
	defer tx.Rollback()
	summary, err := readProviderDeleteSummaryRollup(ctx, tx)
	if err != nil {
		return summary, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT result,safe_detail,created_at FROM audit_events WHERE action='provider_delete_result' ORDER BY id`)
	if err != nil {
		return summary, err
	}
	defer rows.Close()
	for rows.Next() {
		var result, detail, createdAt string
		if err := rows.Scan(&result, &detail, &createdAt); err != nil {
			return summary, err
		}
		observedAt, err := time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			log.Printf("store: skipping malformed provider_delete_result created_at %q: %v", createdAt, err)
			continue
		}
		accumulateProviderDeleteRow(&summary, result, detail, observedAt)
	}
	if err := rows.Err(); err != nil {
		return summary, err
	}
	summary.Scope = "durable-audit-ledger"
	summary.PhysicalReclamation = false
	return summary, tx.Commit()
}
