package githubrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	defaultAPIVersion = "2026-03-10"
	// olderAPIVersion is the only one GitHub lists for Enterprise Server 3.19
	// and 3.20. Everything RunnerHub sends or reads is the same in both.
	olderAPIVersion = "2022-11-28"
)

// APIVersionError reports an Enterprise Server that refused every REST API
// version RunnerHub can use. The refused request had no effect.
type APIVersionError struct{ Host string }

func (e *APIVersionError) Error() string {
	return fmt.Sprintf("the GitHub server %s does not support the REST API versions RunnerHub uses (%s and %s): upgrade it to GitHub Enterprise Server 3.19 or later, or update RunnerHub if the server is newer",
		e.Host, defaultAPIVersion, olderAPIVersion)
}

// apiVersionFailure returns the diagnostic for an APIVersionError in err, or nil.
func apiVersionFailure(err error) *QueueFailure {
	var refused *APIVersionError
	if !errors.As(err, &refused) {
		return nil
	}
	return &QueueFailure{Code: "github-api-version", Message: refused.Error()}
}

// withAPIVersions lets client fall back to the older API version on an
// Enterprise Server. A client for github.com is returned unchanged.
func withAPIVersions(client *http.Client, base *url.URL) *http.Client {
	if strings.EqualFold(base.Hostname(), "api.github.com") {
		return client
	}
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	wrapped := *client
	wrapped.Transport = &apiVersionTransport{next: next, base: base}
	return &wrapped
}

// apiVersionTransport sends the version the server last accepted and tries the
// other one when the server refuses it, so it also recovers after an upgrade.
type apiVersionTransport struct {
	next     http.RoundTripper
	base     *url.URL
	accepted atomic.Pointer[string]
}

func (t *apiVersionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != t.base.Host {
		return t.next.RoundTrip(req) // A redirect left the server.
	}
	versions := []string{defaultAPIVersion, olderAPIVersion}
	if accepted := t.accepted.Load(); accepted != nil && *accepted == olderAPIVersion {
		slices.Reverse(versions)
	}
	for i, version := range versions {
		attempt := req.Clone(req.Context())
		attempt.Header.Set("X-GitHub-Api-Version", version)
		if i > 0 && req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				break
			}
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			attempt.Body = body
		}
		resp, err := t.next.RoundTrip(attempt)
		if err != nil {
			return nil, err
		}
		if !t.refusedVersion(req, resp, version) {
			if i > 0 {
				t.accepted.Store(&version)
			}
			return resp, nil
		}
		_ = resp.Body.Close()
	}
	return nil, &APIVersionError{Host: t.base.Host}
}

// refusedVersion reports that the server turned the request down because of its
// API version, and so did nothing. GitHub documents 400 for an unknown version
// and 410 for a retired one. Both have other causes too, so either the answer
// must name the version header or the server's own list must lack the version.
func (t *apiVersionTransport) refusedVersion(req *http.Request, resp *http.Response, version string) bool {
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusGone {
		return false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if strings.Contains(strings.ToLower(string(raw)), "x-github-api-version") {
		return true
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
	supported := t.supportedVersions(req.Context(), req.Header.Get("Authorization"))
	return len(supported) > 0 && !slices.Contains(supported, version)
}

// supportedVersions asks the server for its list. It returns nil when there is
// no usable answer.
func (t *apiVersionTransport) supportedVersions(ctx context.Context, authorization string) []string {
	endpoint, err := apiEndpoint(t.base, "/versions")
	if err != nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var versions []string
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&versions) != nil {
		return nil
	}
	return versions
}
