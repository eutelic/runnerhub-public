package hostinfo

import "testing"

func TestAvailableMemoryParsingFailsClosed(t *testing.T) {
	tests := []struct {
		input string
		want  int64
	}{
		{"MemTotal: 33000000 kB\nMemAvailable: 12000000 kB\n", 12000000 * 1024},
		{"MemTotal: 33000000 kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: unknown kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: -1 kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 0 kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 65 kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 32 kB\nMemAvailable: 0 kB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 32 MB\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 32\n", 0},
		{"MemTotal: 64 kB\nMemAvailable: 9007199254740992 kB\n", 0},
		{"MemAvailable: 64 kB\nMemTotal: 64 kB\n", 64 * 1024},
	}
	for _, test := range tests {
		if got := availableMemoryFromMeminfo(test.input); got != test.want {
			t.Errorf("memory for %q=%d want %d", test.input, got, test.want)
		}
	}
}

func TestMemorySnapshot(t *testing.T) {
	const available = "MemAvailable: 8 kB\n"
	for _, test := range []struct {
		input       string
		total, free int64
	}{
		{"", 0, 0},
		{available, 0, 0},
		{"MemTotal: 16 kB\n" + available, 16384, 8192},
		{"MemTotal: 16 kB\nMemAvailable: unknown kB\n", 16384, 0},
		{"MemTotal: 16 kB\nMemTotal: 4 kB\n" + available, 0, 0},
		{"MemTotal: -1 kB\n" + available, 0, 0},
		{"MemTotal: 9007199254740992 kB\n" + available, 0, 0},
		{"MemTotal: 9007199254740991 kB\n" + available, 9223372036854774784, 8192},
	} {
		if got := meminfoBytes(test.input, "MemTotal:"); got != test.total {
			t.Errorf("total for %q = %d, want %d", test.input, got, test.total)
		}
		if got := availableMemoryFromMeminfo(test.input); got != test.free {
			t.Errorf("available for %q = %d, want %d", test.input, got, test.free)
		}
	}
}
