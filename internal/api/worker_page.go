package api

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const maxWorkerPage = 1000

// workerPage selects one page of GET /api/v1/workers. Paging is opt-in: a zero
// limit means the complete list, which clients from before paging expect.
type workerPage struct {
	limit int
	after string
}

func parseWorkerPage(q url.Values) (workerPage, error) {
	page := workerPage{after: q.Get("after")}
	if !q.Has("limit") {
		if q.Has("after") {
			return workerPage{}, errors.New("after requires limit")
		}
		return page, nil
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit < 1 || limit > maxWorkerPage {
		return workerPage{}, fmt.Errorf("limit must be between 1 and %d", maxWorkerPage)
	}
	page.limit = limit
	return page, nil
}

// readWorkers returns the workers a request asks for, and a status for its
// error. A page comes with one extra worker if more follow.
func (s *Service) readWorkers(r *http.Request, page workerPage) ([]core.Worker, int, error) {
	ctx, q := r.Context(), r.URL.Query()
	pool := q.Get("pool")
	var workers []core.Worker
	var err error
	if q.Get("excludeDeleted") == "true" {
		workers, err = s.listNonDeletedWorkers(ctx)
	} else if name := q.Get("window"); name != "" {
		_, window, windowErr := parseCIEfficiencyWindow(name)
		if windowErr != nil {
			return nil, http.StatusBadRequest, windowErr
		}
		workers, err = s.listWorkersForReport(ctx, time.Now().Add(-window))
	} else if paged, ok := s.Store.(store.WorkerPageReader); ok && page.limit > 0 {
		workers, err = paged.ListWorkersPage(ctx, pool, page.after, page.limit+1)
	} else {
		workers, err = s.Store.ListWorkers(ctx)
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if pool != "" {
		workers = slices.DeleteFunc(workers, func(worker core.Worker) bool { return worker.PoolID != pool })
	}
	if page.limit > 0 {
		workers = slices.DeleteFunc(workers, func(worker core.Worker) bool { return worker.ID <= page.after })
		slices.SortFunc(workers, func(a, b core.Worker) int { return cmp.Compare(a.ID, b.ID) })
		workers = workers[:min(len(workers), page.limit+1)]
	}
	return workers, http.StatusOK, nil
}

func nextWorkerPage(q url.Values, after string) string {
	q.Set("after", after)
	return "</api/v1/workers?" + q.Encode() + `>; rel="next"`
}
