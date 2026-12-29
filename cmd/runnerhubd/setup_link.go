package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/githubappsetup"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
)

// runSubcommand runs a command that is not the server and exits. Without one
// it returns, and main starts the server.
func runSubcommand(args []string) {
	if len(args) > 0 && args[0] == "restore" {
		if err := restoreCommand(context.Background(), args[1:], os.Getenv, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "runnerhubd restore: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(args) == 0 || args[0] != "setup-link" {
		return
	}
	link, err := setupLink(args[1:], os.Getenv, time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "runnerhubd setup-link: %v\n", err)
		os.Exit(1)
	}
	if warning := plainHTTPWarning(link); warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}
	fmt.Println(link)
	fmt.Fprintln(os.Stderr, "Open this link within an hour to connect RunnerHub to GitHub. It replaces any earlier link. Keep it private: it lets whoever opens it take over this RunnerHub.")
	os.Exit(0)
}

// setupLink issues a one-time setup link. It reads only settings, never the
// database or the value of a secret, and refuses whenever the running server
// would not offer setup.
func setupLink(args []string, getenv func(string) string, now time.Time) (string, error) {
	if len(args) != 0 {
		return "", errors.New("this command takes no arguments")
	}
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	for _, name := range []string{"RUNNERHUB_GITHUB_APP_ID", "RUNNERHUB_GITHUB_APP_ISSUER", "RUNNERHUB_GITHUB_APP_CLIENT_ID", "RUNNERHUB_GITHUB_APP_SLUG", "RUNNERHUB_GITHUB_CLIENT_SECRET"} {
		if get(name) != "" {
			return "", fmt.Errorf("a GitHub App is already configured through %s; remove every GitHub App setting to create one from the dashboard", name)
		}
	}
	for _, name := range []string{"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE", "RUNNERHUB_GITHUB_CLIENT_SECRET_FILE"} {
		configured, err := nonEmptyFile(getenv(name))
		if err != nil {
			return "", fmt.Errorf("check %s: %w", name, err)
		}
		if configured {
			return "", fmt.Errorf("a GitHub App is already configured through %s; remove every GitHub App setting to create one from the dashboard", name)
		}
	}
	if _, err := ownerclaim.ConfiguredOwner(getenv("RUNNERHUB_GITHUB_OWNER")); err != nil {
		return "", err
	}
	dir, publicURL := get("RUNNERHUB_GITHUB_APP_DIR"), publicURLFrom(getenv)
	if dir == "" {
		return "", errors.New("RUNNERHUB_GITHUB_APP_DIR is not set, so RunnerHub cannot save a GitHub App")
	}
	if publicURL == "" {
		return "", errors.New("RUNNERHUB_PUBLIC_URL is not set; set it to the address you open RunnerHub at")
	}
	// The server offers setup only when its API keys include an admin key. The
	// container entrypoint builds them from the other two settings, given
	// directly or as files, only when RUNNERHUB_API_KEYS is empty.
	has := func(name string) bool { return get(name) != "" || get(name+"_FILE") != "" }
	setupOn := has("RUNNERHUB_ADMIN_KEY") && has("RUNNERHUB_SCALESET_KEY")
	if keys := getenv("RUNNERHUB_API_KEYS"); keys != "" {
		setupOn = hasAdminKey(auth.ParseKeys(keys))
	}
	if !setupOn {
		return "", errors.New("RunnerHub has no admin key, so setup is off; set RUNNERHUB_ADMIN_KEY and RUNNERHUB_SCALESET_KEY, or an admin key in RUNNERHUB_API_KEYS")
	}
	return githubappsetup.IssueSetupLink(dir, publicURL, now)
}

// plainHTTPWarning warns when the link crosses a network unencrypted. That is
// allowed, as the admin key it replaces would travel the same way.
func plainHTTPWarning(link string) string {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "http" {
		return ""
	}
	if ip := net.ParseIP(u.Hostname()); strings.EqualFold(u.Hostname(), "localhost") || (ip != nil && ip.IsLoopback()) {
		return ""
	}
	return "WARNING: RUNNERHUB_PUBLIC_URL uses plain http, so anyone who can watch this network can take over setup. Open the link only on a network you trust, or use https."
}

// nonEmptyFile matches how startup treats a mounted secret: a missing or empty
// file (the release stack mounts /dev/null) means "not configured". It needs
// no permission to read the file.
func nonEmptyFile(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	info, err := os.Stat(path) // #nosec G304 G703 -- trusted service configuration.
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Size() > 0, nil
}
