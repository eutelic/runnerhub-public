package api

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// workerHistoryPage is deliberately separate from the live worker snapshot API.
// SQLite filters and pages within the database. Other stores fall back to an
// in-memory pass; either way, only the requested window reaches the browser.
type workerHistoryPage struct {
	Items   []core.Worker `json:"items"`
	Total   int           `json:"total"`
	Limit   int           `json:"limit"`
	Offset  int           `json:"offset"`
	HasMore bool          `json:"hasMore"`
	// RetentionDays is the age at which finished records are deleted, if set.
	RetentionDays int `json:"retentionDays,omitempty"`
	// RetentionHeldBack is set while nothing is deleted, because the control
	// plane has not run for long enough without a break or a clock change.
	RetentionHeldBack bool `json:"retentionHeldBack,omitempty"`
}

type historyFilter struct {
	Repository string
	Pool       string
	Host       string
	State      string
	JobID      string
	Search     string
	Limit      int
	Offset     int
	From       string
	To         string
}

func (s *Service) workerHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 25
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 100 {
			problem(w, 400, errInvalidHistoryParameter("limit must be between 1 and 100"))
			return
		}
		limit = value
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 || value > 100000 {
			problem(w, 400, errInvalidHistoryParameter("offset must be between 0 and 100000"))
			return
		}
		offset = value
	}
	from := strings.TrimSpace(q.Get("from"))
	to := strings.TrimSpace(q.Get("to"))
	for _, date := range []string{from, to} {
		if date == "" {
			continue
		}
		parsed, err := time.Parse("2006-01-02", date)
		if err != nil || parsed.Format("2006-01-02") != date {
			problem(w, 400, errInvalidHistoryParameter("history from/to must be YYYY-MM-DD UTC dates"))
			return
		}
	}
	if from != "" && to != "" && from > to {
		problem(w, 400, errInvalidHistoryParameter("history from date must not be after to date"))
		return
	}
	query := store.WorkerHistoryQuery{
		From: from, To: to,
		Repository: q.Get("repository"), Pool: q.Get("pool"),
		Host: q.Get("host"), State: q.Get("state"),
		JobID: strings.TrimSpace(q.Get("jobId")), Search: q.Get("search"), Limit: limit, Offset: offset,
	}
	var page workerHistoryPage
	if indexed, ok := s.Store.(store.WorkerHistoryQuerier); ok {
		result, err := indexed.QueryWorkerHistory(r.Context(), query)
		if err != nil {
			problem(w, 500, err)
			return
		}
		page = workerHistoryPage{Items: result.Items, Total: result.Total,
			Limit: result.Limit, Offset: result.Offset, HasMore: result.HasMore}
	} else {
		workers, err := s.Store.ListWorkers(r.Context())
		if err != nil {
			problem(w, 500, err)
			return
		}
		page = filterHistory(workers, historyFilter{
			Repository: query.Repository, Pool: query.Pool, Host: query.Host,
			State: query.State, JobID: query.JobID, Search: query.Search, From: query.From, To: query.To, Limit: query.Limit, Offset: query.Offset,
		})
	}
	principal := auth.PrincipalFrom(r.Context())
	if principal.MCP || r.URL.Query().Get("excludeDiagnostics") == "true" {
		for i := range page.Items {
			clearMCPWorkerDetails(&page.Items[i])
		}
	} else if principal.Role == auth.RoleScaler {
		for i := range page.Items {
			page.Items[i].ProviderDiagnostics = ""
		}
	}
	if s.HistoryRetention > 0 {
		page.RetentionDays = int(s.HistoryRetention / (24 * time.Hour))
		listened, err := store.ListenedFor(r.Context(), s.Store, time.Now())
		page.RetentionHeldBack = err != nil || listened < store.HistoryListening
	}
	writeJSON(w, 200, page)
}

type historyParameterError string

func (e historyParameterError) Error() string      { return string(e) }
func errInvalidHistoryParameter(text string) error { return historyParameterError(text) }

func filterHistory(workers []core.Worker, filter historyFilter) workerHistoryPage {
	selected := make([]core.Worker, 0)
	contains := func(s, v string) bool {
		return strings.Contains(strings.ToLower(s), strings.ToLower(strings.TrimSpace(v)))
	}
	for _, wk := range workers {
		repository := wk.Repository
		if repository == "" && wk.Scope.Owner != "" && wk.Scope.Repository != "" {
			repository = wk.Scope.Owner + "/" + wk.Scope.Repository
		}
		if filter.Repository != "" && !strings.EqualFold(repository, strings.TrimSpace(filter.Repository)) {
			continue
		}
		if filter.Pool != "" && wk.PoolID != strings.TrimSpace(filter.Pool) {
			continue
		}
		if filter.JobID != "" && wk.JobID != filter.JobID && wk.GitHubJobID != filter.JobID {
			continue
		}
		if filter.Host != "" && wk.HostID != strings.TrimSpace(filter.Host) {
			continue
		}
		at := wk.UpdatedAt
		if at.IsZero() {
			at = wk.CreatedAt
		}
		if !historyDateMatches(at, filter.From, filter.To) {
			continue
		}
		if filter.State != "" && !workerMatchesHistoryState(wk, filter.State) {
			continue
		}
		if filter.Search != "" && !(contains(repository, filter.Search) ||
			contains(wk.JobName, filter.Search) || contains(wk.FailureReason, filter.Search) ||
			contains(wk.ID, filter.Search) || contains(wk.RunnerName, filter.Search) ||
			contains(wk.JobID, filter.Search) || contains(wk.GitHubJobID, filter.Search) ||
			(wk.WorkflowRunID > 0 && contains(strconv.FormatInt(wk.WorkflowRunID, 10), filter.Search))) {
			continue
		}
		selected = append(selected, wk)
	}
	sort.SliceStable(selected, func(i, j int) bool {
		a, b := selected[i].UpdatedAt, selected[j].UpdatedAt
		if a.IsZero() {
			a = selected[i].CreatedAt
		}
		if b.IsZero() {
			b = selected[j].CreatedAt
		}
		if a.Equal(b) {
			return selected[i].ID > selected[j].ID
		}
		return a.After(b)
	})
	// The endpoint guarantees a stable, non-nil array even at the end.
	page := workerHistoryPage{Items: []core.Worker{}, Total: len(selected), Limit: filter.Limit, Offset: filter.Offset}
	if filter.Offset >= len(selected) {
		return page
	}
	end := filter.Offset + filter.Limit
	if end > len(selected) {
		end = len(selected)
	}
	page.Items = selected[filter.Offset:end]
	page.HasMore = end < len(selected)
	return page
}

func historyDateMatches(at time.Time, from, to string) bool {
	if from == "" && to == "" {
		return true
	}
	if at.IsZero() {
		return false
	}
	day := at.UTC().Format("2006-01-02")
	return (from == "" || day >= from) && (to == "" || day <= to)
}

func workerMatchesHistoryState(wk core.Worker, requested string) bool {
	requested = strings.ToLower(strings.TrimSpace(requested))
	state := strings.ToLower(string(wk.State))
	result := strings.ToLower(strings.TrimSpace(wk.JobResult))
	if requested == state || requested == result {
		return true
	}
	switch requested {
	case "failed":
		return result == "failure" || (wk.FailureReason != "" && result == "")
	case "succeeded":
		return result == "success"
	case "completed":
		return result == "success" || result == "succeeded"
	case "canceled":
		return result == "cancelled"
	}
	return false
}
