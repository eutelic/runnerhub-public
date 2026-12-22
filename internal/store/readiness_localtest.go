//go:build localtest

package store

import "context"

// ProbeReadWrite always passes: the in-memory store has no database to lose.
func (s *SQLite) ProbeReadWrite(context.Context) error { return nil }
