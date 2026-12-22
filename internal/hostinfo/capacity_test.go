package hostinfo

import "testing"

func TestAvailableDiskBytes(t *testing.T) {
	const header = "Filesystem 1024-blocks Used Available Capacity Mounted on\n"
	for _, test := range []struct {
		row  string
		want int64
	}{
		{"", 0},
		{"/dev/root 100 60 40 60% /", 40 * 1024},
		{"file system 100 60 40 60% /Volumes/Runner 2026 Data", 40 * 1024},
		{"/dev/root 100 60 60% /", 0},
		{"file system 100 60 60% /", 0},
		{"/dev/root 100 60 40 60% /mount 10 8 2 80% data", 0},
		{"/dev/root 100 101 -1 101% /", 0},
		{"/dev/root 100 60 unknown 60% /", 0},
		{"/dev/root 9007199254740992 0 9007199254740992 0% /", 0},
	} {
		if got := availableDiskBytes(header + test.row + "\n"); got != test.want {
			t.Errorf("disk for %q = %d, want %d", test.row, got, test.want)
		}
	}
}
