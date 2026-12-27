package core

import (
	"slices"
	"strings"
)

// Machine fingerprint sources. Agents only report a source when the value is
// read from a location that identifies the physical (or virtual) machine and
// not merely the agent's own container.
const (
	MachineFingerprintMachineID      = "machine-id"
	MachineFingerprintDMIProductUUID = "dmi-product-uuid"
	// MaxMachineFingerprints bounds agent-supplied evidence per host.
	MaxMachineFingerprints = 4
)

// MachineFingerprint is a one-way, RunnerHub-namespaced digest of a machine
// identifier. The raw identifier never leaves the agent host. Two agent
// identities that report the same Source and Hash very likely run on the same
// machine; RunnerHub uses this only to warn operators, never to change
// placement on its own.
type MachineFingerprint struct {
	Source string `json:"source"`
	Hash   string `json:"hash"`
}

// Valid reports whether f has a known source and a SHA-256-sized lowercase
// hex digest.
func (f MachineFingerprint) Valid() bool {
	if f.Source != MachineFingerprintMachineID && f.Source != MachineFingerprintDMIProductUUID {
		return false
	}
	return validDigest(f.Hash)
}

func validDigest(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// SanitizeMachineFingerprints keeps at most one hash per known source, in
// first-seen source order. Malformed entries are dropped, exact duplicates
// collapse, and a source reported with two different hashes is ambiguous and
// dropped entirely so an agent cannot claim several machines at once.
func SanitizeMachineFingerprints(in []MachineFingerprint) []MachineFingerprint {
	bySource := map[string]string{}
	conflicted := map[string]bool{}
	var order []string
	for _, f := range in {
		f = MachineFingerprint{Source: strings.TrimSpace(f.Source), Hash: strings.ToLower(strings.TrimSpace(f.Hash))}
		if !f.Valid() {
			continue
		}
		prior, seen := bySource[f.Source]
		if !seen {
			bySource[f.Source] = f.Hash
			order = append(order, f.Source)
		} else if prior != f.Hash {
			conflicted[f.Source] = true
		}
	}
	var out []MachineFingerprint
	for _, source := range order {
		if conflicted[source] || len(out) == MaxMachineFingerprints {
			continue
		}
		out = append(out, MachineFingerprint{Source: source, Hash: bySource[source]})
	}
	return out
}

// ComparableMachines reports whether a and b share a source, so that SameMachine
// can tell them apart.
func ComparableMachines(a, b []MachineFingerprint) bool {
	return slices.ContainsFunc(a, func(f MachineFingerprint) bool {
		return slices.ContainsFunc(b, func(g MachineFingerprint) bool { return f.Source == g.Source })
	})
}

// SameMachine reports whether a and b share at least one fingerprint and no
// source they both report disagrees. A cloned OS image can share
// /etc/machine-id across VMs whose DMI UUIDs differ; that contradiction means
// different machines.
func SameMachine(a, b []MachineFingerprint) bool {
	bySource := map[string]string{}
	for _, f := range a {
		bySource[f.Source] = f.Hash
	}
	shared := false
	for _, f := range b {
		hash, ok := bySource[f.Source]
		if !ok {
			continue
		}
		if hash != f.Hash {
			return false
		}
		shared = true
	}
	return shared
}

// SharedMachineID returns the source of a fingerprint that a and b have in
// common, even if another source disagrees, or "". An agent in a container can
// have the hardware ID of its host but a machine ID of its own. Use it where
// taking two machines for one does less harm than the reverse.
func SharedMachineID(a, b []MachineFingerprint) string {
	for _, f := range a {
		if slices.Contains(b, f) {
			return f.Source
		}
	}
	return ""
}
