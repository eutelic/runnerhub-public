package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// hostRecord is the persisted form of core.Host. Machine fingerprints and
// credential generation state are excluded from core.Host's JSON so API
// responses never expose them, but the store must persist them.
type hostRecord struct {
	core.Host
	MachineFingerprints     []core.MachineFingerprint `json:"machineFingerprints,omitempty"`
	WakeVerifiedMachine     []core.MachineFingerprint `json:"wakeVerifiedMachine,omitempty"`
	WakeUnproven            *core.UnprovenWake        `json:"wakeUnproven,omitempty"`
	MachineClock            *core.SeenMachineClock    `json:"machineClock,omitempty"`
	Rejoin                  *core.RejoinCredential    `json:"rejoin,omitempty"`
	TokenGeneration         int64                     `json:"tokenGeneration,omitempty"`
	PreviousTokenGeneration int64                     `json:"previousTokenGeneration,omitempty"`
	PreviousTokenExpiresAt  time.Time                 `json:"previousTokenExpiresAt,omitempty"`
	PreviousTokenExpiry     time.Time                 `json:"previousTokenExpiry,omitzero"`
	TokenExpiresAt          time.Time                 `json:"tokenExpiresAt,omitempty"`
	TokenUsedAt             time.Time                 `json:"tokenUsedAt,omitempty"`
	CredentialsRevokedAt    time.Time                 `json:"credentialsRevokedAt,omitempty"`
}

func (r hostRecord) host() core.Host {
	h := r.Host
	h.MachineFingerprints = r.MachineFingerprints
	h.WakeVerifiedMachine = r.WakeVerifiedMachine
	h.WakeUnproven = r.WakeUnproven
	h.MachineClock = r.MachineClock
	h.Rejoin = r.Rejoin
	h.TokenGeneration = r.TokenGeneration
	h.PreviousTokenGeneration = r.PreviousTokenGeneration
	h.PreviousTokenExpiresAt = r.PreviousTokenExpiresAt
	h.PreviousTokenExpiry = r.PreviousTokenExpiry
	h.TokenExpiresAt = r.TokenExpiresAt
	h.TokenUsedAt = r.TokenUsedAt
	h.CredentialsRevokedAt = r.CredentialsRevokedAt
	return h
}

func encodeHost(h core.Host) ([]byte, error) {
	h.Unavailable = nil // Derived on read.
	return json.Marshal(hostRecord{
		Host:                    h,
		MachineFingerprints:     h.MachineFingerprints,
		WakeVerifiedMachine:     h.WakeVerifiedMachine,
		WakeUnproven:            h.WakeUnproven,
		MachineClock:            h.MachineClock,
		Rejoin:                  h.Rejoin,
		TokenGeneration:         h.TokenGeneration,
		PreviousTokenGeneration: h.PreviousTokenGeneration,
		PreviousTokenExpiresAt:  h.PreviousTokenExpiresAt,
		PreviousTokenExpiry:     h.PreviousTokenExpiry,
		TokenExpiresAt:          h.TokenExpiresAt,
		TokenUsedAt:             h.TokenUsedAt,
		CredentialsRevokedAt:    h.CredentialsRevokedAt,
	})
}

func decodeHostInto(b []byte, h *core.Host) error {
	var r hostRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*h = r.host()
	return nil
}

// PlacementDomainPlan inspects hosts and non-deleted workers as they are
// inside one write transaction and returns hostID -> new placement domain.
// Returning an error rolls the transaction back and is passed through.
type PlacementDomainPlan func(hosts []core.Host, workers []core.Worker) (map[string]string, error)

// PlacementDomainTxUpdater plans and applies placement-domain moves as one
// serialized write: any heartbeat, enrollment or worker reservation either
// committed before (and is seen by the plan) or runs after the move.
type PlacementDomainTxUpdater interface {
	UpdatePlacementDomainsTx(ctx context.Context, plan PlacementDomainPlan) error
}

// HostPlacementDomainSetter changes only a host's placement domain. UpsertHost
// preserves the stored domain so a concurrent heartbeat's read-modify-write
// cannot revert an operator's assignment.
type HostPlacementDomainSetter interface {
	SetHostPlacementDomain(ctx context.Context, id, domain string) (core.Host, error)
	// UpsertHostWithPlacementDomain atomically writes the host including its
	// placement domain (operator PATCH).
	UpsertHostWithPlacementDomain(ctx context.Context, h core.Host) error
}
