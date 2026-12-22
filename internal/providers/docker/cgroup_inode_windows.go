//go:build windows

package docker

import (
	"errors"
	"os"
)

// fileInode is unsupported on Windows, which has no cgroups; aggregate
// resource groups therefore always fail closed there.
func fileInode(os.FileInfo) (uint64, error) {
	return 0, errors.New("cgroup inodes are unsupported on windows")
}
