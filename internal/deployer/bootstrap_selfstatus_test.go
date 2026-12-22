package deployer

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSelfStatusFile(t *testing.T, root, body string) {
	t.Helper()
	dir := filepath.Join(root, "data")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "self-redeploy-"+defaultTargetID+".json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSelfRedeployActivity(t *testing.T) {
	root := t.TempDir()
	manager := &BootstrapManager{Root: root}
	if _, ok, err := manager.SelfRedeployActivity(); ok || err != nil {
		t.Fatalf("missing status must report no activity, got ok=%v err=%v", ok, err)
	}
	// No bootstrap state.json: a damaged or missing one must not hide the
	// deployer's own status file.
	for _, tc := range []struct {
		result  string
		settled bool
	}{
		{"draining", false}, {"redeploying", false}, {"resuming", false},
		{"recovery_required", false}, {"something_new", false},
		{"success", true}, {"failed", true},
	} {
		writeSelfStatusFile(t, root, `{"target":"runnerhub","result":"`+tc.result+`","detail":"secret-ish"}`)
		got, ok, err := manager.SelfRedeployActivity()
		if err != nil || !ok || got.Result != tc.result || got.Settled() != tc.settled {
			t.Fatalf("%s: got %+v ok=%v err=%v", tc.result, got, ok, err)
		}
	}
	for _, body := range []string{`{`, `{"target":"other","result":"draining"}`, `{"target":"runnerhub"}`} {
		writeSelfStatusFile(t, root, body)
		if _, ok, err := manager.SelfRedeployActivity(); ok || err == nil {
			t.Fatalf("untrusted status %s must error, got ok=%v err=%v", body, ok, err)
		}
	}
}
