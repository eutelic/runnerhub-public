package agent

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/hostinfo"
)

// machineFingerprintNamespace keys every digest to RunnerHub so the value
// cannot be correlated with other products' hashes of the same identifier
// (the same idea as systemd's app-specific machine IDs).
const machineFingerprintNamespace = "runnerhub/placement-fingerprint/v1/"

const (
	hostMachineIDPath  = "etc/machine-id"
	dmiProductUUIDPath = "sys/class/dmi/id/product_uuid"
)

// MachineFingerprintOptions controls which sources are trusted.
//
// /etc/machine-id inside a container belongs to the container image (or is
// absent), not to the host, so it is only read when the agent is not
// containerized or when the operator explicitly bind-mounts the host file
// read-only and names it in MachineIDFile. DMI product_uuid comes from sysfs,
// which is not namespaced, so it identifies the machine from either context;
// it is root-readable only and is skipped silently when unreadable.
type MachineFingerprintOptions struct {
	// MachineIDFile is an absolute path to the host's machine-id (for
	// example a read-only bind mount of /etc/machine-id). Empty means use
	// /etc/machine-id only when not containerized.
	MachineIDFile string
	// Containerized overrides detection; nil detects from the filesystem.
	Containerized *bool
	// Disabled suppresses all fingerprint reporting.
	Disabled bool
}

// MachineFingerprintSourceReport records why each source was used or skipped,
// for one startup log line; it never includes raw identifiers.
type MachineFingerprintSourceReport struct {
	Fingerprints  []core.MachineFingerprint
	Containerized bool
	Notes         []string
}

// CollectMachineFingerprints reads trustworthy machine identifiers from fsys
// (rooted at "/") and returns only their namespaced digests.
func CollectMachineFingerprints(fsys fs.FS, opts MachineFingerprintOptions) MachineFingerprintSourceReport {
	report := MachineFingerprintSourceReport{}
	if opts.Disabled {
		report.Notes = append(report.Notes, "machine fingerprint reporting disabled")
		return report
	}
	report.Containerized = detectContainer(fsys)
	if opts.Containerized != nil {
		report.Containerized = *opts.Containerized
	}
	if f, note := machineIDFingerprint(fsys, opts.MachineIDFile, report.Containerized); f != nil {
		report.Fingerprints = append(report.Fingerprints, *f)
	} else {
		report.Notes = append(report.Notes, note)
	}
	if f, note := dmiFingerprint(fsys); f != nil {
		report.Fingerprints = append(report.Fingerprints, *f)
	} else {
		report.Notes = append(report.Notes, note)
	}
	return report
}

func detectContainer(fsys fs.FS) bool {
	for _, marker := range []string{".dockerenv", "run/.containerenv"} {
		if _, err := fs.Stat(fsys, marker); err == nil {
			return true
		}
	}
	return false
}

func machineIDFingerprint(fsys fs.FS, explicit string, containerized bool) (*core.MachineFingerprint, string) {
	path := hostMachineIDPath
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		path = strings.TrimLeft(explicit, "/")
	} else if containerized {
		return nil, "machine-id skipped: containerized agent without RUNNERHUB_MACHINE_ID_FILE"
	}
	raw, err := fs.ReadFile(fsys, path)
	if err != nil {
		return nil, "machine-id unavailable"
	}
	id := strings.ToLower(strings.TrimSpace(string(raw)))
	if len(id) != 32 || !isHex(id) || strings.Trim(id, "0") == "" {
		return nil, "machine-id malformed or uninitialized"
	}
	return namespacedFingerprint(core.MachineFingerprintMachineID, id), ""
}

// Firmware placeholders shared by many unrelated boards must never be
// treated as evidence of the same machine.
var placeholderDMIUUIDs = map[string]bool{
	"00000000-0000-0000-0000-000000000000": true,
	"ffffffff-ffff-ffff-ffff-ffffffffffff": true,
	"03000200-0400-0500-0006-000700080009": true,
	"00020003-0004-0005-0006-000700080009": true,
}

func dmiFingerprint(fsys fs.FS) (*core.MachineFingerprint, string) {
	raw, err := fs.ReadFile(fsys, dmiProductUUIDPath)
	if err != nil {
		return nil, "dmi product_uuid unreadable (requires root)"
	}
	id := strings.ToLower(strings.TrimSpace(string(raw)))
	if !isUUID(id) || placeholderDMIUUIDs[id] {
		return nil, "dmi product_uuid malformed or a firmware placeholder"
	}
	return namespacedFingerprint(core.MachineFingerprintDMIProductUUID, id), ""
}

func namespacedFingerprint(source, raw string) *core.MachineFingerprint {
	mac := hmac.New(sha256.New, []byte(raw))
	mac.Write([]byte(machineFingerprintNamespace + source))
	return &core.MachineFingerprint{Source: source, Hash: hex.EncodeToString(mac.Sum(nil))}
}

// ReadMachineClock returns nil where the kernel does not tell how long the
// machine was suspended.
func ReadMachineClock(fsys fs.FS) *core.MachineClock {
	raw, err := fs.ReadFile(fsys, "proc/sys/kernel/random/boot_id")
	id := strings.ToLower(strings.TrimSpace(string(raw)))
	suspended, ok := hostinfo.Suspended()
	if err != nil || !isUUID(id) || !ok {
		return nil
	}
	return &core.MachineClock{BootID: namespacedFingerprint("boot-id", id).Hash, SuspendedMillis: suspended.Milliseconds()}
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}

func isUUID(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) != 5 {
		return false
	}
	for i, n := range []int{8, 4, 4, 4, 12} {
		if len(parts[i]) != n || !isHex(parts[i]) {
			return false
		}
	}
	return true
}
