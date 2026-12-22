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
	DefaultRetentionPruneBatchSize = 5000
)

// RetentionOptions configures bounded retention for audit_events and
// provider_delete_results. Zero values fall back to conservative defaults;
// negative values disable the corresponding pruning rule.
type RetentionOptions struct {
	AuditRetention        time.Duration
	AuditMaxRows          int
	DeleteResultRetention time.Duration
	DeleteResultMaxRows   int
	BatchSize             int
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
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultRetentionPruneBatchSize
	}
	return o
}

// RetentionPruneResult reports rows removed by a retention sweep.
type RetentionPruneResult struct {
	AuditEventsDeleted           int64
	ProviderDeleteResultsDeleted int64
}

// RetentionPruner is an optional Store capability that bounds durable audit and
// delete-deduplication tables by age and row count.
type RetentionPruner interface {
	PruneRetention(context.Context, time.Time, RetentionOptions) (RetentionPruneResult, error)
}
