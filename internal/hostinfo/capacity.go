package hostinfo

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

func Capacity(path string) core.Resources {
	return capacityWithMemory(path, memoryBytes())
}

func capacityWithMemory(path string, memory int64) core.Resources {
	return core.Resources{CPUMillis: int64(runtime.NumCPU()) * 1000, MemoryBytes: memory, DiskBytes: diskBytes(path)}
}

func memoryBytes() int64 {
	switch runtime.GOOS {
	case "linux":
		if b, err := os.ReadFile("/proc/meminfo"); err == nil {
			return meminfoBytes(string(b), "MemTotal:")
		}
	case "darwin":
		if b, err := exec.Command("sysctl", "-n", "hw.memsize").Output(); err == nil {
			return parseBytes(strings.TrimSpace(string(b)), 1)
		}
	case "windows":
		cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "[int64](Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory")
		if b, err := cmd.Output(); err == nil {
			return parseBytes(strings.TrimSpace(string(b)), 1)
		}
	}
	return 0
}

func parseBytes(value string, unit int64) int64 {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/unit {
		return 0
	}
	return n * unit
}

func meminfoBytes(data, key string) int64 {
	var result int64
	for line := range strings.SplitSeq(data, "\n") {
		if !strings.HasPrefix(line, key) {
			continue
		}
		fields := strings.Fields(line)
		// A repeated field makes the reading ambiguous.
		if result != 0 || len(fields) != 3 || fields[0] != key || fields[2] != "kB" {
			return 0
		}
		result = parseBytes(fields[1], 1024)
		if result == 0 {
			return 0
		}
	}
	return result
}

func diskBytes(path string) int64 {
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	path = existingParent(path)
	if runtime.GOOS == "windows" {
		escaped := strings.ReplaceAll(path, "'", "''")
		script := "$p=(Get-Item -LiteralPath '" + escaped + "').PSDrive; [int64]$p.Free"
		if b, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output(); err == nil {
			return parseBytes(strings.TrimSpace(string(b)), 1)
		}
		return 0
	}
	b, err := exec.Command("df", "-Pk", path).Output()
	if err != nil {
		return 0
	}
	return availableDiskBytes(string(b))
}

func availableDiskBytes(output string) int64 {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		return 0
	}
	fields := strings.Fields(lines[len(lines)-1])
	// Both the filesystem and mount point may contain spaces. Locate the
	// capacity percentage after the three block counts in df -Pk output.
	var available string
	for i := 4; i < len(fields)-1; i++ {
		if !strings.HasSuffix(fields[i], "%") {
			continue
		}
		if _, err := strconv.ParseUint(strings.TrimSuffix(fields[i], "%"), 10, 64); err != nil {
			continue
		}
		if _, err := strconv.ParseUint(fields[i-3], 10, 64); err != nil {
			continue
		}
		if _, err := strconv.ParseUint(fields[i-2], 10, 64); err != nil {
			continue
		}
		if available != "" {
			return 0
		}
		available = fields[i-1]
	}
	return parseBytes(available, 1024)
}

func existingParent(path string) string {
	p := filepath.Clean(path)
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		next := filepath.Dir(p)
		if next == p {
			return "."
		}
		p = next
	}
}
