//go:build localtest

package store

import "context"

func (s *SQLite) RecordBuild(context.Context, string) error { return nil }
