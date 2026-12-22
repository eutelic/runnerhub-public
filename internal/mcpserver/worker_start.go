package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type requestWorkerArgs struct {
	PoolID     string `json:"pool_id" jsonschema:"pool ID for the existing RunnerHub pool"`
	Repository string `json:"repository,omitempty" jsonschema:"optional owner/repository context for policy and audit"`
	Workflow   string `json:"workflow,omitempty" jsonschema:"optional workflow context for policy and audit"`
	Public     bool   `json:"public,omitempty" jsonschema:"set only when the target workflow is public"`
}

type pendingWorkerStart struct {
	target  requestWorkerArgs
	session *mcp.ServerSession
	expires time.Time
}

type workerConfirmations struct {
	mu               sync.Mutex
	pending          map[string]pendingWorkerStart
	pendingApprovals map[requestWorkerArgs]string
}

type workerApprovalResponse struct {
	ID          string `json:"id"`
	Code        string `json:"code"`
	Status      string `json:"status"`
	ExpiresAt   string `json:"expires_at"`
	ApprovalURL string `json:"approval_url,omitempty"`
	Token       string `json:"token,omitempty"`
}

func (s *Server) registerWorkerStart(server *mcp.Server) {
	confirmations := workerConfirmations{
		pending:          make(map[string]pendingWorkerStart),
		pendingApprovals: make(map[requestWorkerArgs]string),
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "runnerhub_request_worker",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: boolPtr(false), IdempotentHint: false, OpenWorldHint: boolPtr(false), Title: "Request one RunnerHub worker"},
		Description: "Start one ephemeral worker in an existing pool to serve queued GitHub Actions work. Confirm the pool and repository with the user before calling. RunnerHub enforces operator authorization and pool policy.",
	}, func(ctx context.Context, call *mcp.CallToolRequest, args requestWorkerArgs) (*mcp.CallToolResult, any, error) {
		args.PoolID = strings.TrimSpace(args.PoolID)
		if !validPathSegment(args.PoolID) {
			return nil, nil, errors.New("pool_id must be a RunnerHub pool ID")
		}
		var headers map[string]string
		if s.pair {
			status, err := s.PairStatus(ctx)
			if err != nil {
				return nil, nil, err
			}
			if status.Status != "approved" || status.Scope != "operator" {
				return nil, nil, errors.New("RunnerHub operator approval is required to start a worker")
			}
			result, err := confirmations.require(call, args)
			if err != nil || result != nil {
				return result, nil, err
			}
			approval, err := s.obtainWorkerApproval(ctx, &confirmations, args)
			if err != nil {
				return nil, nil, err
			}
			if approval.Status == "pending" {
				approvalURL := approval.ApprovalURL
				if strings.HasPrefix(approvalURL, "/") {
					approvalURL = s.baseURL + approvalURL
				}
				return nil, map[string]any{
					"status":       "pending_approval",
					"approval_id":  approval.ID,
					"code":         approval.Code,
					"approval_url": approvalURL,
					"expires_at":   approval.ExpiresAt,
					"message":      "Approve this worker start in RunnerHub and call runnerhub_request_worker again with the same arguments.",
				}, nil
			}
			if approval.Status != "approved" || approval.Token == "" {
				return nil, nil, errors.New("RunnerHub worker start approval was not granted")
			}
			headers = map[string]string{"X-RunnerHub-MCP-Approval": approval.Token}
		}
		body, _ := json.Marshal(map[string]any{"repository": args.Repository, "workflow": args.Workflow, "public": args.Public})
		var result any
		err := s.requestWithHeaders(ctx, http.MethodPost, "/api/v1/pools/"+url.PathEscape(args.PoolID)+"/workers", headers, bytes.NewReader(body), &result)
		return nil, result, err
	})
}

func (s *Server) obtainWorkerApproval(ctx context.Context, c *workerConfirmations, args requestWorkerArgs) (workerApprovalResponse, error) {
	c.mu.Lock()
	existingID := c.pendingApprovals[args]
	c.mu.Unlock()

	if existingID != "" {
		var resp workerApprovalResponse
		err := s.request(ctx, http.MethodGet, "/api/v1/mcp/worker-approvals/"+url.PathEscape(existingID), nil, &resp)
		if err == nil {
			if resp.Status == "approved" && resp.Token != "" {
				c.mu.Lock()
				delete(c.pendingApprovals, args)
				c.mu.Unlock()
				return resp, nil
			}
			if resp.Status == "pending" {
				return resp, nil
			}
		}
		c.mu.Lock()
		delete(c.pendingApprovals, args)
		c.mu.Unlock()
	}

	reqBody, _ := json.Marshal(args)
	var resp workerApprovalResponse
	if err := s.request(ctx, http.MethodPost, "/api/v1/mcp/worker-approvals", bytes.NewReader(reqBody), &resp); err != nil {
		return workerApprovalResponse{}, err
	}
	if resp.Status == "pending" && resp.ID != "" {
		c.mu.Lock()
		c.pendingApprovals[args] = resp.ID
		c.mu.Unlock()
	}
	return resp, nil
}

func (c *workerConfirmations) require(call *mcp.CallToolRequest, args requestWorkerArgs) (*mcp.CallToolResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if state := call.Params.RequestState; state != "" {
		pending, ok := c.pending[state]
		if !ok || pending.session != call.Session || pending.target != args || !now.Before(pending.expires) {
			return nil, errors.New("worker confirmation is invalid or expired")
		}
		delete(c.pending, state)
		response, _ := call.Params.InputResponses["confirm-worker"].(*mcp.ElicitResult)
		if response == nil || response.Action != "accept" || response.Content["confirm"] != true {
			return nil, errors.New("worker start was declined")
		}
		return nil, nil
	}
	if params := call.Session.InitializeParams(); params != nil && params.ProtocolVersion < "2026-07-28" {
		if params.Capabilities == nil || params.Capabilities.Elicitation == nil ||
			(params.Capabilities.Elicitation.Form == nil && params.Capabilities.Elicitation.URL != nil) {
			return nil, errors.New("this MCP client cannot ask for worker confirmation. Start the worker from the RunnerHub dashboard")
		}
	}
	for id, pending := range c.pending {
		if !now.Before(pending.expires) {
			delete(c.pending, id)
		}
	}
	if len(c.pending) >= 64 {
		return nil, errors.New("too many pending worker confirmations")
	}
	state := rand.Text()
	c.pending[state] = pendingWorkerStart{target: args, session: call.Session, expires: now.Add(2 * time.Minute)}
	return &mcp.CallToolResult{
		RequestState: state,
		InputRequests: mcp.InputRequestMap{
			"confirm-worker": &mcp.ElicitParams{
				Message: fmt.Sprintf("Start one RunnerHub worker in pool %q (repository %q, workflow %q, public workflow %t)?",
					args.PoolID, args.Repository, args.Workflow, args.Public),
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{"confirm": map[string]any{
						"type": "boolean", "title": "Start one worker",
					}},
					"required": []string{"confirm"},
				},
			},
		},
	}, nil
}
