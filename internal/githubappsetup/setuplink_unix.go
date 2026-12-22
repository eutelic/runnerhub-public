//go:build unix

package githubappsetup

import (
	"io/fs"
	"os"
	"syscall"
)

// openSetupLink never follows a symlink, nor blocks on a FIFO swapped in.
func openSetupLink(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- configured credential directory.
}

func ownedByUs(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(st.Uid) == int64(os.Geteuid())
}

func privateFile(info fs.FileInfo) bool { return info.Mode().Perm()&0o077 == 0 }
