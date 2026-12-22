//go:build !windows

package docker

import (
	"fmt"
	"os"
	"syscall"
)

// fileInode returns the inode number of info's file.
func fileInode(info os.FileInfo) (uint64, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("inode unavailable for %s", info.Name())
	}
	return uint64(st.Ino), nil
}
