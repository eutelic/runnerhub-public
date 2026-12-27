package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

type jitConfigValidationError struct {
	status int
	err    error
}

func (e *jitConfigValidationError) Error() string { return e.err.Error() }
func (e *jitConfigValidationError) Unwrap() error { return e.err }

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*f = flexInt64(v)
		return nil
	}
	var v int64
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type flexBool bool

func (f *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = false
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = false
			return nil
		}
		v, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		*f = flexBool(v)
		return nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		*f = flexBool(b)
		return nil
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil && (n == 0 || n == 1) {
		*f = flexBool(n == 1)
		return nil
	}
	return fmt.Errorf("invalid boolean value %s", string(trimmed))
}

type jitRunnerPayload struct {
	Ephemeral    flexBool        `json:"-"`
	EphemeralRaw json.RawMessage `json:"ephemeral"`
	AgentID      flexInt64       `json:"agentId"`
	AgentName    string          `json:"agentName"`
	PoolID       flexInt64       `json:"poolId"`
	GitHubURL    string          `json:"gitHubUrl"`
	ScaleSetName string          `json:"runnerScaleSetName"`
}

func decodeBase64Payload(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty base64 payload")
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return decoded, nil
	}
	return base64.RawStdEncoding.DecodeString(trimmed)
}

func decodeScaleWorkerJITRunner(encoded string) (jitRunnerPayload, error) {
	outerBytes, err := decodeBase64Payload(encoded)
	if err != nil {
		return jitRunnerPayload{}, errors.New("jitConfig must be valid base64")
	}
	var files map[string]string
	if err := json.Unmarshal(outerBytes, &files); err != nil {
		return jitRunnerPayload{}, errors.New("jitConfig must decode to a JSON object")
	}
	runnerEncoded := strings.TrimSpace(files[".runner"])
	if runnerEncoded == "" {
		return jitRunnerPayload{}, errors.New("jitConfig is missing .runner configuration")
	}
	runnerBytes, err := decodeBase64Payload(runnerEncoded)
	if err != nil {
		return jitRunnerPayload{}, errors.New("jitConfig .runner must be valid base64")
	}
	runnerBytes = bytes.TrimPrefix(runnerBytes, []byte("\xef\xbb\xbf"))
	var runner jitRunnerPayload
	if err := json.Unmarshal(runnerBytes, &runner); err != nil {
		return jitRunnerPayload{}, errors.New("jitConfig .runner must be valid JSON")
	}
	if len(runner.EphemeralRaw) > 0 {
		var ephemeral flexBool
		if err := json.Unmarshal(runner.EphemeralRaw, &ephemeral); err == nil {
			runner.Ephemeral = ephemeral
		}
	}
	return runner, nil
}

func validateScaleWorkerJITConfig(pool core.RunnerPool, in createScaleWorkerRequest) *jitConfigValidationError {
	runner, err := decodeScaleWorkerJITRunner(in.JITConfig)
	if err != nil {
		return &jitConfigValidationError{status: http.StatusBadRequest, err: err}
	}
	if pool.Scope.Kind == core.ScopeOrganization && (in.GitHubRunnerID <= 0 || pool.RunnerGroupID <= 0) {
		return &jitConfigValidationError{status: http.StatusForbidden, err: errors.New("organization jitConfig requires a positive githubRunnerId and runnerGroupId")}
	}
	if in.Warm && !bool(runner.Ephemeral) {
		return &jitConfigValidationError{status: http.StatusForbidden, err: errors.New("warm runners require an ephemeral JIT registration")}
	}
	if strings.TrimSpace(runner.AgentName) != strings.TrimSpace(in.RunnerName) {
		return &jitConfigValidationError{
			status: http.StatusForbidden,
			err:    errors.New("jitConfig runnerName does not match requested runnerName"),
		}
	}
	if in.GitHubRunnerID > 0 && int64(runner.AgentID) != in.GitHubRunnerID {
		return &jitConfigValidationError{
			status: http.StatusForbidden,
			err:    fmt.Errorf("jitConfig agentId %d does not match requested githubRunnerId %d", runner.AgentID, in.GitHubRunnerID),
		}
	}
	// Repository scale sets have no selectable runner group (the listener
	// resolves GitHub's default group), so only org/untrusted pools are strict;
	// this mirrors listenerMatchesPool.
	if pool.Scope.Kind != core.ScopeRepository && pool.RunnerGroupID > 0 && int64(runner.PoolID) != pool.RunnerGroupID {
		return &jitConfigValidationError{
			status: http.StatusForbidden,
			err:    fmt.Errorf("jitConfig runnerGroupId %d does not match pool runnerGroupId %d", runner.PoolID, pool.RunnerGroupID),
		}
	}
	if err := validateJITBinding(runner, pool); err != nil {
		return &jitConfigValidationError{status: http.StatusForbidden, err: err}
	}
	// Two scale sets can share an organization and group. The manager
	// includes the pool ID in the name it asks GitHub to register.
	if pool.Scope.Kind == core.ScopeOrganization {
		suffix, ok := strings.CutPrefix(runner.AgentName, "runnerhub-"+pool.ID+".")
		if pool.ID == "" || !ok || suffix == "" || strings.Contains(suffix, ".") {
			return &jitConfigValidationError{status: http.StatusForbidden, err: errors.New("jitConfig runnerName does not identify the organization pool")}
		}
	}
	return nil
}

// validateJITBinding ties a registration to the pool. GitHub's scale-set JIT
// payload names its scale set but carries no gitHubUrl, so the URL is checked
// only when present. Its server URLs name an opaque tenant, which cannot be
// compared with the pool. Without a gitHubUrl the payload cannot show which repository or
// organization issued it: that rests on the listener's own GitHub credentials,
// the runner ID and name above, and the scope check in scaleAdmission.
func validateJITBinding(runner jitRunnerPayload, pool core.RunnerPool) error {
	if name := strings.TrimSpace(runner.ScaleSetName); name != "" {
		// A statically configured listener names its own scale set, and older
		// repository pools recorded none, so there may be nothing to compare.
		if want := strings.TrimSpace(pool.ScaleSetName); want != "" && !strings.EqualFold(name, want) {
			return fmt.Errorf("jitConfig scale set %q does not match pool scale set %q", name, want)
		}
	} else if strings.TrimSpace(runner.GitHubURL) == "" {
		return errors.New("jitConfig identifies neither a scale set nor a GitHub scope")
	}
	if strings.TrimSpace(runner.GitHubURL) == "" {
		return nil
	}
	return validateJITGitHubScope(runner.GitHubURL, pool.Scope)
}

func validateJITGitHubScope(rawURL string, scope core.GitHubScope) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || strings.TrimSpace(u.Host) == "" {
		return errors.New("jitConfig gitHubUrl must be a valid https URL")
	}
	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath == "" {
		return errors.New("jitConfig gitHubUrl is missing scope path")
	}
	segments := strings.Split(trimmedPath, "/")
	switch scope.Kind {
	case core.ScopeRepository:
		// The host is not compared: a listener may register with GitHub
		// Enterprise Server, and only the listener knows its address.
		if len(segments) != 2 || !strings.EqualFold(segments[0], scope.Owner) || !strings.EqualFold(segments[1], scope.Repository) {
			return fmt.Errorf("jitConfig scope %q does not match pool repository %s/%s", trimmedPath, scope.Owner, scope.Repository)
		}
	case core.ScopeOrganization:
		if !strings.EqualFold(u.Host, "github.com") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
			return errors.New("organization jitConfig must use the verified github.com registration URL")
		}
		if !strings.EqualFold(strings.TrimSuffix(u.Path, "/"), "/"+scope.Owner) {
			return errors.New("jitConfig scope does not match pool organization")
		}
	default:
		return fmt.Errorf("unsupported pool scope kind %q", scope.Kind)
	}
	return nil
}
