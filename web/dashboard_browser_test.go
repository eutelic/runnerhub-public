package web

import (
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

func TestDashboardBrowserSmoke(t *testing.T) {
	if os.Getenv("RUNNERHUB_BROWSER_TEST") != "1" {
		t.Skip("set RUNNERHUB_BROWSER_TEST=1 with Playwright installed for browser smoke")
	}
	server := httptest.NewServer(Handler())
	defer server.Close()
	command := exec.Command("node", "dashboard-browser.cjs")
	command.Env = append(os.Environ(), "RUNNERHUB_BROWSER_URL="+server.URL)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("dashboard browser smoke: %v\n%s", err, output)
	}
	t.Log(string(output))
}
