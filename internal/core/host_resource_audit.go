package core

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	HostResourceAuditSampleLimit = 20
	HostResourceAuditMaxAge      = 10 * time.Minute
	HostResourceAuditClockSkew   = time.Minute

	ResourceAuditClean       = "clean"
	ResourceAuditLeaks       = "leaks suspected"
	ResourceAuditUnavailable = "stale or unavailable"

	AuditCheckDocker     = "Docker daemon"
	AuditCheckVolumes    = "dangling volumes"
	AuditCheckContainers = "RunnerHub containers and DinD sidecars"
	AuditCheckNetworks   = "RunnerHub networks"
)

// HostResourceAudit is a bounded snapshot of the physical Docker daemon.
type HostResourceAudit struct {
	CollectedAt        time.Time              `json:"collectedAt"`
	DanglingVolumes    AuditDanglingVolumes   `json:"danglingVolumes"`
	StoppedContainers  AuditStoppedContainers `json:"stoppedContainers"`
	EmptyNetworks      AuditResourceNames     `json:"emptyNetworks"`
	OrphanDinDSidecars AuditOrphanDinD        `json:"orphanDindSidecars"`
	// OrphanBudgetContainers are running aggregate budget containers whose
	// runner is gone (#281).
	OrphanBudgetContainers AuditOrphanDinD `json:"orphanBudgetContainers"`
	BuildCacheBytes        *int64          `json:"buildCacheBytes,omitempty"`
	UnavailableChecks      []string        `json:"unavailableChecks,omitempty"`
}

type AuditResourceNames struct {
	Count int      `json:"count"`
	Names []string `json:"names,omitempty"`
}

type AuditDanglingVolumes struct {
	AuditResourceNames
	TotalBytes      *int64    `json:"totalBytes,omitempty"`
	OldestCreatedAt time.Time `json:"oldestCreatedAt,omitzero"`
	NewestCreatedAt time.Time `json:"newestCreatedAt,omitzero"`
}

type AuditStoppedContainers struct {
	Count      int                     `json:"count"`
	Containers []AuditStoppedContainer `json:"containers,omitempty"`
}

type AuditStoppedContainer struct {
	WorkerID   string    `json:"workerId,omitempty"`
	State      string    `json:"state"`
	ExitCode   *int      `json:"exitCode,omitempty"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
}

type AuditOrphanDinD struct {
	Count     int      `json:"count"`
	WorkerIDs []string `json:"workerIds,omitempty"`
}

var resourceAuditNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func ValidResourceAuditName(value string) bool { return resourceAuditNamePattern.MatchString(value) }

func IsAuditStoppedState(state string) bool {
	return state == "exited" || state == "created" || state == "dead"
}

func (a *HostResourceAudit) Valid(now time.Time) bool {
	if a == nil || a.CollectedAt.IsZero() || a.CollectedAt.After(now.Add(HostResourceAuditClockSkew)) {
		return false
	}
	if !validAuditNames(a.DanglingVolumes.Count, a.DanglingVolumes.Names) ||
		!validAuditNames(a.EmptyNetworks.Count, a.EmptyNetworks.Names) ||
		!validAuditNames(a.OrphanDinDSidecars.Count, a.OrphanDinDSidecars.WorkerIDs) ||
		!validAuditNames(a.OrphanBudgetContainers.Count, a.OrphanBudgetContainers.WorkerIDs) ||
		!validAuditCount(a.StoppedContainers.Count, len(a.StoppedContainers.Containers)) {
		return false
	}
	for _, container := range a.StoppedContainers.Containers {
		if !IsAuditStoppedState(container.State) || (container.WorkerID != "" && !ValidResourceAuditName(container.WorkerID)) {
			return false
		}
	}
	allowedChecks := []string{AuditCheckDocker, AuditCheckVolumes, AuditCheckContainers, AuditCheckNetworks}
	if len(a.UnavailableChecks) > len(allowedChecks) {
		return false
	}
	for _, check := range a.UnavailableChecks {
		if !slices.Contains(allowedChecks, check) {
			return false
		}
	}
	return true
}

func validAuditCount(count, samples int) bool {
	return samples <= count && samples <= HostResourceAuditSampleLimit
}

func validAuditNames(count int, names []string) bool {
	if !validAuditCount(count, len(names)) {
		return false
	}
	for _, name := range names {
		if !ValidResourceAuditName(name) {
			return false
		}
	}
	return true
}

func (h Host) ResourceAuditVerdict(now time.Time) (verdict, reason string) {
	a := h.ResourceAudit
	switch {
	case h.Provider != "docker":
		return ResourceAuditUnavailable, "This host does not use the Docker provider."
	case a == nil:
		return ResourceAuditUnavailable, "The host has not reported a Docker resource audit."
	case h.State != HostOnline && h.State != HostDraining:
		return ResourceAuditUnavailable, "The Docker host is not online or draining."
	case h.LastSeenAt.IsZero() || now.Sub(h.LastSeenAt) >= time.Minute:
		return ResourceAuditUnavailable, "The latest host heartbeat is stale."
	case now.Sub(a.CollectedAt) >= HostResourceAuditMaxAge || a.CollectedAt.After(now.Add(HostResourceAuditClockSkew)):
		return ResourceAuditUnavailable, "The audit timestamp is stale or outside the allowed clock skew."
	}

	var findings []string
	for _, item := range []struct {
		count int
		label string
	}{
		{a.DanglingVolumes.Count, "unattributed dangling Docker volume(s)"},
		{a.StoppedContainers.Count, "stopped RunnerHub container(s)"},
		{a.EmptyNetworks.Count, "empty RunnerHub network(s)"},
		{a.OrphanDinDSidecars.Count, "DinD sidecar(s) without a live runner"},
		{a.OrphanBudgetContainers.Count, "budget container(s) without a live runner"},
	} {
		if item.count > 0 {
			findings = append(findings, fmt.Sprintf("%d %s", item.count, item.label))
		}
	}
	var unavailable string
	if len(a.UnavailableChecks) > 0 {
		unavailable = "Checks unavailable for " + strings.Join(a.UnavailableChecks, ", ") + "."
	}
	if len(findings) > 0 {
		return ResourceAuditLeaks, strings.TrimSpace(strings.Join(findings, ", ") + ". " + unavailable)
	}
	if unavailable != "" {
		return ResourceAuditUnavailable, unavailable
	}
	return ResourceAuditClean, "The audit found no dangling volumes, stopped RunnerHub containers, empty RunnerHub networks, orphan DinD sidecars, or orphan budget containers."
}
