//go:build linux || darwin

package dbbackup

import "golang.org/x/sys/unix"

func freeSpace(dir string) (free uint64, known bool, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false, err
	}
	return st.Bavail * uint64(st.Bsize), true, nil // #nosec G115 -- block sizes are positive.
}
