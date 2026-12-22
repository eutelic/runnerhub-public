package core

import "testing"

func TestObserveCPUBusyHysteresis(t *testing.T) {
	var h Host
	for i, step := range []struct {
		reading int // -1: missing
		want    bool
	}{{84, false}, {85, true}, {84, true}, {-1, true}, {80, true}, {79, false}, {84, false}, {-1, false}, {100, true}, {0, false}} {
		var reading *int
		if step.reading >= 0 {
			reading = &step.reading
		}
		h.ObserveCPUBusy(reading)
		if h.CPUSaturated != step.want || (h.CPUBusyPercent == nil) != (reading == nil) {
			t.Fatalf("step %d (%d): %+v", i, step.reading, h)
		}
	}
}
