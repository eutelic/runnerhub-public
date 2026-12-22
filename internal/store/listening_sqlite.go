//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

var errMalformedListening = errors.New("malformed listening record")

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readListening(ctx context.Context, db queryRower) (core.Listening, error) {
	var raw []byte
	err := db.QueryRowContext(ctx, "SELECT data FROM control_plane_listening WHERE id=1").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Listening{}, nil
	}
	if err != nil {
		return core.Listening{}, err
	}
	record, err := decode[core.Listening](raw)
	if err != nil {
		return core.Listening{}, fmt.Errorf("%w: %w", errMalformedListening, err)
	}
	return record, nil
}

// NoteListening has one caller at a time, so it needs no transaction. It
// overwrites one row and does not grow the database. A malformed record is
// replaced by a new period; until then its readers get an error, so nothing is
// released or timed out.
func (s *SQLite) NoteListening(ctx context.Context, now time.Time) error {
	record, err := readListening(ctx, s.db)
	malformed := errors.Is(err, errMalformedListening)
	if err != nil && !malformed {
		return err
	}
	raw, err := marshal(record.Note(now))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO control_plane_listening(id,data) VALUES(1,?)
 ON CONFLICT(id) DO UPDATE SET data=excluded.data`, raw)
	if err == nil && malformed {
		log.Printf("store: replaced a malformed listening record; listening time counts from now")
	}
	return err
}

func (s *SQLite) ListeningSince(ctx context.Context, now time.Time) (time.Time, error) {
	record, err := readListening(ctx, s.db)
	return record.SinceAt(now), err
}
