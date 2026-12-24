package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
)

type Role int

const (
	RoleNone Role = iota
	RoleViewer
	RoleOperator
	RoleAdmin
	// RoleScaler is intentionally outside the viewer/operator/admin ordering.
	// Middleware handles it through an explicit endpoint allowlist.
	RoleScaler
)

type Principal struct {
	// ID identifies the paired MCP grant by its immutable request ID.
	ID          string `json:"-"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Role        Role   `json:"role"`
	MCP         bool   `json:"-"`
	// Granted marks a GitHub sign-in admitted by an access grant. It carries
	// Role but never the owner's authority, even with RoleAdmin.
	Granted bool `json:"-"`
}

// WithPrincipal attaches p to ctx for downstream authorization checks.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

func isValidRole(r Role) bool {
	return r == RoleViewer || r == RoleOperator || r == RoleAdmin || r == RoleScaler
}

func roleRank(r Role) (int, bool) {
	switch r {
	case RoleViewer:
		return 1, true
	case RoleOperator:
		return 2, true
	case RoleAdmin:
		return 3, true
	default:
		return 0, false
	}
}

// AtLeast reports whether r holds at least the hierarchical role min.
// RoleScaler is non-hierarchical and only satisfies RoleScaler itself, never
// viewer, operator, or admin checks.
func (r Role) AtLeast(min Role) bool {
	if min == RoleScaler {
		return r == RoleScaler
	}
	rank, ok := roleRank(r)
	minRank, okMin := roleRank(min)
	return ok && okMin && rank >= minRank
}

// IsAdmin reports whether r has administrative privileges.
func (r Role) IsAdmin() bool {
	return r == RoleAdmin
}

// AtLeast reports whether p holds at least the hierarchical role min.
func (p Principal) AtLeast(min Role) bool {
	return p.Role.AtLeast(min)
}

// IsAdmin reports whether p holds administrative privileges and is not a
// paired MCP credential.
func (p Principal) IsAdmin() bool {
	return !p.MCP && p.Role.IsAdmin()
}

// CanActAsOwner reports whether p may take actions reserved for the owner: the
// owner's own session or another admin credential, but never an access grant.
func (p Principal) CanActAsOwner() bool {
	return p.IsAdmin() && !p.Granted
}

type SessionAuthenticator func(*http.Request) (Principal, bool)

type Config struct {
	APIKeys              map[string]Principal
	TrustOIDCHeaders     bool
	OIDCProxyClientCAs   *x509.CertPool
	SessionAuthenticator SessionAuthenticator
	PairedAuthenticator  func(string) (Principal, bool)
	WorkerApprovals      *WorkerApprovalStore
}

type Manager struct {
	keys            map[[32]byte]Principal
	trustOIDC       bool
	oidcClientCAs   *x509.CertPool
	browser         SessionAuthenticator
	paired          func(string) (Principal, bool)
	workerApprovals *WorkerApprovalStore
	localAdmin      bool
}

type ctxKey struct{}
type oidcProxyCtxKey struct{}

// WithTrustedOIDCProxy marks a request context as arriving over a
// permission-restricted OIDC reverse-proxy Unix socket.
func WithTrustedOIDCProxy(ctx context.Context) context.Context {
	return context.WithValue(ctx, oidcProxyCtxKey{}, true)
}

// IsTrustedOIDCProxy reports whether the request arrived over the
// permission-restricted OIDC reverse-proxy Unix socket.
func IsTrustedOIDCProxy(ctx context.Context) bool {
	trusted, _ := ctx.Value(oidcProxyCtxKey{}).(bool)
	return trusted
}

func New(c Config) *Manager {
	approvals := c.WorkerApprovals
	if approvals == nil {
		approvals = NewWorkerApprovalStore()
	}
	m := &Manager{
		keys:            map[[32]byte]Principal{},
		trustOIDC:       c.TrustOIDCHeaders,
		oidcClientCAs:   c.OIDCProxyClientCAs,
		browser:         c.SessionAuthenticator,
		paired:          c.PairedAuthenticator,
		workerApprovals: approvals,
		localAdmin:      len(c.APIKeys) == 0 && !c.TrustOIDCHeaders && c.SessionAuthenticator == nil,
	}
	for k, p := range c.APIKeys {
		if strings.TrimSpace(k) == "" || !isValidRole(p.Role) {
			continue
		}
		m.keys[sha256.Sum256([]byte(k))] = p
	}
	return m
}

func (m *Manager) Authenticate(r *http.Request) (Principal, error) {
	if m == nil {
		return Principal{}, errors.New("authentication is not configured")
	}
	authorization := strings.Fields(r.Header.Get("Authorization"))
	if len(authorization) > 0 && strings.EqualFold(authorization[0], "Bearer") {
		if len(authorization) != 2 {
			return Principal{}, errors.New("invalid api credential")
		}
		return m.authenticateBearer(authorization[1])
	}
	if m.localAdmin && remoteIsLoopback(r.RemoteAddr) {
		return Principal{Name: "local", Role: RoleAdmin}, nil
	}
	if m.trustOIDC && m.trustedOIDCTransport(r) {
		if u := strings.TrimSpace(r.Header.Get("X-RunnerHub-User")); u != "" {
			role := parseRole(r.Header.Get("X-RunnerHub-Role"))
			if role == RoleNone {
				role = RoleViewer
			}
			return Principal{Name: u, Role: role}, nil
		}
	}
	if m.browser != nil {
		if p, ok := m.browser(r); ok && isValidRole(p.Role) {
			return p, nil
		}
	}

	return Principal{}, errors.New("invalid api credential")
}

func (m *Manager) authenticateBearer(token string) (Principal, error) {
	if token != "" && m.paired != nil {
		if p, ok := m.paired(token); ok {
			return p, nil
		}
	}
	sum := sha256.Sum256([]byte(token))
	for key, p := range m.keys {
		if subtle.ConstantTimeCompare(sum[:], key[:]) == 1 {
			return p, nil
		}
	}
	return Principal{}, errors.New("invalid api credential")
}

func (m *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path == "/api/v1/mcp/pair/status" && r.Method == http.MethodGet) ||
			(r.URL.Path == "/api/v1/mcp/pair/request" && r.Method == http.MethodPost) ||
			r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/api/v1/agent/") || !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}

		p, err := m.Authenticate(r)
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if p.Role == RoleScaler {
			if !scalerAllowed(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
			return
		}

		if p.MCP && !mcpAllowed(r, p.Role) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if p.MCP && r.Method == http.MethodPost {
			if poolID, ok := mcpWorkerStartPoolID(r.URL.Path); ok {
				if !m.verifyMCPWorkerApproval(w, r, p.ID, poolID) {
					return
				}
			}
		}
		need := RoleViewer
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			need = RoleOperator
		}
		if !p.AtLeast(need) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

func scalerAllowed(r *http.Request) bool {
	path := r.URL.Path
	if r.Method == http.MethodGet {
		if path == "/api/v1/pools" || path == "/api/v1/workers" || path == "/api/v1/scalesets/configs" {
			return true
		}
		const prefix = "/api/v1/pools/"
		const healthSuffix = "/health"
		if strings.HasPrefix(path, prefix) && strings.HasSuffix(path, healthSuffix) {
			poolID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), healthSuffix)
			return poolID != "" && !strings.Contains(poolID, "/")
		}
		return false
	}
	if r.Method != http.MethodPost {
		return false
	}
	if path == "/api/v1/scale-events" || path == "/api/v1/scalesets/status" {
		return true
	}
	const prefix = "/api/v1/pools/"
	if poolPath, ok := strings.CutPrefix(path, prefix); ok {
		poolID, endpoint, _ := strings.Cut(poolPath, "/")
		return poolID != "" && (endpoint == "scale-workers" || endpoint == "scale-admission")
	}
	return false
}

func PrincipalFrom(ctx context.Context) Principal {
	if p, ok := ctx.Value(ctxKey{}).(Principal); ok {
		return p
	}
	return Principal{Name: "system", Role: RoleNone}
}

func parseRole(v string) Role {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "admin":
		return RoleAdmin
	case "operator":
		return RoleOperator
	case "viewer":
		return RoleViewer
	case "scaler":
		return RoleScaler
	default:
		return RoleNone
	}
}

func ParseKeys(spec string) map[string]Principal {
	out := map[string]Principal{}
	for _, part := range strings.Split(spec, ",") {
		fields := strings.SplitN(part, ":", 3)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSpace(fields[0])
		role := parseRole(fields[1])
		if key == "" || role == RoleNone {
			continue
		}
		name := "api"
		if len(fields) == 3 && strings.TrimSpace(fields[2]) != "" {
			name = strings.TrimSpace(fields[2])
		}
		out[key] = Principal{Name: name, Role: role}
	}
	return out
}

func (m *Manager) WorkerApprovals() *WorkerApprovalStore {
	if m == nil {
		return nil
	}
	return m.workerApprovals
}

func (m *Manager) trustedOIDCTransport(r *http.Request) bool {
	if trusted, _ := r.Context().Value(oidcProxyCtxKey{}).(bool); trusted {
		return true
	}
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return false
	}
	if m.oidcClientCAs == nil {
		return true
	}
	cert := r.TLS.VerifiedChains[0][0]
	opts := x509.VerifyOptions{
		Roots:         m.oidcClientCAs,
		Intermediates: x509.NewCertPool(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	for _, chainCert := range r.TLS.VerifiedChains[0][1:] {
		opts.Intermediates.AddCert(chainCert)
	}
	_, err := cert.Verify(opts)
	return err == nil
}

func (m *Manager) verifyMCPWorkerApproval(w http.ResponseWriter, r *http.Request, ownerID, poolID string) bool {
	token := strings.TrimSpace(r.Header.Get(MCPWorkerApprovalHeader))
	if token == "" || m.workerApprovals == nil {
		http.Error(w, "worker start approval required", http.StatusForbidden)
		return false
	}
	var rawBody []byte
	if r.Body != nil {
		var err error
		rawBody, err = io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
		if err != nil || len(rawBody) > 64<<10 {
			http.Error(w, "invalid worker start request", http.StatusBadRequest)
			return false
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(rawBody))
	}
	var req struct {
		Repository string `json:"repository"`
		Workflow   string `json:"workflow"`
		Public     bool   `json:"public"`
	}
	if len(bytes.TrimSpace(rawBody)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid worker start request", http.StatusBadRequest)
			return false
		}
		if _, err := dec.Token(); err != io.EOF {
			http.Error(w, "invalid worker start request", http.StatusBadRequest)
			return false
		}
	}
	// Validate and canonicalize exactly as approval creation does, then hand
	// the canonical values to the worker handler so what was approved is what
	// is created.
	canonPool, repo, workflow, err := CanonicalWorkerStart(poolID, req.Repository, req.Workflow)
	if err != nil || canonPool != poolID {
		http.Error(w, "invalid worker start request", http.StatusBadRequest)
		return false
	}
	digest := WorkerStartRequestDigest(canonPool, repo, workflow, req.Public)
	if !m.workerApprovals.Consume(token, ownerID, canonPool, digest) {
		http.Error(w, "worker start approval is invalid, expired, or does not match request", http.StatusForbidden)
		return false
	}
	canonical, err := json.Marshal(struct {
		Repository string `json:"repository"`
		Workflow   string `json:"workflow"`
		Public     bool   `json:"public"`
	}{repo, workflow, req.Public})
	if err != nil {
		http.Error(w, "invalid worker start request", http.StatusBadRequest)
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(canonical))
	r.ContentLength = int64(len(canonical))
	return true
}

func remoteIsLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// mcpAllowed prevents a paired operator credential from becoming a general API
// operator credential. This is enforced server-side before route dispatch.
func mcpAllowed(r *http.Request, role Role) bool {
	switch {
	case r.Method == http.MethodGet:
		return mcpGETAllowed(r.URL.Path)
	case r.Method == http.MethodPost && role == RoleOperator:
		return mcpOperatorPOSTAllowed(r.URL.Path)
	default:
		return false
	}
}

func mcpGETAllowed(path string) bool {
	return mcpExactGETAllowed(path) || mcpPoolHealthAllowed(path) ||
		mcpResourceGETAllowed(path) || mcpRepositoryCIEfficiencyAllowed(path)
}

func mcpExactGETAllowed(path string) bool {
	switch path {
	case "/api/v1/runtime-health", "/api/v1/pools", "/api/v1/hosts",
		"/api/v1/workers", "/api/v1/workers/history",
		"/api/v1/workers/progress", "/api/v1/scalesets/status",
		"/api/v1/fleet/versions", "/api/v1/maintenance", "/api/v1/fleet-alerts",
		"/api/v1/pools/health", "/api/v1/mcp/live-queue", "/api/v1/mcp/github-access",
		"/api/v1/mcp/hosts/resource-audit", "/api/v1/mcp/deployer/status",
		"/api/v1/latency":
		return true
	default:
		return false
	}
}

func mcpPoolHealthAllowed(path string) bool {
	if !strings.HasPrefix(path, "/api/v1/pools/") || !strings.HasSuffix(path, "/health") {
		return false
	}
	parts := strings.Split(path, "/")
	return len(parts) == 6 && parts[4] != "" && parts[5] == "health"
}

func mcpResourceGETAllowed(path string) bool {
	parts := strings.Split(path, "/")
	if len(parts) == 6 {
		return parts[1] == "api" && parts[2] == "v1" && parts[3] == "mcp" &&
			(parts[4] == "workers" || parts[4] == "worker-approvals") && parts[5] != ""
	}
	if len(parts) != 7 || parts[1] != "api" || parts[2] != "v1" || parts[3] != "mcp" || parts[5] == "" {
		return false
	}
	switch parts[4] {
	case "jobs", "hosts":
		return parts[6] == "diagnostics"
	case "pools":
		return parts[6] == "validation"
	default:
		return false
	}
}

func mcpRepositoryCIEfficiencyAllowed(path string) bool {
	parts := strings.Split(path, "/")
	return len(parts) == 7 && parts[1] == "api" && parts[2] == "v1" &&
		parts[3] == "repositories" && parts[4] != "" && parts[5] != "" && parts[6] == "ci-efficiency"
}

func mcpOperatorPOSTAllowed(path string) bool {
	if path == "/api/v1/mcp/worker-approvals" {
		return true
	}
	_, ok := mcpWorkerStartPoolID(path)
	return ok
}

func mcpWorkerStartPoolID(path string) (string, bool) {
	parts := strings.Split(path, "/")
	if len(parts) == 6 && parts[1] == "api" && parts[2] == "v1" &&
		parts[3] == "pools" && parts[4] != "" && parts[5] == "workers" {
		return parts[4], true
	}
	return "", false
}
