//go:build localtest

package store

import (
	"context"
	"time"
)

func (s *SQLite) NoteListening(_ context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listening = s.listening.Note(now)
	return nil
}

func (s *SQLite) ListeningSince(_ context.Context, now time.Time) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listening.SinceAt(now), nil
}
