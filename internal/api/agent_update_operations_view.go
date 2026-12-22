package api

import (
	"context"
	"errors"
	"sort"

	"github.com/eutelic/runnerhub/internal/store"
)

// operationKindAgentUpdate labels host agent updates in the shared operation
// listing. Agent updates keep their own durable lease (the single source of
// truth, with compare-and-swap transitions); this view only projects it.
const operationKindAgentUpdate = "agent-update"

// agentUpdateOperationState maps a lease state onto the operation vocabulary
// used by the operations page, keeping rollback and operator review explicit.
func agentUpdateOperationState(leaseState string) string {
	switch leaseState {
	case "draining":
		return "waiting"
	case "dispatching", "replacing", "recovering":
		return "working"
	case "succeeded":
		return "succeeded"
	case "rolled-back":
		return "rolled-back"
	case "aborted-before-swap":
		return "cancelled"
	case "review":
		return "blocked"
	}
	return "unknown"
}

func agentUpdateLeaseTerminal(leaseState string) bool {
	switch leaseState {
	case "succeeded", "rolled-back", "aborted-before-swap":
		return true
	}
	return false
}

func agentUpdateOperationDetail(l store.AgentUpdateLease) string {
	detail := "Agent update of host " + l.HostID
	if l.PreviousRevision != "" {
		detail += " from " + shortRevision(l.PreviousRevision)
	}
	detail += " to " + shortRevision(l.TargetRevision) + "; update lease state " + l.State + "."
	switch l.State {
	case "review":
		detail += " An administrator must review the host before another update can start."
	case "unknown":
		detail += " The outcome could not be verified; check the host before retrying."
	}
	return detail
}

// agentUpdateOperation projects a lease onto an operation record. Only the
// recorded lease timestamps are used: every lease starts draining at
// StartedAt, and its current state was recorded at UpdatedAt. Intermediate
// transitions are not stored on the lease, so none are reported.
func agentUpdateOperation(l store.AgentUpdateLease) store.Operation {
	state := agentUpdateOperationState(l.State)
	op := store.Operation{
		ID: l.OperationID, Kind: operationKindAgentUpdate, Target: l.HostID, Actor: l.Actor,
		State: state, Step: l.Step, Detail: agentUpdateOperationDetail(l), HostID: l.HostID,
		StartedAt: l.StartedAt, UpdatedAt: l.UpdatedAt, LastProgressAt: l.UpdatedAt,
		Events: []store.OperationEvent{{State: "waiting", Step: "waiting-for-workers", At: l.StartedAt}},
	}
	if !l.UpdatedAt.Equal(l.StartedAt) || l.State != "draining" || l.Step != "waiting-for-workers" {
		op.Events = append(op.Events, store.OperationEvent{State: state, Step: l.Step, At: l.UpdatedAt})
	}
	if agentUpdateLeaseTerminal(l.State) {
		ended := l.UpdatedAt
		op.EndedAt = &ended
	}
	return op
}

func (s *Service) agentUpdateOperations(ctx context.Context, limit int) ([]store.Operation, error) {
	lister, ok := s.Store.(store.AgentUpdateLeaseLister)
	if !ok {
		return nil, nil
	}
	leases, err := lister.ListAgentUpdateLeases(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]store.Operation, 0, len(leases))
	for _, l := range leases {
		out = append(out, agentUpdateOperation(l))
	}
	return out, nil
}

// findAgentUpdateOperation looks up a projected agent update by its exact
// operation ID, independent of how many other hosts have newer leases.
func (s *Service) findAgentUpdateOperation(ctx context.Context, id string) (store.Operation, bool, error) {
	lister, ok := s.Store.(store.AgentUpdateLeaseLister)
	if !ok || id == "" {
		return store.Operation{}, false, nil
	}
	l, err := lister.GetAgentUpdateLeaseByOperation(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Operation{}, false, nil
	}
	if err != nil {
		return store.Operation{}, false, err
	}
	return agentUpdateOperation(l), true, nil
}

// mergeOperations combines tracked operations and agent update projections,
// most recently updated first, bounded by the same limit as the store.
func mergeOperations(tracked, updates []store.Operation, limit int) []store.Operation {
	if limit < 1 || limit > 100 {
		limit = 25
	}
	all := make([]store.Operation, 0, len(tracked)+len(updates))
	all = append(all, tracked...)
	all = append(all, updates...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].UpdatedAt.After(all[j].UpdatedAt) })
	if len(all) > limit {
		all = all[:limit]
	}
	return all
}
