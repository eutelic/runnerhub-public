package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSetupLink(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("value"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		change  map[string]string
		args    []string
		problem string
		base    string
	}{
		{name: "release stack defaults", change: map[string]string{"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE": os.DevNull, "RUNNERHUB_GITHUB_CLIENT_SECRET_FILE": os.DevNull}},
		{name: "mounted admin keys", change: map[string]string{"RUNNERHUB_API_KEYS": "", "RUNNERHUB_ADMIN_KEY_FILE": "/unreadable", "RUNNERHUB_SCALESET_KEY_FILE": "/unreadable"}},
		{name: "default port", change: map[string]string{"RUNNERHUB_PUBLIC_URL": "http://localhost:80"}, base: "http://localhost"},
		{name: "arguments", args: []string{"--help"}, problem: "no arguments"},
		{name: "app ID", change: map[string]string{"RUNNERHUB_GITHUB_APP_ID": "1"}, problem: "already configured through RUNNERHUB_GITHUB_APP_ID"},
		{name: "partial app", change: map[string]string{"RUNNERHUB_GITHUB_APP_SLUG": "x"}, problem: "already configured"},
		{name: "key file", change: map[string]string{"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE": secret}, problem: "already configured"},
		{name: "client secret file", change: map[string]string{"RUNNERHUB_GITHUB_CLIENT_SECRET_FILE": secret}, problem: "already configured"},
		{name: "owner that is no account name", change: map[string]string{"RUNNERHUB_GITHUB_OWNER": "me@example.com"}, problem: `RUNNERHUB_GITHUB_OWNER is "me@example.com"`},
		{name: "no app directory", change: map[string]string{"RUNNERHUB_GITHUB_APP_DIR": ""}, problem: "RUNNERHUB_GITHUB_APP_DIR is not set"},
		{name: "no public URL", change: map[string]string{"RUNNERHUB_PUBLIC_URL": " "}, problem: "RUNNERHUB_PUBLIC_URL is not set"},
		{name: "API keys without an admin", change: map[string]string{"RUNNERHUB_API_KEYS": "k:viewer:v", "RUNNERHUB_ADMIN_KEY": "a", "RUNNERHUB_SCALESET_KEY": "s"}, problem: "no admin key"},
		{name: "malformed API keys", change: map[string]string{"RUNNERHUB_API_KEYS": "bare-key"}, problem: "no admin key"},
		{name: "no admin key", change: map[string]string{"RUNNERHUB_API_KEYS": "", "RUNNERHUB_ADMIN_KEY": "k"}, problem: "no admin key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			env := map[string]string{
				"RUNNERHUB_GITHUB_APP_DIR": dir,
				"RUNNERHUB_PUBLIC_URL":     "http://localhost:8080/",
				"RUNNERHUB_API_KEYS":       "k:admin:a",
			}
			for k, v := range tc.change {
				env[k] = v
			}
			link, err := setupLink(tc.args, func(k string) string { return env[k] }, time.Now())
			files, _ := os.ReadDir(dir)
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) || len(files) != 0 {
					t.Fatalf("link=%q err=%v files=%d, want error %q and no files", link, err, len(files), tc.problem)
				}
				return
			}
			if tc.base == "" {
				tc.base = "http://localhost:8080"
			}
			if err != nil || !strings.HasPrefix(link, tc.base+"/setup/github-app#token=") || len(files) != 2 { // the link and the save lock
				t.Fatalf("link=%q err=%v files=%d", link, err, len(files))
			}
		})
	}
}

func TestPlainHTTPWarning(t *testing.T) {
	for link, want := range map[string]bool{
		"http://192.168.1.5:8080/setup/github-app#token=t": true,
		"http://runnerhub.lan/setup/github-app#token=t":    true,
		"http://localhost:8080/setup/github-app#token=t":   false,
		"http://127.0.0.1:8080/setup/github-app#token=t":   false,
		"http://[::1]:8080/setup/github-app#token=t":       false,
		"https://runnerhub.example/setup/github-app#token": false,
	} {
		warning := plainHTTPWarning(link)
		if (warning != "") != want || strings.Contains(warning, "token") {
			t.Errorf("%s: %q", link, warning)
		}
	}
}
