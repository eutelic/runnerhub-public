package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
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

// Name returns the role as it is written in the configuration, or "" for none.
func (r Role) Name() string {
	switch r {
	case RoleViewer:
		return "viewer"
	case RoleOperator:
		return "operator"
	case RoleAdmin:
		return "admin"
	case RoleScaler:
		return "scaler"
	}
	return ""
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
	// PublicURL is the address people open the dashboard at. Its origin may
	// send requests that change something even if a proxy rewrites Host.
	PublicURL string
}

type Manager struct {
	keys            map[[32]byte]Principal
	trustOIDC       bool
	oidcClientCAs   *x509.CertPool
	browser         SessionAuthenticator
	paired          func(string) (Principal, bool)
	workerApprovals *WorkerApprovalStore
	localAdmin      bool
	crossOrigin     *http.CrossOriginProtection
	refusalLoggedAt [refusals]atomic.Int64 // see logLocalRefusal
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
		crossOrigin:     http.NewCrossOriginProtection(),
	}
	if strings.TrimSpace(c.PublicURL) != "" {
		if err := m.crossOrigin.AddTrustedOrigin(OriginOf(c.PublicURL)); err != nil {
			log.Print("auth: RUNNERHUB_PUBLIC_URL is not one http(s) address, so it does not help to recognize the dashboard's own requests. Use the address you open, without wildcards, and write a name with non-ASCII letters in its xn-- form")
		}
	}
	for k, p := range c.APIKeys {
		if strings.TrimSpace(k) == "" || !isValidRole(p.Role) {
			continue
		}
		m.keys[sha256.Sum256([]byte(k))] = p
	}
	return m
}

// LocalAdmin reports whether loopback callers are admins without a credential,
// because no way to authenticate is configured.
func (m *Manager) LocalAdmin() bool { return m.localAdmin }

// bearer returns the fields of an Authorization header with the Bearer scheme,
// or nil. Such a request is authenticated by its token alone.
func bearer(r *http.Request) []string {
	authorization := strings.Fields(r.Header.Get("Authorization"))
	if len(authorization) > 0 && strings.EqualFold(authorization[0], "Bearer") {
		return authorization
	}
	return nil
}

// Method is how a request was authenticated.
type Method string

const (
	MethodKey    Method = "key"    // an API key
	MethodDevice Method = "device" // a paired MCP device
	MethodLocal  Method = "local"  // no credential, in keyless mode
	MethodProxy  Method = "proxy"  // a trusted sign-in proxy
	MethodGitHub Method = "github" // a GitHub session
)

func (m *Manager) Authenticate(r *http.Request) (Principal, error) {
	p, _, err := m.Identify(r)
	return p, err
}

// Identify is Authenticate that also says how.
func (m *Manager) Identify(r *http.Request) (Principal, Method, error) {
	refused := errors.New("invalid api credential")
	if m == nil {
		return Principal{}, "", errors.New("authentication is not configured")
	}
	if authorization := bearer(r); authorization != nil {
		if len(authorization) != 2 {
			return Principal{}, "", refused
		}
		p, err := m.authenticateBearer(authorization[1])
		if err != nil {
			return Principal{}, "", err
		}
		if p.MCP {
			return p, MethodDevice, nil
		}
		return p, MethodKey, nil
	}
	if m.localAdmin {
		reason := localRefusal(r)
		if reason == notRefused {
			return Principal{Name: "local", Role: RoleAdmin}, MethodLocal, nil
		}
		m.logLocalRefusal(reason, r)
	}
	if m.trustOIDC && m.trustedOIDCTransport(r) {
		if u := strings.TrimSpace(r.Header.Get("X-RunnerHub-User")); u != "" {
			role := parseRole(r.Header.Get("X-RunnerHub-Role"))
			if role == RoleNone {
				role = RoleViewer
			}
			return Principal{Name: u, Role: role}, MethodProxy, nil
		}
	}
	if m.browser != nil {
		if p, ok := m.browser(r); ok && isValidRole(p.Role) {
			return p, MethodGitHub, nil
		}
	}

	return Principal{}, "", refused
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
		// A browser adds every other credential by itself, also to requests
		// that another website makes it send.
		if bearer(r) == nil && m.fromAnotherSite(r) {
			if m.localAdmin {
				m.logLocalRefusal(refusedOtherSite, r)
			}
			http.Error(w, crossSiteRefusal, http.StatusForbidden)
			return
		}

		p, err := m.Authenticate(r)
		if err != nil {
			http.Error(w, signInRefusal, http.StatusUnauthorized)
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

// The refusals are the same in every mode. Saying that this RunnerHub is in
// keyless mode would tell an outsider that a forged Host may let them in, so
// only the log does.
const (
	signInRefusal = "unauthorized: sign in, or send an API key as a Bearer token. " +
		"If you run this RunnerHub and set up no way to sign in, its log says what to do."
	crossSiteRefusal = "RunnerHub refused this change because the browser sent it from another web address. " +
		"If you were using the RunnerHub dashboard through a reverse proxy, let the proxy pass on the original Host header, " +
		"or set RUNNERHUB_PUBLIC_URL to the address you open. " +
		"If you set up no way to sign in, set RUNNERHUB_API_KEYS first."
)

// refusal is why keyless mode refused a request.
type refusal int

const (
	notRefused refusal = iota
	refusedOtherMachine
	refusedForwarded
	refusedHostName
	refusedOtherSite
	refusals // the number of values above
)

// logLocalRefusal tells the operator why keyless mode refused r. Anyone can
// cause it, so it logs each reason at most once a minute. Counting reasons
// apart keeps constant requests of one kind from hiding the others.
func (m *Manager) logLocalRefusal(why refusal, r *http.Request) {
	now := time.Now().Unix()
	last := m.refusalLoggedAt[why].Load()
	if now-last < 60 || !m.refusalLoggedAt[why].CompareAndSwap(last, now) {
		return
	}
	var reason string
	switch why {
	case refusedOtherMachine:
		reason = "it came from another machine"
	case refusedForwarded:
		reason = "a reverse proxy forwarded it"
	case refusedHostName:
		reason = fmt.Sprintf("it was addressed to %.100q", hostName(r))
	case refusedOtherSite:
		reason = "a browser sent it from another web address, or a proxy replaced the host name"
	}
	log.Printf("auth: refused a request because %s. No way to sign in is configured, so RunnerHub only accepts requests made on its own machine to localhost or a loopback IP. "+
		"Open it at such an address there, or set RUNNERHUB_API_KEYS, which every use through a proxy or from another machine needs", reason)
}

// fromAnotherSite reports whether a browser sent r, which may change something,
// from a page that is not this dashboard. Clients that are not browsers send
// neither Origin nor Sec-Fetch-Site and pass.
func (m *Manager) fromAnotherSite(r *http.Request) bool {
	if r.Host == "" {
		// CrossOriginProtection takes the Origin "null" for a match.
		r = r.WithContext(r.Context())
		r.Host = "no-host.invalid"
	}
	return m.crossOrigin.Check(r) != nil
}

var asciiHost = regexp.MustCompile(`^[a-z0-9._-]+$`)

// OriginOf returns the origin of an http(s) URL as browsers write it, without
// a default port, or "" if no browser would send it.
func OriginOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() && ip.Zone() == "" {
		host = "[" + ip.String() + "]"
	} else if !asciiHost.MatchString(host) {
		return ""
	}
	if port != "" && !(u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80") {
		host += ":" + port
	}
	return u.Scheme + "://" + host
}

// localRefusal says why keyless mode refuses r, or notRefused to accept it. It
// refuses requests from other machines, and loopback requests that show they
// were not made by a program on this machine: those a web page in a local
// browser can send (cross-site, or for a host name that was made to resolve to
// loopback), and those a reverse proxy forwards for another host name or with
// forwarding headers. It cannot recognize every proxy. One that sends Host: localhost, its
// own upstream address, or whatever the visitor chose, and adds no forwarding
// header, makes its visitors admins.
func localRefusal(r *http.Request) refusal {
	if !remoteIsLoopback(r.RemoteAddr) {
		return refusedOtherMachine
	}
	for name := range r.Header {
		if name == "Forwarded" || strings.HasPrefix(name, "X-Forwarded-") {
			return refusedForwarded
		}
	}
	host := hostName(r)
	if ip := net.ParseIP(strings.Trim(host, "[]")); host != "" && !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return refusedHostName
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return refusedOtherSite
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if u, err := url.Parse(origin); err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return refusedOtherSite
		}
	}
	return notRefused
}

// hostName returns the name or IP r was addressed to, without the port.
func hostName(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.Host); err == nil {
		return host
	}
	return r.Host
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
