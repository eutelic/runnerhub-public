package store

import (
	"context"
	"time"
)

const (
	DefaultAuditRetention          = 90 * 24 * time.Hour
	DefaultAuditMaxRows            = 100000
	DefaultDeleteResultRetention   = 90 * 24 * time.Hour
	DefaultDeleteResultMaxRows     = 100000
	DefaultJobDiagnosticsRetention = 14 * 24 * time.Hour
	DefaultJobDiagnosticsMaxRows   = 500
	DefaultRetentionPruneBatchSize = 5000
)

// RetentionOptions configures bounded retention for audit_events,
// provider_delete_results and the job diagnostics on worker records. Zero values fall back to conservative defaults;
// negative values disable the corresponding pruning rule.
type RetentionOptions struct {
	AuditRetention        time.Duration
	AuditMaxRows          int
	DeleteResultRetention time.Duration
	DeleteResultMaxRows   int
	// Pruning job diagnostics clears them and keeps the worker record.
	JobDiagnosticsRetention time.Duration
	JobDiagnosticsMaxRows   int
	BatchSize               int
	// HistoryRetention deletes finished workers, operations, alerts and CI
	// records of that age. Unlike the rules above, zero turns it off.
	HistoryRetention time.Duration
	HistoryCursor    HistoryCursor
	HistoryMaxRows   int
}

func (o RetentionOptions) withDefaults() RetentionOptions {
	if o.AuditRetention == 0 {
		o.AuditRetention = DefaultAuditRetention
	}
	if o.AuditMaxRows == 0 {
		o.AuditMaxRows = DefaultAuditMaxRows
	}
	if o.DeleteResultRetention == 0 {
		o.DeleteResultRetention = DefaultDeleteResultRetention
	}
	if o.DeleteResultMaxRows == 0 {
		o.DeleteResultMaxRows = DefaultDeleteResultMaxRows
	}
	if o.JobDiagnosticsRetention == 0 {
		o.JobDiagnosticsRetention = DefaultJobDiagnosticsRetention
	}
	if o.JobDiagnosticsMaxRows == 0 {
		o.JobDiagnosticsMaxRows = DefaultJobDiagnosticsMaxRows
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultRetentionPruneBatchSize
	}
	return o
}

// RetentionPruneResult reports rows removed by a retention sweep.
type RetentionPruneResult struct {
	AuditEventsDeleted           int64
	ProviderDeleteResultsDeleted int64
	JobDiagnosticsCleared        int64
	History                      HistoryPruneResult
}

// RetentionPruner is an optional Store capability that bounds durable audit and
// delete-deduplication tables by age and row count.
type RetentionPruner interface {
	PruneRetention(context.Context, time.Time, RetentionOptions) (RetentionPruneResult, error)
}
