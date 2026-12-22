//go:build !linux && !darwin

package dbbackup

func freeSpace(string) (free uint64, known bool, err error) { return 0, false, nil }
