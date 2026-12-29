package docker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

// Leave time for container setup and reporting within the control plane's
// ten-minute provisioning window. Both images and retries share this budget.
const workerPullTimeout = 8 * time.Minute

// The download at agent start gets longer than a worker can wait, because
// Docker may discard a stopped download completely. It still ends, because
// workers that need the image join it even if the registry sends nothing.
const warmPullTimeout = 30 * time.Minute

// A registry check for a digest Docker can already run must not take the full
// cold download budget.
const cachedPullTimeout = 15 * time.Second

// WarmRunnerImage runs once in the background when the Docker agent starts.
// The agent's allowlist changes with the built-in runner pin on an upgrade.
func (p *Provider) WarmRunnerImage(ctx context.Context) {
	if p.cfg.PullPolicy == "never" {
		return
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, warmPullTimeout)
	defer cancel()
	for _, image := range p.cfg.AllowedImages {
		if images.ValidatePinned(image) == nil && !p.hasImage(ctx, image) {
			if err := p.pullImage(ctx, image, false); err != nil && parent.Err() == nil {
				log.Printf("Docker could not download the runner image in advance. The next worker will try again. Cause: %s", sanitizeDiagnostics(err.Error()))
			}
		}
	}
}

func (p *Provider) prepareWorkerImages(ctx context.Context, s provider.WorkerSpec) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, workerPullTimeout)
	defer cancel()
	failed := func(image string, err error) error {
		if parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("%s image pull: not finished after %s: %w", image, workerPullTimeout, err)
		}
		return fmt.Errorf("%s image pull: %w", image, err)
	}
	if err := p.prepareImage(ctx, s.Image); err != nil {
		return failed("runner", err)
	}
	if s.Isolation == core.IsolationContainerDinD {
		if err := p.prepareImage(ctx, p.cfg.DinDImage); err != nil {
			return failed("Docker-in-Docker", err)
		}
	}
	return ctx.Err()
}

func (p *Provider) prepareImage(ctx context.Context, image string) error {
	if p.cfg.PullPolicy == "never" || images.ValidatePinned(image) != nil {
		return nil
	}
	cached := p.hasImage(ctx, image)
	if p.cfg.PullPolicy == "missing" && cached {
		return nil
	}
	return p.pullImage(ctx, image, cached)
}

// Leave mutable tags to Docker. A pinned image was already checked before
// any worker resources were created, including the DinD preflight containers.
func (p *Provider) workerPullPolicy(image string) string {
	if images.ValidatePinned(image) == nil {
		return "never"
	}
	return p.cfg.PullPolicy
}

// Host helpers also run outside worker creation, including during cleanup.
// They use the same pinned DinD image and may need to populate a cold cache.
func (p *Provider) helperPullPolicy() string {
	if p.cfg.PullPolicy == "never" {
		return "never"
	}
	return "missing"
}

func (p *Provider) hasImage(ctx context.Context, image string) bool {
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "image", "inspect", "--format", "{{.Id}}", "--", image)
	return err == nil && detachedContainerIDPattern.MatchString(strings.TrimPrefix(strings.TrimSpace(out), "sha256:"))
}

type imagePull struct {
	done chan struct{}
	err  error
}

// A worker can arrive during warmup. Share only the in-flight download, not
// its result after completion: Docker can evict an image at any time.
func (p *Provider) pullImage(ctx context.Context, image string, cached bool) error {
	for ctx.Err() == nil {
		pull := &imagePull{done: make(chan struct{})}
		other, waiting := p.pulls.LoadOrStore(image, pull)
		if !waiting {
			pull.err = p.downloadImage(ctx, image, cached)
			p.pulls.Delete(image)
			close(pull.done)
			return pull.err
		}
		pull = other.(*imagePull)
		var giveUp <-chan time.Time
		if cached {
			giveUp = time.After(cachedPullTimeout)
		}
		select {
		case <-giveUp:
			log.Print("Another download of the image is taking long. Docker will use the exact pinned image already on this host.")
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-pull.done:
			// The first caller can lose its lease or run out of time.
			if !errors.Is(pull.err, context.Canceled) && !errors.Is(pull.err, context.DeadlineExceeded) {
				return pull.err
			}
		}
	}
	return ctx.Err()
}

var permanentPullError = regexp.MustCompile(`(?i)unauthorized|denied|forbidden|manifest unknown|not found|x509:|certificate|no space left|quota exceeded`)
var temporaryRegistryError = regexp.MustCompile(`(?i)deadline exceeded|awaiting headers|i/o timeout|TLS handshake timeout|connection refused|connection reset|no such host|server misbehaving|temporary failure in name resolution|toomanyrequests|429 too many requests|no route to host|network is unreachable|unexpected EOF|500 internal server error|502 bad gateway|503 service unavailable|504 gateway timeout`)

func (p *Provider) downloadImage(ctx context.Context, image string, cached bool) error {
	// Docker still has to resolve the exact digest locally when it starts
	// the container.
	pullCtx := ctx
	if cached {
		var cancel context.CancelFunc
		pullCtx, cancel = context.WithTimeout(ctx, cachedPullTimeout)
		defer cancel()
	}
	for attempt := 0; ; attempt++ {
		_, err := p.run.Run(pullCtx, p.cfg.DockerBinary, "pull", "--quiet", "--", image)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || permanentPullError.MatchString(err.Error()) {
			return err
		}
		if pullCtx.Err() != context.DeadlineExceeded && !temporaryRegistryError.MatchString(err.Error()) {
			return err
		}
		// Only an exact, allowlisted digest can substitute for an unreachable
		// registry. A denial, missing manifest or certificate error still fails.
		if cached || p.hasImage(ctx, image) {
			log.Print("The registry did not respond. Docker will use the exact pinned image already on this host.")
			return nil
		}
		if attempt > 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
