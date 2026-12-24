package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

const (
	resourceAuditInterval           = 3 * time.Minute
	resourceAuditTimeout            = 5 * time.Second
	resourceAuditMaxReply           = 16 << 20
	resourceAuditMaxNetworkInspects = 64
)

type resourceAuditCache struct {
	mu   sync.Mutex
	next time.Time
	last *core.HostResourceAudit
}

func (c *resourceAuditCache) snapshot(ctx context.Context, collect func(context.Context) *core.HostResourceAudit) *core.HostResourceAudit {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !now.Before(c.next) && ctx.Err() == nil {
		c.next = now.Add(resourceAuditInterval)
		go c.refresh(ctx, collect)
	}
	return c.last
}

func (c *resourceAuditCache) refresh(ctx context.Context, collect func(context.Context) *core.HostResourceAudit) {
	ctx, cancel := context.WithTimeout(ctx, resourceAuditTimeout)
	defer cancel()
	audit := collect(ctx)
	c.mu.Lock()
	c.last = audit
	c.mu.Unlock()
}

func (p *Provider) collectResourceAudit(ctx context.Context) *core.HostResourceAudit {
	// Use the same daemon as the provider CLI, including custom Unix sockets.
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	socket, local := strings.CutPrefix(strings.TrimSpace(out), "unix://")
	if err != nil || !local || !filepath.IsAbs(socket) {
		return &core.HostResourceAudit{
			CollectedAt: time.Now().UTC(), UnavailableChecks: []string{core.AuditCheckDocker},
		}
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	defer transport.CloseIdleConnections()
	engine := auditDocker{
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint: "http://docker",
		mirror:   p.probeSuffix(),
	}
	audit := engine.collect(ctx)
	p.auditRegistryMirror(audit)
	return audit
}

type auditDocker struct {
	client   *http.Client
	endpoint string
	mirror   string // owner label value of this agent's registry mirror
}

var (
	errAuditDockerNotFound   = errors.New("docker resource disappeared")
	errAuditDockerBadRequest = errors.New("docker rejected audit query")
)

func (d auditDocker) get(ctx context.Context, path string, query url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.endpoint+path, nil)
	if err != nil {
		return err
	}
	req.URL.RawQuery = query.Encode()
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return errAuditDockerNotFound
	case http.StatusBadRequest:
		return errAuditDockerBadRequest
	case http.StatusOK:
		decoder := json.NewDecoder(http.MaxBytesReader(nil, res.Body, resourceAuditMaxReply))
		if err := decoder.Decode(out); err != nil {
			return err
		}
		var extra json.RawMessage
		if decoder.Decode(&extra) == io.EOF {
			return nil
		}
	}
	return errors.New("docker audit response unavailable")
}

func (d auditDocker) collect(ctx context.Context) *core.HostResourceAudit {
	a := &core.HostResourceAudit{CollectedAt: time.Now().UTC()}
	if !d.volumes(ctx, a) {
		a.UnavailableChecks = append(a.UnavailableChecks, core.AuditCheckVolumes)
	}
	stopped, containersAvailable := d.containers(ctx, a)
	if !containersAvailable {
		a.UnavailableChecks = append(a.UnavailableChecks, core.AuditCheckContainers)
	}
	if !d.networks(ctx, &a.EmptyNetworks) {
		a.UnavailableChecks = append(a.UnavailableChecks, core.AuditCheckNetworks)
	}
	a.BuildCacheBytes = d.buildCacheBytes(ctx)
	for i, id := range stopped {
		d.stoppedDetails(ctx, id, &a.StoppedContainers.Containers[i])
	}
	return a
}

func (d auditDocker) volumes(ctx context.Context, audit *core.HostResourceAudit) bool {
	out := &audit.DanglingVolumes
	var res struct {
		Volumes []struct {
			Name      string
			CreatedAt string
			Labels    auditWorkerLabels
			UsageData *struct{ Size *int64 }
		}
		Warnings []string
	}
	query := url.Values{"filters": {`{"dangling":["true"]}`}}
	if err := d.get(ctx, "/volumes", query, &res); err != nil {
		return false
	}
	var total int64
	hasSizes := len(res.Warnings) == 0
	for _, v := range res.Volumes {
		recordAuditName(&out.AuditResourceNames, v.Name)
		if d.mirror != "" && v.Labels.Role == registryMirrorRole && v.Labels.Mirror == d.mirror {
			audit.RegistryMirror = &core.AuditRegistryMirror{State: "missing", LeftoverVolume: true}
		}
		createdAt, _ := time.Parse(time.RFC3339, v.CreatedAt)
		if !createdAt.IsZero() && (out.OldestCreatedAt.IsZero() || createdAt.Before(out.OldestCreatedAt)) {
			out.OldestCreatedAt = createdAt.UTC()
		}
		if createdAt.After(out.NewestCreatedAt) {
			out.NewestCreatedAt = createdAt.UTC()
		}
		if v.UsageData == nil || v.UsageData.Size == nil || *v.UsageData.Size < 0 || *v.UsageData.Size > math.MaxInt64-total {
			hasSizes = false
		} else {
			total += *v.UsageData.Size
		}
	}
	if hasSizes {
		out.TotalBytes = &total
	}
	return len(res.Warnings) == 0
}

type auditWorkerLabels struct {
	Worker string `json:"io.runnerhub.worker"`
	Role   string `json:"io.runnerhub.role"`
	Parent string `json:"io.runnerhub.parent"`
	Mirror string `json:"io.runnerhub.registry-mirror"`
}

type auditDockerContainer struct {
	ID      string
	Names   []string
	State   string
	Created int64
	Labels  auditWorkerLabels
}

func (c auditDockerContainer) worker() (workerID, role string, owned bool) {
	worker, role := c.Labels.Worker, c.Labels.Role
	for _, name := range c.Names {
		// Legacy probes predate ownership labels. Count them for audit only.
		if strings.HasPrefix(name, "/"+probePrefix) && worker == "" {
			worker, _ = strings.CutSuffix(strings.TrimPrefix(name, "/"), budgetContainerSuffix)
			role = "dind"
			if strings.HasSuffix(name, budgetContainerSuffix) {
				role = "budget"
			}
			break
		}
		id, ok := strings.CutPrefix(name, "/"+workerContainerPrefix+"worker-")
		if !ok || id == "" {
			continue
		}
		base, sidecar := strings.CutSuffix(id, "-dind")
		if worker == "" {
			worker = "worker-" + base
		}
		if role == "" && sidecar {
			role = "dind"
		}
		break
	}
	owned = worker != ""
	if !safeAuditName(worker) {
		worker = ""
	}
	return worker, role, owned
}

func (d auditDocker) containers(ctx context.Context, audit *core.HostResourceAudit) (stopped []string, available bool) {
	var rows []auditDockerContainer
	if err := d.get(ctx, "/containers/json", url.Values{"all": {"1"}}, &rows); err != nil || rows == nil {
		return nil, false
	}
	liveByID := make(map[string]string)
	liveByName := make(map[string]bool)
	for _, c := range rows {
		if d.mirror != "" && c.Labels.Role == registryMirrorRole && c.Labels.Mirror == d.mirror {
			audit.RegistryMirror = &core.AuditRegistryMirror{State: c.State}
			continue
		}
		worker, role, owned := c.worker()
		if !owned {
			continue
		}
		switch {
		case core.IsAuditStoppedState(c.State):
			audit.StoppedContainers.Count++
			if len(stopped) < core.HostResourceAuditSampleLimit {
				audit.StoppedContainers.Containers = append(audit.StoppedContainers.Containers, core.AuditStoppedContainer{WorkerID: worker, State: c.State})
				stopped = append(stopped, c.ID)
			}
		case isLiveRunner(role, c.State) && worker != "":
			liveByID[c.ID] = worker
			for _, name := range c.Names {
				liveByName[name] = true
			}
		}
	}
	for _, c := range rows {
		worker, role, owned := c.worker()
		switch {
		case !owned || hasLiveAuditParent(c.Labels.Parent, worker, liveByID, liveByName):
		case role == "dind":
			addAuditOrphan(&audit.OrphanDinDSidecars, worker)
		case role == "budget" && !core.IsAuditStoppedState(c.State) && time.Since(time.Unix(c.Created, 0)) >= budgetAuditGrace:
			// Stopped budget containers are already counted as stopped. A
			// running one outlives its runner only when cleanup was missed.
			addAuditOrphan(&audit.OrphanBudgetContainers, worker)
		}
	}
	return stopped, true
}

// budgetAuditGrace skips budget containers that are still starting: a worker's
// budget container is created before its runner.
const budgetAuditGrace = 10 * time.Minute

func addAuditOrphan(o *core.AuditOrphanDinD, worker string) {
	o.Count++
	if len(o.WorkerIDs) < core.HostResourceAuditSampleLimit && worker != "" {
		o.WorkerIDs = append(o.WorkerIDs, worker)
	}
}

func isLiveRunner(role, state string) bool {
	return (role == "runner" || role == "") && (state == "running" || state == "paused" || state == "restarting")
}

func hasLiveAuditParent(parent, worker string, liveByID map[string]string, liveByName map[string]bool) bool {
	if worker == "" {
		return false
	}
	if parent != "" {
		return liveByID[parent] == worker
	}
	return liveByName["/"+workerContainerName(worker)]
}

func (d auditDocker) stoppedDetails(ctx context.Context, id string, sample *core.AuditStoppedContainer) {
	if !detachedContainerIDPattern.MatchString(id) {
		return
	}
	var detail struct {
		State struct {
			Status     string
			ExitCode   *int
			FinishedAt time.Time
		}
	}
	if d.get(ctx, "/containers/"+id+"/json", nil, &detail) == nil && detail.State.Status == sample.State {
		sample.ExitCode = detail.State.ExitCode
		sample.FinishedAt = detail.State.FinishedAt
	}
}

func (d auditDocker) networks(ctx context.Context, out *core.AuditResourceNames) bool {
	var networks []struct {
		ID     string
		Name   string
		Labels auditWorkerLabels
	}
	if err := d.get(ctx, "/networks", nil, &networks); err != nil || networks == nil {
		return false
	}
	complete, inspected := true, 0
	for _, network := range networks {
		if network.Labels.Worker == "" && !strings.HasPrefix(network.Name, workerContainerPrefix) {
			continue
		}
		inspected++
		if inspected > resourceAuditMaxNetworkInspects || ctx.Err() != nil {
			return false
		}
		if !safeAuditName(network.ID) {
			complete = false
			continue
		}
		var detail struct {
			ID         string
			Containers map[string]struct{}
		}
		err := d.get(ctx, "/networks/"+url.PathEscape(network.ID), nil, &detail)
		switch {
		case errors.Is(err, errAuditDockerNotFound):
			continue
		case err != nil || detail.ID != network.ID:
			complete = false
		case len(detail.Containers) == 0:
			recordAuditName(out, network.Name)
		}
	}
	return complete
}

func (d auditDocker) buildCacheBytes(ctx context.Context) *int64 {
	var usage struct {
		BuildCache []struct {
			Size   int64
			Shared bool
		}
	}
	// Request cache only. Measuring volume sizes can walk the daemon's entire
	// volume tree, so prefer size metadata when supplied by the volume list.
	query := url.Values{"type": {"build-cache"}}
	err := d.get(ctx, "/v1.44/system/df", query, &usage)
	if errors.Is(err, errAuditDockerBadRequest) {
		err = d.get(ctx, "/v1.42/system/df", query, &usage)
	}
	if err != nil || usage.BuildCache == nil {
		return nil
	}
	var bytes int64
	for _, record := range usage.BuildCache {
		if !record.Shared {
			if record.Size < 0 || record.Size > math.MaxInt64-bytes {
				return nil
			}
			bytes += record.Size
		}
	}
	return &bytes
}

func safeAuditName(name string) bool {
	return core.ValidResourceAuditName(name) && sanitizeDiagnostics(name) == name
}

func recordAuditName(out *core.AuditResourceNames, name string) {
	out.Count++
	if len(out.Names) < core.HostResourceAuditSampleLimit && safeAuditName(name) {
		out.Names = append(out.Names, name)
	}
}
