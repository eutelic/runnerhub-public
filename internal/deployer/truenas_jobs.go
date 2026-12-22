package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

var errTrueNASJobFailed = errors.New("TrueNAS job failed")

// callJobAndWait runs a TrueNAS job method and returns only once the job has
// finished. Depending on the middleware version and session options, a job
// method either answers after completion (with the job's result) or answers
// at once with a numeric job ID. In the latter case the job is polled
// through core.get_jobs, so callers never inspect app state mid-job.
func (c *TrueNASClient) callJobAndWait(ctx context.Context, conn *websocket.Conn, method string, params any) error {
	var raw json.RawMessage
	if err := c.call(ctx, conn, method, params, &raw); err != nil {
		return err
	}
	var jobID int64
	if len(raw) == 0 || json.Unmarshal(raw, &jobID) != nil || jobID <= 0 {
		// Non-numeric payload (null, app object, …): the job already finished.
		return nil
	}
	return c.waitJob(ctx, conn, method, jobID)
}

type trueNASJob struct {
	ID    int64  `json:"id"`
	State string `json:"state"`
}

func (c *TrueNASClient) waitJob(ctx context.Context, conn *websocket.Conn, method string, jobID int64) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var jobs []trueNASJob
		if err := c.call(ctx, conn, "core.get_jobs", []any{[]any{[]any{"id", "=", jobID}}}, &jobs); err != nil {
			return fmt.Errorf("observe TrueNAS %s job %d: %w", method, jobID, err)
		}
		state := ""
		for _, job := range jobs {
			if job.ID == jobID {
				state = job.State
			}
		}
		switch state {
		case "SUCCESS":
			return nil
		case "FAILED", "ABORTED":
			// Job errors can contain host details; report only the state.
			return fmt.Errorf("%w: %s job %d %s", errTrueNASJobFailed, method, jobID, strings.ToLower(state))
		case "":
			return fmt.Errorf("TrueNAS %s job %d is not visible to the deployer account", method, jobID)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("TrueNAS %s job %d did not finish: %w", method, jobID, ctx.Err())
		case <-ticker.C:
		}
	}
}

// waitAppRunning polls until a just-updated app leaves transitional states
// such as DEPLOYING; TrueNAS can report them while health checks start.
func waitAppRunning[T any](ctx context.Context, read func() (T, error), state func(T) string) (T, error) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		info, err := read()
		if err != nil {
			return info, err
		}
		switch s := state(info); s {
		case "RUNNING":
			return info, nil
		case "CRASHED", "STOPPED":
			return info, fmt.Errorf("TrueNAS app entered state %s", s)
		}
		select {
		case <-ctx.Done():
			return info, fmt.Errorf("TrueNAS app did not return to RUNNING: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// probeJobVisibility proves before CI is paused that this account can watch
// the jobs it starts, so a redeploy never runs blind.
func (c *TrueNASClient) probeJobVisibility(ctx context.Context, conn *websocket.Conn) error {
	var jobs []trueNASJob
	if err := c.call(ctx, conn, "core.get_jobs", []any{[]any{[]any{"id", "=", -1}}}, &jobs); err != nil {
		return fmt.Errorf("deployer account cannot observe TrueNAS jobs (core.get_jobs): %w", err)
	}
	return nil
}

// callerRoles returns the authenticated account's roles. TrueNAS 25.10
// reports them under privilege.roles; older builds used a top-level field.
func (c *TrueNASClient) callerRoles(ctx context.Context, conn *websocket.Conn) (map[string]bool, error) {
	var me struct {
		Roles     roleSet `json:"roles"`
		Privilege struct {
			Roles roleSet `json:"roles"`
		} `json:"privilege"`
	}
	if err := c.call(ctx, conn, "auth.me", []any{}, &me); err != nil {
		return nil, fmt.Errorf("query TrueNAS service account roles: %w", err)
	}
	roles := map[string]bool{}
	for _, role := range append(me.Roles, me.Privilege.Roles...) {
		roles[strings.TrimSpace(role)] = true
	}
	return roles, nil
}

// roleSet decodes a TrueNAS role collection. TrueNAS 25.10 serialises the
// session's Python role set as a single-key {"$set": [...]} object; older
// builds sent a plain list. Every other shape, including a $set object with
// sibling keys, fails closed so no role can be granted by a malformed reply.
type roleSet []string

func (r *roleSet) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		*r = nil
		return nil
	}
	// A token parser, unlike map/slice decoding, sees duplicate keys and
	// null members, so neither can smuggle a role through.
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("unsupported TrueNAS roles encoding: %w", err)
	}
	var list []string
	switch tok {
	case json.Delim('['):
		if list, err = strictStringArrayBody(dec); err != nil {
			return err
		}
	case json.Delim('{'):
		key, err := dec.Token()
		if err != nil || key != "$set" {
			return fmt.Errorf("unsupported TrueNAS roles object; only {\"$set\": [...]} is accepted")
		}
		if open, err := dec.Token(); err != nil || open != json.Delim('[') {
			return errors.New("unsupported TrueNAS $set roles encoding: expected an array")
		}
		if list, err = strictStringArrayBody(dec); err != nil {
			return err
		}
		if end, err := dec.Token(); err != nil || end != json.Delim('}') {
			return errors.New("unsupported TrueNAS roles object: $set must be its only key")
		}
	default:
		return errors.New("unsupported TrueNAS roles encoding")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unsupported TrueNAS roles encoding: trailing data")
	}
	*r = list
	return nil
}

// strictStringArrayBody reads array members after '[' through ']' and
// rejects anything that is not a JSON string.
func strictStringArrayBody(dec *json.Decoder) ([]string, error) {
	list := []string{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("unsupported TrueNAS roles encoding: %w", err)
		}
		if tok == json.Delim(']') {
			return list, nil
		}
		role, ok := tok.(string)
		if !ok {
			return nil, errors.New("unsupported TrueNAS roles encoding: roles must be strings")
		}
		list = append(list, role)
	}
}
