//go:build !localtest

package store

import (
	"context"
	"errors"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func (s *SQLite) SetHostPlacementDomain(ctx context.Context, id, domain string) (core.Host, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE hosts SET
        data=json_set(data,'$.placementDomainId',?),updated_at=?
        WHERE id=? AND json_extract(data,'$.state')!='archived'`,
		domain, time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return core.Host{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return core.Host{}, err
	}
	if n == 0 {
		host, err := s.GetHost(ctx, id)
		if err != nil {
			return core.Host{}, err
		}
		if host.State == core.HostArchived {
			return core.Host{}, ErrHostArchived
		}
		return core.Host{}, errors.New("host placement domain update did not change any row")
	}
	return s.GetHost(ctx, id)
}
