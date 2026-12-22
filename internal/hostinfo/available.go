package hostinfo

import (
	"os"
	"runtime"

	"github.com/eutelic/runnerhub/internal/core"
)

// AvailableCapacity is a live admission preflight, distinct from the stable
// host capacity used for scheduling. RAM already used by the OS is not free
// for an uncontainerized Android emulator, even if MemTotal is large.
func AvailableCapacity(path string) core.Resources {
	if runtime.GOOS != "linux" {
		return Capacity(path)
	}
	// Never fall back to total RAM when the live reading fails.
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return capacityWithMemory(path, 0)
	}
	return capacityWithMemory(path, availableMemoryFromMeminfo(string(data)))
}

func availableMemoryFromMeminfo(value string) int64 {
	available := meminfoBytes(value, "MemAvailable:")
	if available > meminfoBytes(value, "MemTotal:") {
		return 0
	}
	return available
}
