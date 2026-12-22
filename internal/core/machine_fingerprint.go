package core

import "strings"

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
	if len(f.Hash) != 64 {
		return false
	}
	for _, c := range f.Hash {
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
