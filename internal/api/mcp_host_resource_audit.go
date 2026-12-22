package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type mcpHostResourceAuditView struct {
	HostID     string                  `json:"hostId"`
	HostName   string                  `json:"hostName"`
	Provider   string                  `json:"provider"`
	State      core.HostState          `json:"state"`
	LastSeenAt time.Time               `json:"lastSeenAt,omitzero"`
	Audit      *core.HostResourceAudit `json:"audit,omitempty"`
	Verdict    string                  `json:"verdict"`
	Reason     string                  `json:"reason"`
}

func (s *Service) mcpHostResourceAudit(w http.ResponseWriter, r *http.Request) {
	selector := strings.TrimSpace(r.URL.Query().Get("host"))
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("could not read host resource audits"))
		return
	}
	hosts = selectAuditHosts(hosts, selector)
	if selector != "" && len(hosts) == 0 {
		problem(w, http.StatusNotFound, errors.New("host not found"))
		return
	}
	now := time.Now().UTC()
	result := make([]mcpHostResourceAuditView, 0, len(hosts))
	for _, host := range hosts {
		verdict, reason := host.ResourceAuditVerdict(now)
		result = append(result, mcpHostResourceAuditView{
			HostID: host.ID, HostName: host.Name, Provider: host.Provider,
			State: host.State, LastSeenAt: host.LastSeenAt, Audit: host.ResourceAudit,
			Verdict: verdict, Reason: reason,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		ObservedAt time.Time                  `json:"observedAt"`
		Hosts      []mcpHostResourceAuditView `json:"hosts"`
	}{ObservedAt: now, Hosts: result})
}

func selectAuditHosts(hosts []core.Host, selector string) []core.Host {
	if selector != "" {
		for _, host := range hosts {
			if host.ID == selector {
				return []core.Host{host}
			}
		}
	}
	return slices.DeleteFunc(hosts, func(host core.Host) bool {
		return host.State == core.HostArchived || (selector != "" && !strings.EqualFold(host.Name, selector))
	})
}
