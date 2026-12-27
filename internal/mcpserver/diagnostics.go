package mcpserver

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type poolFilter struct {
	PoolID string `json:"pool_id,omitempty" jsonschema:"optional RunnerHub pool ID"`
}

func diagnosticTool(name, description string) *mcp.Tool {
	return &mcp.Tool{
		Name: name, Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}
}

func (s *Server) registerDiagnostics(server *mcp.Server) {
	mcp.AddTool(server, diagnosticTool("runnerhub_check_github_access",
		"Check configured GitHub repositories, each pool's installation mapping, and Actions:read access. Results are paginated."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			Repository string `json:"repository,omitempty" jsonschema:"optional configured GitHub owner/repository"`
			Cursor     string `json:"cursor,omitempty" jsonschema:"nextCursor from a previous all-repository page"`
		}) (*mcp.CallToolResult, any, error) {
			query := url.Values{}
			if args.Repository != "" {
				query.Set("repository", args.Repository)
			}
			if args.Cursor != "" {
				query.Set("cursor", args.Cursor)
			}
			var result any
			err := s.get(ctx, "/api/v1/mcp/github-access?"+query.Encode(), &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_get_job_diagnostics",
		"Inspect one worker's exact GitHub job and failed-step metadata, RunnerHub lifecycle, and sanitized startup evidence. Workflow log bodies are not returned."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			WorkerID string `json:"worker_id" jsonschema:"exact RunnerHub worker ID"`
		}) (*mcp.CallToolResult, any, error) {
			id := strings.TrimSpace(args.WorkerID)
			if !validPathSegment(id) {
				return nil, nil, errors.New("worker_id must be a RunnerHub worker ID")
			}
			var result any
			err := s.get(ctx, "/api/v1/mcp/jobs/"+url.PathEscape(id)+"/diagnostics", &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_get_host_diagnostics",
		"Inspect one host's provider and system tags, scheduler accounting, recent sanitized startup failures, pool compatibility, and a bounded live capability/TCP probe. The agent accepts no arbitrary commands or network targets."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			HostID string `json:"host_id" jsonschema:"exact RunnerHub host ID"`
		}) (*mcp.CallToolResult, any, error) {
			id := strings.TrimSpace(args.HostID)
			if !validPathSegment(id) {
				return nil, nil, errors.New("host_id must be a RunnerHub host ID")
			}
			var result any
			err := s.get(ctx, "/api/v1/mcp/hosts/"+url.PathEscape(id)+"/diagnostics", &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_host_resource_audit",
		"Read the latest Docker resource audit for each host and its cleanup verdict, optionally filtered by RunnerHub host ID or name."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			Host string `json:"host,omitempty" jsonschema:"optional RunnerHub host ID or exact host name"`
		}) (*mcp.CallToolResult, any, error) {
			path := "/api/v1/mcp/hosts/resource-audit"
			if host := strings.TrimSpace(args.Host); host != "" {
				path += "?" + (url.Values{"host": {host}}).Encode()
			}
			var result any
			err := s.get(ctx, path, &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_validate_pool",
		"Validate one pool's configuration and compare its labels, selector, isolation, requested capabilities, current host capacity, and scheduler eligibility."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			PoolID               string   `json:"pool_id" jsonschema:"exact RunnerHub pool ID"`
			RequiredCapabilities []string `json:"required_capabilities,omitempty" jsonschema:"optional capabilities: docker, dind, gpu, kvm, microvm"`
		}) (*mcp.CallToolResult, any, error) {
			id := strings.TrimSpace(args.PoolID)
			if !validPathSegment(id) {
				return nil, nil, errors.New("pool_id must be a RunnerHub pool ID")
			}
			query := url.Values{}
			for _, capability := range args.RequiredCapabilities {
				query.Add("capability", capability)
			}
			var result any
			err := s.get(ctx, "/api/v1/mcp/pools/"+url.PathEscape(id)+"/validation?"+query.Encode(), &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_pool_health",
		"Inspect listener demand, admission wait reasons and scheduler capacity, with seven-day historical queue delay and sample coverage."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args poolFilter) (*mcp.CallToolResult, any, error) {
			query := url.Values{"includeQueue": {"true"}, "includeAdmission": {"true"}}
			if args.PoolID != "" {
				query.Set("pool", args.PoolID)
			}
			var result any
			err := s.get(ctx, "/api/v1/pools/health?"+query.Encode(), &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_scale_sets", "Inspect scale-set listener state and heartbeat freshness."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args poolFilter) (*mcp.CallToolResult, any, error) {
			type listenerStatus struct {
				PoolID    string    `json:"poolId"`
				State     string    `json:"state"`
				Detail    string    `json:"detail,omitempty"`
				UpdatedAt time.Time `json:"updatedAt"`
				Fresh     bool      `json:"fresh"`
			}
			var statuses []listenerStatus
			if err := s.get(ctx, "/api/v1/scalesets/status", &statuses); err != nil {
				return nil, nil, err
			}
			if args.PoolID != "" {
				statuses = slices.DeleteFunc(statuses, func(status listenerStatus) bool { return status.PoolID != args.PoolID })
				if len(statuses) == 0 {
					return nil, map[string]string{"poolId": args.PoolID, "state": "unknown"}, nil
				}
			}
			now := time.Now()
			for i := range statuses {
				statuses[i].Fresh = !statuses[i].UpdatedAt.IsZero() && now.Sub(statuses[i].UpdatedAt) <= 2*time.Minute
			}
			return nil, statuses, nil
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_ci_efficiency",
		"Read CI execution, queue delay coverage, workflow waste findings (stable id, severity, measured savings, evidence link), static workflow advisories and critical-path savings for one repository. Compute savings (runner seconds) and execution critical path changes are separate: the latter exclude queueing, so a finding's criticalPathSavingsSeconds of 0 means its job is not on the execution critical path and queue effects were not measured, not that the run would not finish sooner; criticalPathUnavailable says why it is unmeasured, and criticalPath.savingsSeconds is the joint effect per run, so per-finding values do not add up to it. Check coverage.gaps first: a blocking gap (for example github-actions-permission) means zero findings proves nothing, and each gap names its fix. hotspots ranks workflow jobs by runner time and failed time; rightsizing compares reserved CPU/RAM with measured use and the pool's recommendation. Savings are present only when measured; otherwise the response says why they are unavailable."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			Repository string `json:"repository" jsonschema:"GitHub owner/repository"`
			Window     string `json:"window,omitempty" jsonschema:"7d, 30d (default), or 90d"`
		}) (*mcp.CallToolResult, any, error) {
			owner, repo, ok := strings.Cut(strings.TrimSpace(args.Repository), "/")
			if !ok || !validPathSegment(owner) || !validPathSegment(repo) {
				return nil, nil, errors.New("repository must be in owner/repository format")
			}
			query := url.Values{"window": {args.Window}}
			var result any
			err := s.get(ctx, "/api/v1/repositories/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/ci-efficiency?"+query.Encode(), &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_latency",
		"Read persisted queue-to-start latency (p50/p90/p95/p99) by pool and repository over 7, 30 and 90 days, split into GitHub queued→acquired, acquired→worker created, created→registered and registered→started, with evidence coverage and the top bottleneck stage."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			PoolID     string `json:"poolId,omitempty" jsonschema:"optional RunnerHub pool ID"`
			Repository string `json:"repository,omitempty" jsonschema:"optional GitHub owner/repository"`
			Window     string `json:"window,omitempty" jsonschema:"optional 7d, 30d or 90d; all three when omitted"`
		}) (*mcp.CallToolResult, any, error) {
			query := url.Values{}
			if args.PoolID != "" {
				if !validPathSegment(args.PoolID) {
					return nil, nil, errors.New("poolId is invalid")
				}
				query.Set("pool", args.PoolID)
			}
			if args.Repository != "" {
				owner, repo, ok := strings.Cut(strings.TrimSpace(args.Repository), "/")
				if !ok || !validPathSegment(owner) || !validPathSegment(repo) {
					return nil, nil, errors.New("repository must be in owner/repository format")
				}
				query.Set("repository", owner+"/"+repo)
			}
			if args.Window != "" {
				query.Set("window", args.Window)
			}
			var result any
			err := s.get(ctx, "/api/v1/latency?"+query.Encode(), &result)
			return nil, result, err
		})

	mcp.AddTool(server, diagnosticTool("runnerhub_live_queue",
		"Sample live GitHub Actions queued jobs for all configured RunnerHub repositories, or filter to one. Follow nextCursor for remaining repositories. Pool matches indicate candidates, not GitHub assignment."),
		func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
			Repository string `json:"repository,omitempty" jsonschema:"optional configured GitHub owner/repository"`
			Cursor     string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous all-repository page"`
		}) (*mcp.CallToolResult, any, error) {
			query := url.Values{}
			if args.Repository != "" {
				query.Set("repository", args.Repository)
			}
			if args.Cursor != "" {
				query.Set("cursor", args.Cursor)
			}
			var result any
			err := s.get(ctx, "/api/v1/mcp/live-queue?"+query.Encode(), &result)
			return nil, result, err
		})
}

func validPathSegment(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\")
}
