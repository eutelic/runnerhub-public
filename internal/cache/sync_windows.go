//go:build windows

package cache

// syncDir is a no-op: Windows cannot fsync directory handles.
func syncDir(string) error { return nil }
