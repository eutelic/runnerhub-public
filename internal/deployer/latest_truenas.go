package deployer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/gorilla/websocket"
)

const (
	runnerHubControlRepository = "ghcr.io/eutelic/runnerhub-control"
	runnerHubControlLatest     = runnerHubControlRepository + ":latest"
)

// TrueNASLatestRedeployer redeploys a RunnerHub custom Compose app whose
// control service tracks the mutable :latest tag. Unlike the pinned path it
// never rewrites the stored Compose document, so it works with an
// APPS_READ/APPS_WRITE service account; TrueNAS reserves custom Compose edits
// for FULL_ADMIN.
type TrueNASLatestRedeployer interface {
	// VerifyLatestImageUpdate is a read-only check run before CI is paused.
	VerifyLatestImageUpdate(ctx context.Context, app string) error
	// RedeployLatestAndWait pulls :latest, recreates the app and returns the
	// repository@digest that the local :latest tag now points to. image is
	// the requested digest and is only validated, not enforced.
	RedeployLatestAndWait(ctx context.Context, app, image string) (string, error)
}

// ErrControlImagePinned means the control service uses an @sha256 or
// :sha-<commit> control image, which a :latest pull would silently ignore.
var commitTagPattern = regexp.MustCompile(`^sha-([0-9a-f]{7}|[0-9a-f]{40})$`)

var ErrControlImagePinned = errors.New("RunnerHub control service is pinned to an image digest")

// ErrNotActivated marks a failure that provably happened before TrueNAS was
// asked to pull or recreate anything, so CI admissions can safely reopen.
var ErrNotActivated = errors.New("RunnerHub redeploy was not started")

type notActivatedError struct{ err error }

func (e notActivatedError) Error() string { return e.err.Error() }
func (e notActivatedError) Unwrap() []error {
	return []error{e.err, ErrNotActivated}
}

func notActivated(err error) error {
	if err == nil {
		return nil
	}
	return notActivatedError{err: err}
}

type latestRunnerHubApp struct {
	Name            string         `json:"name"`
	ID              string         `json:"id"`
	State           string         `json:"state"`
	CustomApp       bool           `json:"custom_app"`
	Config          map[string]any `json:"config"`
	ActiveWorkloads struct {
		ContainerDetails []struct {
			ServiceName string `json:"service_name"`
			Image       string `json:"image"`
			State       string `json:"state"`
		} `json:"container_details"`
	} `json:"active_workloads"`
}

type truenasAppImage struct {
	ID          string   `json:"id"`
	RepoTags    []string `json:"repo_tags"`
	RepoDigests []string `json:"repo_digests"`
}

func validLatestControlImage(image string) (string, error) {
	digest := strings.TrimPrefix(image, runnerHubControlRepository+"@")
	if digest == image || !imageDigestPattern.MatchString(digest) {
		return "", errors.New("control image must be an immutable SHA-256 digest")
	}
	return digest, nil
}

// checkLatestTracking fails closed unless the app is a running custom Compose
// app whose control service uses exactly the :latest control image. A pinned
// or otherwise customised image would silently ignore the pull.
func checkLatestTracking(app string, info latestRunnerHubApp) error {
	if (info.ID != app && info.Name != app) || !info.CustomApp || info.State != "RUNNING" {
		return errors.New("TrueNAS RunnerHub app is not a running custom Compose application")
	}
	services, ok := info.Config["services"].(map[string]any)
	if !ok {
		return errors.New("TrueNAS did not return the RunnerHub Compose services")
	}
	control, ok := services["control"].(map[string]any)
	if !ok {
		return errors.New("RunnerHub Compose has no control service")
	}
	current, _ := control["image"].(string)
	current = strings.TrimSpace(current)
	if current == runnerHubControlLatest {
		return nil
	}
	digest := strings.TrimPrefix(current, runnerHubControlRepository+"@")
	commitTag := strings.TrimPrefix(current, runnerHubControlRepository+":")
	if (digest != current && imageDigestPattern.MatchString(digest)) ||
		(commitTag != current && commitTagPattern.MatchString(commitTag)) {
		return fmt.Errorf("%w (%s); latest-mode redeploys need %s", ErrControlImagePinned, current, runnerHubControlLatest)
	}
	return fmt.Errorf("control service image must be %s for latest-mode redeploys (found %q)", runnerHubControlLatest, current)
}

func (c *TrueNASClient) latestSession(ctx context.Context, app string) (*websocket.Conn, latestRunnerHubApp, error) {
	if !appNamePattern.MatchString(app) || len(app) > 40 {
		return nil, latestRunnerHubApp{}, errors.New("invalid TrueNAS app name")
	}
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return nil, latestRunnerHubApp{}, fmt.Errorf("connect to TrueNAS: %w", err)
	}
	if err := preflightAuthenticate(ctx, c, conn); err != nil {
		conn.Close()
		return nil, latestRunnerHubApp{}, err
	}
	info, err := c.readLatestApp(ctx, conn, app)
	if err != nil {
		conn.Close()
		return nil, latestRunnerHubApp{}, err
	}
	return conn, info, nil
}

func (c *TrueNASClient) readLatestApp(ctx context.Context, conn *websocket.Conn, app string) (latestRunnerHubApp, error) {
	var info latestRunnerHubApp
	if err := c.call(ctx, conn, "app.get_instance", []any{app, map[string]any{
		"extra": map[string]any{"retrieve_config": true},
	}}, &info); err != nil {
		return info, fmt.Errorf("inspect TrueNAS app: %w", err)
	}
	return info, nil
}

func (c *TrueNASClient) VerifyLatestImageUpdate(ctx context.Context, app string) error {
	conn, info, err := c.latestSession(ctx, app)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := checkLatestTracking(app, info); err != nil {
		return err
	}
	roles, err := c.callerRoles(ctx, conn)
	if err != nil {
		return err
	}
	if !roles["APPS_WRITE"] && !roles["FULL_ADMIN"] {
		return errors.New("TrueNAS API key lacks APPS_WRITE required to pull and redeploy the app; CI admission was not paused")
	}
	return c.probeJobVisibility(ctx, conn)
}

func (c *TrueNASClient) RedeployLatestAndWait(ctx context.Context, app, image string) (string, error) {
	if _, err := validLatestControlImage(image); err != nil {
		return "", notActivated(err)
	}
	conn, before, err := c.latestSession(ctx, app)
	if err != nil {
		return "", notActivated(err)
	}
	defer conn.Close()
	if err := checkLatestTracking(app, before); err != nil {
		return "", notActivated(err)
	}
	// From here on TrueNAS may be pulling or recreating containers, so every
	// failure keeps CI admissions paused for operator review.
	// The RPC layer honours only deadlines, so a shutdown that arrived during
	// the reads above must stop us here, before anything is submitted.
	if err := ctx.Err(); err != nil {
		return "", notActivated(err)
	}
	if err := c.callJobAndWait(ctx, conn, "app.pull_images", []any{app, map[string]any{"redeploy": true}}); err != nil {
		return "", fmt.Errorf("pull/redeploy TrueNAS app %q: %w", app, err)
	}
	after, err := waitAppRunning(ctx, func() (latestRunnerHubApp, error) {
		return c.readLatestApp(ctx, conn, app)
	}, func(a latestRunnerHubApp) string { return a.State })
	if err != nil {
		return "", err
	}
	if err := checkLatestTracking(app, after); err != nil {
		return "", err
	}
	controls := 0
	for _, container := range after.ActiveWorkloads.ContainerDetails {
		if container.ServiceName != "control" {
			continue
		}
		controls++
		if container.Image != runnerHubControlLatest {
			return "", errors.New("running control container is not using the :latest control image")
		}
		if container.State != "" && !strings.EqualFold(container.State, "running") {
			return "", fmt.Errorf("control container is %s after redeploy", container.State)
		}
	}
	if controls != 1 {
		return "", errors.New("TrueNAS did not report exactly one control container after redeploy")
	}
	var images []truenasAppImage
	if err := c.call(ctx, conn, "app.image.query", []any{[]any{}, map[string]any{}}, &images); err != nil {
		return "", fmt.Errorf("query TrueNAS images: %w", err)
	}
	// Latest mode trusts whatever :latest TrueNAS pulled (with its own
	// registry login); the publish workflow moves :latest only forward, so
	// this is the requested image or a newer one. Report which one it is.
	for _, img := range images {
		tagged := false
		for _, tag := range img.RepoTags {
			if tag == runnerHubControlLatest {
				tagged = true
			}
		}
		if !tagged {
			continue
		}
		for _, ref := range img.RepoDigests {
			digest := strings.TrimPrefix(ref, runnerHubControlRepository+"@")
			if digest != ref && imageDigestPattern.MatchString(digest) {
				return ref, nil
			}
		}
		return "", errors.New("local :latest control image has no RunnerHub control digest")
	}
	return "", errors.New("TrueNAS has no local :latest control image after pull")
}
