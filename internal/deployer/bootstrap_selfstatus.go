package deployer

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// SelfRedeployActivity is the standalone deployer's last persisted
// self-redeploy state, as RunnerHub sees it through the shared bootstrap
// data directory. It deliberately omits the deployer's detail text, which
// can carry TrueNAS error text or internal URLs.
type SelfRedeployActivity struct {
	Result      string    `json:"result"`
	RequestedAt time.Time `json:"requestedAt"`
}

// Settled reports whether the last self-redeploy reached a state in which
// TrueNAS is known not to be changing RunnerHub: it either succeeded or
// failed before anything was submitted. recovery_required, any in-flight
// step and unknown results are not settled.
func (a SelfRedeployActivity) Settled() bool {
	return a.Result == "success" || a.Result == "failed"
}

// SelfRedeployActivity reads the deployer's persisted self-redeploy status
// for the fixed bootstrap target. It does not depend on the bootstrap
// metadata, so a damaged state.json cannot hide an in-flight redeploy. ok is
// false when no status has been recorded; err reports a status file that
// exists but cannot be trusted.
func (m *BootstrapManager) SelfRedeployActivity() (SelfRedeployActivity, bool, error) {
	path := filepath.Join(m.bootstrapRoot(), "data", "self-redeploy-"+defaultTargetID+".json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return SelfRedeployActivity{}, false, nil
	}
	if err != nil {
		return SelfRedeployActivity{}, false, errors.New("self-redeploy status is unreadable")
	}
	var rec deploymentRecord
	if json.Unmarshal(raw, &rec) != nil || rec.Target != defaultTargetID || rec.Result == "" {
		return SelfRedeployActivity{}, false, errors.New("self-redeploy status is invalid")
	}
	return SelfRedeployActivity{Result: rec.Result, RequestedAt: rec.RequestedAt}, true, nil
}
