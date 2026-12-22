package web

import (
	"os/exec"
	"strings"
	"testing"
)

func TestOnboardingPreflightUIAndJavaScript(t *testing.T) {
	index, err := content.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	app, err := dashboardSource(content)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`id="guided-onboarding-preflight"`,
		`id="preflight-yaml-preview"`,
		`id="copy-preflight-yaml"`,
		`id="run-onboarding-preflight"`,
		`id="apply-preflight-pool"`,
		`id="onboarding-preflight-results"`,
		`id="smoke-job-success"`,
	} {
		if !strings.Contains(string(index), want) {
			t.Fatalf("guided onboarding preflight UI missing %q", want)
		}
	}
	if !strings.Contains(string(app), "/api/v1/onboarding/preflight") {
		t.Fatal("dashboard bundle missing onboarding preflight endpoint integration")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	command := exec.Command(node, "--test", "onboarding-preflight.test.cjs")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("onboarding preflight JavaScript tests failed: %s: %v", string(output), err)
	}
}
