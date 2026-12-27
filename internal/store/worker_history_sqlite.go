//go:build !localtest

package store

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"strings"
)

// QueryWorkerHistory applies filters, counts and LIMIT/OFFSET in SQLite. It
// decodes only the requested page instead of materializing the entire ledger.
// A read transaction keeps the count and rows on a consistent snapshot.
func (s *SQLite) QueryWorkerHistory(ctx context.Context, f WorkerHistoryQuery) (WorkerHistoryPage, error) {
	if f.Limit < 1 || f.Limit > 100 || f.Offset < 0 || f.Offset > 100000 {
		return WorkerHistoryPage{}, fmt.Errorf("invalid worker history pagination")
	}
	// SQLite parses a record again for every value unless it is text, and never
	// finds text in a BLOB. Indexes need the plain column.
	const record = `CAST(data AS TEXT)`
	const repository = `LOWER(COALESCE(NULLIF(json_extract(` + record + `,'$.repository'),''),
       CASE WHEN COALESCE(json_extract(` + record + `,'$.scope.owner'),'')<>'' AND
                 COALESCE(json_extract(` + record + `,'$.scope.repository'),'')<>''
            THEN json_extract(` + record + `,'$.scope.owner') || '/' ||
                 json_extract(` + record + `,'$.scope.repository') END, ''))`
	const state = `LOWER(COALESCE(json_extract(` + record + `,'$.state'),''))`
	const result = `LOWER(COALESCE(json_extract(` + record + `,'$.jobResult'),''))`
	const failure = `COALESCE(json_extract(` + record + `,'$.failureReason'),'')`
	// Match the timestamp operators see in the worker UI, not SQLite's
	// unrelated row-write time. date() normalizes RFC3339 offsets to UTC.
	const activityDate = `date(CASE
       WHEN COALESCE(json_extract(data,'$.updatedAt'),'') NOT IN ('','0001-01-01T00:00:00Z')
       THEN json_extract(data,'$.updatedAt')
       ELSE NULLIF(json_extract(data,'$.createdAt'),'') END)`
	conditions := []string{}
	args := []any{}
	if v := strings.ToLower(strings.TrimSpace(f.Repository)); v != "" {
		conditions = append(conditions, repository+"=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Pool); v != "" {
		conditions = append(conditions, "json_extract(data,'$.poolId')=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.JobID); v != "" {
		conditions = append(conditions, "(CAST(json_extract(data,'$.jobId') AS TEXT)=? OR json_extract(data,'$.githubJobId')=?)")
		args = append(args, v, v)
	}
	if v := strings.TrimSpace(f.Host); v != "" {
		conditions = append(conditions, "json_extract(data,'$.hostId')=?")
		args = append(args, v)
	}
	if f.From != "" {
		conditions = append(conditions, activityDate+">=?")
		args = append(args, f.From)
	}
	if f.To != "" {
		conditions = append(conditions, activityDate+"<=?")
		args = append(args, f.To)
	}
	if v := strings.ToLower(strings.TrimSpace(f.State)); v != "" {
		switch v {
		case "failed":
			conditions = append(conditions, "("+state+"='failed' OR "+result+
				" IN ('failure','failed') OR (trim("+failure+")<>'' AND "+result+"=''))")
		case "succeeded":
			conditions = append(conditions, "("+state+"='succeeded' OR "+result+
				" IN ('success','succeeded'))")
		case "completed":
			conditions = append(conditions, "("+state+"='completed' OR "+result+
				" IN ('success','succeeded'))")
		case "canceled":
			conditions = append(conditions, "("+state+"='canceled' OR "+result+
				" IN ('cancelled','canceled'))")
		default:
			conditions = append(conditions, "("+state+"=? OR "+result+"=?)")
			args = append(args, v, v)
		}
	}
	if v := strings.ToLower(strings.TrimSpace(f.Search)); v != "" {
		// Skip records without the text before parsing any.
		for _, word := range recordWords(v) {
			conditions = append(conditions, record+` LIKE ? ESCAPE '\'`)
			args = append(args, "%"+escapeHistoryLike(word)+"%")
		}
		like := "%" + escapeHistoryLike(v) + "%"
		// Treat the search as plain text, not a SQL LIKE pattern. An absent
		// workflowRunId must not cause a search for "0" to match every worker.
		const likeClause = ` LIKE ? ESCAPE '\'`
		parts := []string{
			repository + likeClause,
			`LOWER(COALESCE(json_extract(` + record + `,'$.jobName'),''))` + likeClause,
			`LOWER(COALESCE(json_extract(` + record + `,'$.failureReason'),''))` + likeClause,
			`LOWER(COALESCE(json_extract(` + record + `,'$.id'),''))` + likeClause,
			`LOWER(COALESCE(json_extract(` + record + `,'$.runnerName'),''))` + likeClause,
			`LOWER(CAST(COALESCE(json_extract(` + record + `,'$.jobId'),'') AS TEXT))` + likeClause,
			`COALESCE(json_extract(` + record + `,'$.githubJobId'),'')` + likeClause,
			`(COALESCE(json_extract(` + record + `,'$.workflowRunId'),0)>0 AND
                 CAST(json_extract(` + record + `,'$.workflowRunId') AS TEXT)` + likeClause + `)`,
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
		for range parts {
			args = append(args, like)
		}
	}
	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkerHistoryPage{}, err
	}
	defer tx.Rollback()
	page := WorkerHistoryPage{Items: []core.Worker{}, Limit: f.Limit, Offset: f.Offset}
	query, dataArgs, err := historyPageQuery(ctx, tx, f, where, args, &page)
	if err != nil {
		return WorkerHistoryPage{}, err
	}
	if query == "" {
		return page, tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, query, dataArgs...)
	if err != nil {
		return WorkerHistoryPage{}, err
	}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			rows.Close()
			return WorkerHistoryPage{}, err
		}
		worker, err := decode[core.Worker](data)
		if err != nil {
			rows.Close()
			return WorkerHistoryPage{}, err
		}
		page.Items = append(page.Items, worker)
	}
	rowErr := rows.Err()
	closeErr := rows.Close()
	if rowErr != nil {
		return WorkerHistoryPage{}, rowErr
	}
	if closeErr != nil {
		return WorkerHistoryPage{}, closeErr
	}
	if err := tx.Commit(); err != nil {
		return WorkerHistoryPage{}, err
	}
	page.HasMore = f.Offset+len(page.Items) < page.Total
	return page, nil
}

// historyPageQuery sets the page's total and returns the query for its rows, or
// "" if there are none. A search or state filter cannot use an index, so it
// reads the table only once: finding the matches also counts them.
func historyPageQuery(ctx context.Context, tx *sql.Tx, f WorkerHistoryQuery, where string, args []any, page *WorkerHistoryPage) (string, []any, error) {
	const order = " ORDER BY updated_at DESC, id DESC"
	if f.Search == "" && f.State == "" {
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workers"+where, args...).Scan(&page.Total); err != nil || page.Total <= f.Offset {
			return "", nil, err
		}
		return "SELECT data FROM workers" + where + order + " LIMIT ? OFFSET ?",
			append(append([]any(nil), args...), f.Limit, f.Offset), nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT rowid FROM workers"+where+order, args...)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var ids []any
	for ; rows.Next(); page.Total++ {
		if page.Total < f.Offset || len(ids) == f.Limit {
			continue
		}
		var id int64
		if err := rows.Scan(&id); err != nil {
			return "", nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return "", nil, err
	}
	return "SELECT data FROM workers WHERE rowid IN (?" + strings.Repeat(",?", len(ids)-1) + ")" + order, ids, nil
}

// recordWords returns the parts of a search that appear unchanged in the JSON
// of every matching record. The repository can be put together from two values,
// so a slash separates parts. Go escapes quotes, backslashes, control
// characters, <, > and &: a search with one of those has no such parts.
func recordWords(search string) []string {
	if strings.ContainsFunc(search, func(r rune) bool {
		return r < ' ' || r > '~' || strings.ContainsRune(`"\<>&`, r)
	}) {
		return nil
	}
	return strings.FieldsFunc(search, func(r rune) bool { return r == '/' })
}

func escapeHistoryLike(v string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_")
	return replacer.Replace(v)
}
