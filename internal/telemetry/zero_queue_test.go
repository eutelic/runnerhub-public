package telemetry

import (
	"testing"
	"time"
)

func TestQueueMetricsIncludeMeasuredZeroAndRejectNegative(t *testing.T) {
	var m Metrics
	m.Queue("p", 0)
	m.Queue("p", -time.Second)
	got := m.PoolSnapshot("p")
	if got.QueueSamples != 1 || got.QueueTotal != 0 {
		t.Fatalf("zero wait sample was dropped, or negative wait was counted: %+v", got)
	}
	global := m.Snapshot()
	if global.QueueSamples != 1 || global.QueueTotal != 0 {
		t.Fatalf("incorrect global zero wait coverage: %+v", global)
	}
}

func TestQueueMetricsDistinguishMissingFromMeasuredZero(t *testing.T) {
	var m Metrics
	// Missing timestamps produce no Queue call. Only the sample count
	// distinguishes an unobserved pool from one with an immediate start.
	m.Queue("immediate", 0)
	m.Queue("mixed", 6*time.Second)
	m.Queue("mixed", 0)
	m.Queue("mixed", -time.Nanosecond)

	for pool, want := range map[string]PoolSnapshot{
		"missing":   {},
		"immediate": {QueueSamples: 1, QueueBuckets: [len(QueueBuckets)]uint64{1}},
		"mixed":     {QueueSamples: 2, QueueTotal: 6 * time.Second, QueueBuckets: [len(QueueBuckets)]uint64{1, 1}},
	} {
		if got := m.PoolSnapshot(pool); got != want {
			t.Errorf("pool %q = %+v, want %+v", pool, got, want)
		}
	}
	if got := m.Snapshot(); got.QueueSamples != 3 || got.QueueTotal != 6*time.Second {
		t.Errorf("global samples=%d total=%v, want 3 and 6s", got.QueueSamples, got.QueueTotal)
	}
}
