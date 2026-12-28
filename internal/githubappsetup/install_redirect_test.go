package githubappsetup

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinishedSetupSendsBrowserToGitHubToChooseRepositories(t *testing.T) {
	for name, slug := range map[string]struct{ in, escaped string }{
		"normal":  {"runnerhub-abc123", "runnerhub-abc123"},
		"hostile": {`x/../../evil?a="><script>#`, "x%2F..%2F..%2Fevil%3Fa=%22%3E%3Cscript%3E%23"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			m, err := New(Config{
				Dir: filepath.Join(root, "app"), PublicURL: "https://runnerhub.example.test",
				Authorize: func(string) bool { return true }, OwnerFile: filepath.Join(root, "auth", "github-owner"),
			})
			if err != nil {
				t.Fatal(err)
			}
			creds := Credentials{AppID: 1, Slug: slug.in, ClientID: "id", ClientSecret: "s3cret", Owner: "my-org", PrivateKey: []byte(testPEM)}
			rec := httptest.NewRecorder()
			m.finishSetup(rec, creds, pendingSetup{org: "my-org"})
			body := rec.Body.String()
			if rec.Code != 200 || !strings.Contains(body, `<a id="continue" href="https://github.com/apps/`+slug.escaped+`/installations/new">`) {
				t.Fatalf("no install link: %d %s", rec.Code, body)
			}
			if !strings.Contains(body, `location.href=document.getElementById('continue').href`) || strings.Count(body, "<script>") != 1 {
				t.Fatalf("automatic redirect missing or page injectable: %s", body)
			}
			// The claim must reach the browser before it leaves for GitHub.
			if c := claimCookie(rec); c == nil || c.Value == "" || !c.HttpOnly || !c.Secure || strings.Contains(body, c.Value) {
				t.Fatalf("claim cookie missing, weak or shown: %+v", c)
			}
		})
	}
}

func TestManifestKeepsSetupURL(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	manifest := m.Manifest("RunnerHub test", false)
	if manifest["setup_url"] != "https://runnerhub.example.test/auth/github/setup" || manifest["setup_on_update"] != true {
		t.Fatalf("setup URL lost: %v", manifest)
	}
	// GitHub ignores the Setup URL when OAuth is requested during install.
	if _, set := manifest["request_oauth_on_install"]; set {
		t.Fatal("request_oauth_on_install disables the Setup URL")
	}
}

// GitHub refuses a manifest whose webhook URL names localhost, the address of a
// default installation, even when the webhook is inactive.
func TestManifestHasNoWebhook(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	if hook, set := m.Manifest("RunnerHub test", false)["hook_attributes"]; set {
		t.Fatalf("manifest configures a webhook: %v", hook)
	}
}
