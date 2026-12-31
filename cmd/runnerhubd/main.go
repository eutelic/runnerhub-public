package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/alertwebhook"
	apihttp "github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/auth"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubappsetup"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/infraretry"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/ownerclaim"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/readiness"
	"github.com/eutelic/runnerhub/internal/reconcile"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/stuckjobs"
	"github.com/eutelic/runnerhub/internal/telemetry"
	webui "github.com/eutelic/runnerhub/web"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // Host schedules need time zones; the image has no zoneinfo files.
)

var version = "dev"

// reconcilerStallAfter exceeds the longest reconciler step, which can wait on
// several 30-second GitHub timeouts, so a GitHub outage never looks stalled.
const reconcilerStallAfter = 5 * time.Minute

func main() {
	runSubcommand(os.Args[1:])
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Before the database is opened, so a refused upgrade leaves it as it was.
	must(auth.CheckSecretLengths(os.Getenv))
	must(checkAPIKeys(os.Getenv("RUNNERHUB_API_KEYS")))
	owner, err := ownerclaim.ConfiguredOwner(os.Getenv("RUNNERHUB_GITHUB_OWNER"))
	must(err)
	enroll := mustEnv("RUNNERHUB_ENROLLMENT_TOKEN")
	agentSecret := mustEnv("RUNNERHUB_AGENT_SECRET")
	dbPath := env("RUNNERHUB_DB", "runnerhub.db")
	backups := newBackups(dbPath)
	historyRetention := historyRetentionEnv("RUNNERHUB_HISTORY_RETENTION_DAYS")
	st, closeStore, err := openStore(ctx, dbPath, backups)
	must(err)
	defer closeStore()
	hub, err := agenthub.New(st, enroll, agentSecret)
	must(err)
	metrics := &telemetry.Metrics{}
	appSlug := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_SLUG"))
	appClientID := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_CLIENT_ID"))
	if appClientID == "" {
		appClientID = strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_ISSUER"))
	}
	appIssuer := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_ID"))
	if appIssuer == "" {
		appIssuer = strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_ISSUER"))
	}
	clientSecret := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_CLIENT_SECRET"))
	publicURL := publicURLFrom(os.Getenv)
	// An App created from the dashboard (GitHub App manifest flow) is used
	// only when the environment configures none.
	appDir := strings.TrimSpace(os.Getenv("RUNNERHUB_GITHUB_APP_DIR"))
	envKey := envPrivateKey()
	savedKey := envKey
	// Same rule as the scale-set manager: any GitHub App value in the
	// environment disables the saved App, so partial configuration fails fast
	// in both processes instead of splitting credentials between them.
	dashboardApp := noGitHubAppConfigured(appIssuer, appClientID, appSlug, clientSecret, string(envKey)) && appDir != ""
	if noGitHubAppConfigured(appIssuer, appClientID, appSlug, clientSecret, string(envKey)) {
		appIssuer, appClientID, appSlug, clientSecret, savedKey = loadSavedApp(appDir, appIssuer, appClientID, appSlug, clientSecret)
	}
	gh, catalog, queueTokens := newGitHubBackend(appIssuer, appSlug, savedKey)
	// Setup mode: nothing about a GitHub App is configured yet, but the
	// dashboard can create one. Partial environment configuration still fails
	// fast below, exactly as before.
	appSetupMode := noGitHubAppConfigured(appIssuer, appClientID, appSlug, clientSecret, string(envKey)) && appDir != "" && publicURL != "" &&
		// Setup authorizes with an admin API key, and without API keys the
		// API trusts loopback callers, which a reverse proxy would expose.
		hasAdminKey(auth.ParseKeys(os.Getenv("RUNNERHUB_API_KEYS")))
	var githubBrowser *githubauth.Manager
	if !appSetupMode {
		githubBrowser = newGitHubBrowserAuth(appClientID, clientSecret, appSlug, publicURL, dbPath, appDir, owner, dashboardApp, queueTokens)
	}
	allowed, err := allowedImages()
	must(err)
	var cacheStore *cachepkg.Store
	if root := os.Getenv("RUNNERHUB_CACHE_DIR"); root != "" {
		cacheStore = &cachepkg.Store{Root: root, MaxBytes: int64Env("RUNNERHUB_CACHE_MAX_OBJECT_BYTES", 8<<30)}
	}
	grants, err := mcpaccess.New(filepath.Join(filepath.Dir(dbPath), "mcp_access.json"))
	must(err)
	var sessionAuth auth.SessionAuthenticator
	if githubBrowser != nil {
		sessionAuth = githubBrowser.Authenticate
	}
	deployerRoot := env("RUNNERHUB_DEPLOYER_BOOTSTRAP_ROOT", "/data/deployer-bootstrap")
	apiKeys, err := loadAPIKeys(os.Getenv, clientSecret, deployerRoot)
	must(err)
	authm, oidcClientCAs, oidcUnixSocket := buildAuthManager(grants, sessionAuth, apiKeys, publicURL)
	if githubBrowser != nil {
		githubBrowser.SetAdminAuthorizer(adminKeyAuthorizer(authm))
		githubBrowser.SetAccessAuditor(apihttp.AuditGitHubAccess(st))
	}
	var appSetup *githubappsetup.Manager
	if appSetupMode {
		appSetup = newAppSetup(appDir, publicURL, filepath.Join(authStateDir(dbPath), githubauth.OwnerFileName), owner, authm, stop)
	}
	trustedProxies, err := apihttp.ParseTrustedProxies(os.Getenv("RUNNERHUB_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Fatalf("RUNNERHUB_TRUSTED_PROXY_CIDRS: %v", err)
	}
	svc := &apihttp.Service{TrustedProxies: trustedProxies, Exposure: &githubrunner.ExposureStatus{}, Store: st, GitHub: gh, Catalog: catalog, GitHubAuth: githubBrowser, Hub: hub, Scheduler: scheduler.Scheduler{Store: st}, Policy: policy.Engine{AllowedImages: allowed, MaxResources: core.Resources{CPUMillis: 64000, MemoryBytes: 256 << 30}, RequirePinnedImages: boolEnv("RUNNERHUB_REQUIRE_PINNED_IMAGES", true), AllowPrivileged: boolEnv("RUNNERHUB_ALLOW_PRIVILEGED_WORKERS", false)}, Metrics: metrics, Auth: authm, MCP: grants, Cache: cacheStore, Static: webui.Handler(), MachineBootstrap: machinebootstrap.SSH{}, MachineBootstrapURL: publicURL, MachineAgentImage: env("RUNNERHUB_MACHINE_AGENT_IMAGE", "ghcr.io/eutelic/runnerhub-agent:latest"), AgentUpdateTargetImage: os.Getenv("RUNNERHUB_AGENT_UPDATE_IMAGE"), AgentUpdateTargetRevision: os.Getenv("RUNNERHUB_AGENT_UPDATE_REVISION"), AgentUpdateHelperImage: os.Getenv("RUNNERHUB_AGENT_UPDATE_HELPER_IMAGE"), AgentUpdateEnabled: boolEnv("RUNNERHUB_AGENT_UPDATE_ENABLED", false), ControlPlaneRevision: version, DeployerBootstrap: newDeployerBootstrap(deployerRoot), DeployerRoot: deployerRoot}
	if appSetup != nil {
		svc.GitHubAppSetup = appSetup
	}
	if dashboardApp && githubBrowser != nil {
		svc.FirstConnect = githubappsetup.FirstConnect{Dir: appDir}
	}
	if publishing, ok := gh.(githubrunner.PublicationRunsBackend); ok && svc.DeployerBootstrap != nil {
		go func() {
			ticker := time.NewTicker(90 * time.Second)
			defer ticker.Stop()
			for {
				if err := svc.DeployerBootstrap.AutoPublishOnce(ctx, publishing); err != nil && ctx.Err() == nil {
					log.Printf("automatic publisher redeploy check: %v", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	// Idle sleep must not suspend this machine. In a container this needs the
	// host's machine-id file.
	svc.MachineFingerprints = agent.CollectMachineFingerprints(os.DirFS("/"), agent.MachineFingerprintOptions{MachineIDFile: os.Getenv("RUNNERHUB_MACHINE_ID_FILE")}).Fingerprints
	svc.WakeTimeout = durationEnv("RUNNERHUB_WAKE_TIMEOUT", core.DefaultWakeTimeout)
	svc.AutoWakeCooldown = durationEnv("RUNNERHUB_AUTO_WAKE_COOLDOWN", core.DefaultAutoWakeCooldown)
	svc.OwnerOnlyEnrollment, err = apihttp.ParseHostEnrollment(os.Getenv("RUNNERHUB_HOST_ENROLLMENT"))
	must(err)
	svc.AdmissionFairness = boolEnv("RUNNERHUB_ADMISSION_FAIRNESS", false)
	svc.HistoryRetention = historyRetention
	if boolEnv("RUNNERHUB_RUNNER_VERSION_CHECK", true) {
		svc.RunnerVersionWatch = newRunnerVersionWatch(gh, dbPath)
	}
	hub.SetResultHandler(svc.HandleAgentResult)
	// Deferred after st.Close, so it runs first.
	defer startAlertWebhook(ctx, svc, st, publicURL)()
	go svc.RunFleetAlertMonitor(ctx, time.Minute)
	go svc.RunAutoWake(ctx)
	go svc.RunIdleSleep(ctx)
	go svc.RunRunnerVersionWatch(ctx)
	go backups.Run(ctx, st)
	go svc.RunWorkerQueueBackfill(ctx)
	go svc.RunInstallationRecovery(ctx)
	go svc.RunRepositoryIDBackfill(ctx)
	if err := svc.RecoverAgentUpdates(ctx); err != nil {
		log.Printf("agent update recovery could not inspect durable operations: %v", err)
	}
	ready := readiness.New(st.ProbeReadWrite)
	svc.Readiness = ready
	rec := &reconcile.Reconciler{
		Progress:              ready.Loop("reconciler", reconcilerStallAfter),
		Store:                 st,
		GitHub:                gh,
		Catalog:               catalog,
		Exposure:              svc.Exposure,
		Hub:                   hub,
		Interval:              15 * time.Second,
		HostLostAfter:         durationEnv("RUNNERHUB_HOST_LOST_AFTER", 0),
		AuditRetention:        retentionDaysEnv("RUNNERHUB_AUDIT_RETENTION_DAYS", 90),
		AuditMaxRows:          retentionCapEnv("RUNNERHUB_AUDIT_MAX_ROWS", store.DefaultAuditMaxRows),
		DeleteResultRetention: retentionDaysEnv("RUNNERHUB_DELETE_RESULT_RETENTION_DAYS", 90),
		DeleteResultMaxRows:   retentionCapEnv("RUNNERHUB_DELETE_RESULT_MAX_ROWS", store.DefaultDeleteResultMaxRows),

		JobDiagnosticsRetention: retentionDaysEnv("RUNNERHUB_JOB_DIAGNOSTICS_RETENTION_DAYS", 14),
		HistoryRetention:        svc.HistoryRetention,
	}
	go func() {
		if err := rec.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("reconciler stopped: %v", err)
		}
	}()
	if ciGH, ok := gh.(githubrunner.CIMetadataBackend); ok {
		ciStatus := cireconcile.NewStatus(cireconcile.DefaultAnalyticsLookback)
		svc.CIReconcilerStatus = ciStatus
		ciRec := &cireconcile.Reconciler{
			Store: st, GitHub: ciGH, Interval: time.Minute, Lookback: cireconcile.DefaultAnalyticsLookback,
			Status: ciStatus, EvidenceDir: strings.TrimSpace(os.Getenv("RUNNERHUB_CI_EVIDENCE_DIR")),
		}
		go func() {
			if err := ciRec.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("CI reconciler stopped: %v", err)
			}
		}()
	}
	// Deferred after the store's close, so it runs first.
	defer startStuckJobWatchdog(ctx, st, gh, svc)()
	defer startInfraRetryWatchdog(ctx, st, gh, svc)()
	addr := env("RUNNERHUB_HTTP_ADDR", "127.0.0.1:8080")
	certFile := strings.TrimSpace(os.Getenv("RUNNERHUB_TLS_CERT_FILE"))
	keyFile := strings.TrimSpace(os.Getenv("RUNNERHUB_TLS_KEY_FILE"))
	tlsCfg := buildServerTLSConfig(addr, certFile, keyFile, oidcClientCAs)
	if oidcUnixSocket != "" {
		must(startOIDCProxyUnixListener(ctx, oidcUnixSocket, svc.Handler()))
	}
	server := newHTTPServer(svc.Handler())
	server.Addr, server.TLSConfig = addr, tlsCfg
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	err = serveAPI(server, certFile, keyFile, func() { go reconcile.TrackListening(ctx, st) })
	if err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// newRunnerVersionWatch keeps GitHub's answers beside the database, so that a
// restart does not repeat the daily requests.
func newRunnerVersionWatch(gh githubrunner.Backend, dbPath string) *apihttp.RunnerVersionWatch {
	watch := &apihttp.RunnerVersionWatch{EnterpriseServer: enterpriseServer(env("RUNNERHUB_GITHUB_API_URL", "https://api.github.com"))}
	if schedules, ok := gh.(githubrunner.RunnerScheduleBackend); ok {
		watch.Schedules = schedules
	}
	if dbPath != ":memory:" {
		watch.StatePath = filepath.Join(filepath.Dir(dbPath), "runner-versions.json")
	}
	return watch
}

// enterpriseServer reports whether the API is neither github.com's nor that of
// an enterprise in GitHub's cloud with its own ghe.com address.
func enterpriseServer(apiURL string) bool {
	u, err := url.Parse(strings.TrimSpace(apiURL))
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	return host != "api.github.com" && !strings.HasSuffix(host, ".ghe.com")
}

// serveAPI calls listening once nothing but serving is left to do. Reading the
// certificate can stall, for example on a network filesystem, and no heartbeat
// arrives meanwhile, so it comes first.
func serveAPI(server *http.Server, certFile, keyFile string, listening func()) error {
	scheme := "http"
	if certFile != "" {
		scheme = "https"
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("load RUNNERHUB_TLS_CERT_FILE and RUNNERHUB_TLS_KEY_FILE: %w", err)
		}
		server.TLSConfig.Certificates = []tls.Certificate{cert}
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	log.Printf("runnerhub %s listening on %s://%s", version, scheme, server.Addr)
	listening()
	if certFile != "" {
		return server.ServeTLS(listener, "", "")
	}
	return server.Serve(listener)
}

func buildAuthManager(grants *mcpaccess.Registry, sessionAuth auth.SessionAuthenticator, apiKeys map[string]auth.Principal, publicURL string) (*auth.Manager, *x509.CertPool, string) {
	trustOIDC := boolEnv("RUNNERHUB_TRUST_OIDC_HEADERS", false)
	oidcUnixSocket := strings.TrimSpace(os.Getenv("RUNNERHUB_OIDC_PROXY_UNIX_SOCKET"))
	oidcCAFile := strings.TrimSpace(os.Getenv("RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE"))
	if trustOIDC && oidcUnixSocket == "" && oidcCAFile == "" {
		log.Fatal("RUNNERHUB_TRUST_OIDC_HEADERS=true requires RUNNERHUB_OIDC_PROXY_UNIX_SOCKET or RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE")
	}
	var oidcClientCAs *x509.CertPool
	if oidcCAFile != "" {
		var caErr error
		oidcClientCAs, caErr = loadOIDCProxyClientCAs(oidcCAFile)
		must(caErr)
	}
	authm := auth.New(auth.Config{
		APIKeys:              apiKeys,
		TrustOIDCHeaders:     trustOIDC,
		OIDCProxyClientCAs:   oidcClientCAs,
		SessionAuthenticator: sessionAuth,
		PairedAuthenticator:  newPairedAuthenticator(grants),
		PublicURL:            publicURL,
	})
	if authm.LocalAdmin() {
		log.Print("WARNING: no API key, GitHub sign-in or proxy sign-in is configured, so every program on this machine is an admin without a credential. Behind a reverse proxy, every visitor can be one too. Set RUNNERHUB_API_KEYS unless this is only for local development.")
	}
	return authm, oidcClientCAs, oidcUnixSocket
}

// checkAPIKeys refuses a RUNNERHUB_API_KEYS that is set but holds no key.
// Without any key, loopback callers are trusted as admin, and a typo must not
// turn that on. Compose passes an unset variable as "". A value of only spaces
// is already refused by auth.CheckSecretLengths, which runs first.
func checkAPIKeys(spec string) error {
	if spec != "" && len(auth.ParseKeys(spec)) == 0 {
		return errors.New("RUNNERHUB_API_KEYS names no usable key: each entry must be key:role or key:role:name, with the role admin, operator, viewer or scaler")
	}
	return nil
}

// loadAPIKeys parses the API keys and adds the optional metrics key, which must
// differ from every other secret. The alert webhook reads its own *_FILE
// settings, so its secrets come from there; for the rest, only the container
// entrypoint turns a *_FILE setting into its variable. clientSecret is the one
// in use, which may come from the GitHub App saved by the dashboard instead of
// the environment.
func loadAPIKeys(getenv func(string) string, clientSecret, deployerRoot string) (map[string]auth.Principal, error) {
	keys := auth.ParseKeys(getenv("RUNNERHUB_API_KEYS"))
	viewer := getenv("RUNNERHUB_VIEWER_KEY")
	if strings.TrimSpace(viewer) == "" {
		return keys, nil // Nothing below may affect installs without the key.
	}
	reserved, err := deployer.SavedSecrets(deployerRoot)
	if err != nil {
		return nil, fmt.Errorf("RUNNERHUB_VIEWER_KEY could not be compared with the deployer's saved keys: %w", err)
	}
	for _, name := range []string{"RUNNERHUB_ENROLLMENT_TOKEN", "RUNNERHUB_AGENT_SECRET", "RUNNERHUB_ADMIN_KEY", "RUNNERHUB_SCALESET_KEY", "RUNNERHUB_GITHUB_CLIENT_SECRET"} {
		reserved[name] = getenv(name)
	}
	webhook, err := alertwebhook.SecretsFromEnv(getenv)
	if err != nil {
		return nil, fmt.Errorf("RUNNERHUB_VIEWER_KEY could not be compared with the alert webhook's secrets: %w", err)
	}
	maps.Copy(reserved, webhook)
	if strings.TrimSpace(getenv("RUNNERHUB_GITHUB_CLIENT_SECRET")) == "" {
		reserved["the client secret of the GitHub App saved in RUNNERHUB_GITHUB_APP_DIR"] = clientSecret
	}
	if err := auth.AddViewerKey(keys, viewer, reserved); err != nil {
		return nil, fmt.Errorf("RUNNERHUB_VIEWER_KEY %w", err)
	}
	return keys, nil
}

func newPairedAuthenticator(grants *mcpaccess.Registry) func(string) (auth.Principal, bool) {
	return func(token string) (auth.Principal, bool) {
		id, name, scope, ok := grants.LookupGrant(token)
		if !ok {
			return auth.Principal{}, false
		}
		role := auth.RoleViewer
		if scope == "operator" {
			role = auth.RoleOperator
		}
		return auth.Principal{
			ID:          id,
			Name:        "mcp:" + id,
			DisplayName: name,
			Role:        role,
			MCP:         true,
		}, true
	}
}

func buildServerTLSConfig(addr, certFile, keyFile string, oidcClientCAs *x509.CertPool) *tls.Config {
	if (certFile == "") != (keyFile == "") {
		log.Fatal("RUNNERHUB_TLS_CERT_FILE and RUNNERHUB_TLS_KEY_FILE must be set together")
	}
	if certFile == "" && !isLoopbackBind(addr) && !boolEnv("RUNNERHUB_ALLOW_INSECURE_HTTP", false) {
		log.Fatal("non-loopback RunnerHub HTTP requires TLS; configure RUNNERHUB_TLS_CERT_FILE/RUNNERHUB_TLS_KEY_FILE or explicitly set RUNNERHUB_ALLOW_INSECURE_HTTP=true only on a separately protected network")
	}
	if oidcClientCAs != nil && certFile == "" {
		log.Fatal("RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE requires RUNNERHUB_TLS_CERT_FILE and RUNNERHUB_TLS_KEY_FILE")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if oidcClientCAs != nil {
		tlsCfg.ClientCAs = oidcClientCAs
		tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
	}
	return tlsCfg
}

// newHTTPServer returns a server without an address. A whole request must arrive
// within ReadTimeout, or a client could keep its connection open for good by
// announcing a body and never sending it. The largest JSON body is 1 MiB; cache
// uploads lift the limit.
func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
}

func loadOIDCProxyClientCAs(path string) (*x509.CertPool, error) {
	// #nosec G304 G703 -- trusted operator CA file path from RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE.
	pemData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read OIDC proxy client CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, errors.New("OIDC proxy client CA file contains no valid certificates")
	}
	return pool, nil
}

// #nosec G703 -- the path comes only from the administrator's own setting, never from a request.
func startOIDCProxyUnixListener(ctx context.Context, sockPath string, handler http.Handler) error {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0750); err != nil {
		return fmt.Errorf("create OIDC proxy socket dir: %w", err)
	}
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale OIDC proxy socket: %w", err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("listen on OIDC proxy unix socket: %w", err)
	}
	if err := os.Chmod(sockPath, 0600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod OIDC proxy unix socket: %w", err)
	}
	srv := newHTTPServer(handler)
	srv.ConnContext = func(connCtx context.Context, _ net.Conn) context.Context {
		return auth.WithTrustedOIDCProxy(connCtx)
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		_ = os.Remove(sockPath)
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("OIDC proxy unix socket listener stopped: %v", err)
		}
	}()
	log.Printf("runnerhub OIDC proxy listening on unix:%s", sockPath)
	return nil
}

func migrateLegacyRunnerPools(ctx context.Context, st *store.SQLite) error {
	pools, err := st.ListPools(ctx)
	if err != nil {
		return err
	}
	byID := map[string]core.RunnerPool{}
	for _, p := range pools {
		next, changed := images.UpgradeLegacyDefault(p.Image)
		if changed {
			old := p.Image
			p.Image = next
			if err := st.UpsertPool(ctx, p); err != nil {
				return err
			}
			_ = st.AppendAudit(ctx, core.AuditEvent{Actor: "system", Action: "migrate_runner_image", ResourceType: "pool", ResourceID: p.ID, Result: "ok", SafeDetail: old + " -> " + next})
			log.Printf("migrated pool %s to the current built-in runner image", p.ID)
		}
		byID[p.ID] = p
	}
	workers, err := st.ListWorkers(ctx)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.Isolation != "" {
			continue
		}
		p, ok := byID[w.PoolID]
		if !ok || p.Isolation == "" {
			continue
		}
		w.Isolation = p.Isolation
		if err := st.UpsertWorker(ctx, w); err != nil {
			return err
		}
		_ = st.AppendAudit(ctx, core.AuditEvent{Actor: "system", Action: "migrate_worker_isolation", ResourceType: "worker", ResourceID: w.ID, Result: "ok", SafeDetail: string(w.Isolation)})
	}
	return nil
}
func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func mustEnv(k string) string {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		log.Fatalf("%s is required", k)
	}
	return v
}

// durationEnv parses a Go duration such as 2h; unset yields the default.
func durationEnv(k string, d time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d
	}
	parsed, err := time.ParseDuration(v)
	if err != nil || parsed < 0 {
		log.Fatalf("%s must be a non-negative duration such as 2h", k)
	}
	return parsed
}

// newDeployerBootstrap returns nil when the operator turned the TrueNAS
// redeployer off. Nothing in the control plane then calls the TrueNAS API.
func newDeployerBootstrap(root string) *deployer.BootstrapManager {
	if !boolEnv("RUNNERHUB_DEPLOYER_ENABLED", true) {
		return nil
	}
	return &deployer.BootstrapManager{
		Root:             root,
		MaintenanceToken: strings.TrimSpace(os.Getenv("RUNNERHUB_ADMIN_KEY")),
		LegacyTrueNAS: deployer.TrueNASConfig{
			Endpoint:           strings.TrimSpace(os.Getenv("RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_URL")),
			Username:           strings.TrimSpace(os.Getenv("RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_USERNAME")),
			CAFile:             strings.TrimSpace(os.Getenv("RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_CA_FILE")),
			InsecureSkipVerify: boolEnv("RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_INSECURE", false),
		},
	}
}
func boolEnv(k string, d bool) bool {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		log.Fatalf("%s must be true or false", k)
	}
	return b
}
func int64Env(k string, d int64) int64 {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		log.Fatalf("%s must be a positive integer", k)
	}
	return n
}
func retentionDaysEnv(k string, d int64) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return time.Duration(d) * 24 * time.Hour
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		log.Fatalf("%s must be a non-negative integer", k)
	}
	if n == 0 {
		return -1
	}
	if n > math.MaxInt64/int64(24*time.Hour) {
		log.Fatalf("%s exceeds maximum duration", k)
	}
	return time.Duration(n) * 24 * time.Hour
}

// historyRetentionEnv returns zero or less if finished records are kept forever.
func historyRetentionEnv(k string) time.Duration {
	age := retentionDaysEnv(k, 0)
	if err := store.CheckHistoryRetention(age); err != nil {
		log.Fatalf("%s: %v", k, err)
	}
	return age
}
func retentionCapEnv(k string, d int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return d
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt {
		log.Fatalf("%s must be a non-negative integer", k)
	}
	if n == 0 {
		return -1
	}
	return int(n)
}
func isLoopbackBind(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

// loadSavedApp returns the dashboard-created GitHub App when one is saved in
// dir; otherwise it returns the given values unchanged.
func loadSavedApp(dir, issuer, clientID, slug, clientSecret string) (string, string, string, string, []byte) {
	if dir == "" {
		return issuer, clientID, slug, clientSecret, nil
	}
	saved, ok, err := githubappsetup.Load(dir)
	must(err)
	if !ok {
		return issuer, clientID, slug, clientSecret, nil
	}
	log.Printf("using GitHub App %s created from the dashboard", saved.Slug)
	return strconv.FormatInt(saved.AppID, 10), saved.ClientID, saved.Slug, saved.ClientSecret, saved.PrivateKey
}

// adminKeyAuthorizer reports whether a presented key authenticates as a
// RunnerHub administrator.
func adminKeyAuthorizer(authm *auth.Manager) func(string) bool {
	return func(key string) bool {
		p, err := authm.Authenticate(&http.Request{Header: http.Header{"Authorization": {"Bearer " + key}}})
		return err == nil && p.IsAdmin()
	}
}

// publicURLFrom returns RUNNERHUB_PUBLIC_URL without an empty or default port,
// which browsers leave out of the Origin they send. The rest stays as written,
// because GitHub compares the callback address with the registered one.
func publicURLFrom(getenv func(string) string) string {
	raw := strings.TrimSpace(getenv("RUNNERHUB_PUBLIC_URL"))
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := u.Host
	if port := u.Port(); u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80" {
		host = strings.TrimSuffix(host, port)
	}
	if host = strings.TrimSuffix(host, ":"); host == u.Host || host == "" {
		return raw
	}
	u.Host = host
	return u.String()
}

func newAppSetup(dir, publicURL, ownerFile, owner string, authm *auth.Manager, stop func()) *githubappsetup.Manager {
	m, err := githubappsetup.New(githubappsetup.Config{
		Dir:       dir,
		PublicURL: publicURL,
		OwnerFile: ownerFile,
		Owner:     owner,
		APIURL:    env("RUNNERHUB_GITHUB_API_URL", "https://api.github.com"),
		Authorize: adminKeyAuthorizer(authm),
		OnConfigured: func() {
			log.Printf("GitHub App saved to %s; restarting to load it", dir)
			time.Sleep(time.Second)
			stop()
		},
	})
	must(err)
	log.Printf("no GitHub App configured; run %q in the control container and open the link it prints, or open %s%s with the admin key", "runnerhub-setup-link", strings.TrimRight(publicURL, "/"), githubappsetup.SetupPath)
	return m
}

func noGitHubAppConfigured(values ...string) bool {
	for _, v := range values {
		if v != "" {
			return false
		}
	}
	return true
}

// allowedImages returns the runner images that pools may use. The policy engine
// takes an empty list to mean any image, so a value that names none is refused.
func allowedImages() (map[string]struct{}, error) {
	allowed := map[string]struct{}{}
	for _, x := range strings.Split(env("RUNNERHUB_ALLOWED_IMAGES", images.DefaultRunnerImage), ",") {
		if x = images.ReplaceRetired(strings.TrimSpace(x)); x != "" {
			allowed[x] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return nil, errors.New("RUNNERHUB_ALLOWED_IMAGES names no image: list at least one, or remove the setting to use the built-in runner image")
	}
	return allowed, nil
}

// newGitHubBackend builds the GitHub App backed clients, or returns nils when
// no App is configured.
func newGitHubBackend(issuer, slug string, savedKey []byte) (githubrunner.Backend, githubrunner.Catalog, githubauth.QueueTokenSource) {
	if issuer == "" {
		return nil, nil, nil
	}
	apiURL := env("RUNNERHUB_GITHUB_API_URL", "https://api.github.com")
	key := savedKey
	if key == nil {
		var err error
		key, err = os.ReadFile(mustEnv("RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE"))
		must(err)
	}
	tokens, err := githubrunner.NewGitHubAppTokenSource(githubrunner.GitHubAppConfig{Issuer: issuer, AppSlug: slug, PrivateKeyPEM: key, BaseURL: apiURL})
	must(err)
	gh, err := githubrunner.NewHTTPBackendWithBaseURL(nil, tokens, apiURL)
	must(err)
	catalog, err := githubrunner.NewHTTPCatalog(nil, tokens, apiURL)
	must(err)
	return gh, catalog, tokens
}

// newGitHubBrowserAuth returns nil when browser sign-in is not configured and
// exits when it is only partially configured.
func newGitHubBrowserAuth(clientID, clientSecret, slug, publicURL, dbPath, appDir, owner string, dashboardApp bool, queueTokens githubauth.QueueTokenSource) *githubauth.Manager {
	if clientSecret == "" && publicURL == "" {
		return nil
	}
	if clientSecret == "" && boolEnv("RUNNERHUB_TRUST_OIDC_HEADERS", false) {
		// Proxy sign-in needs the URL too, to recognize its own dashboard.
		log.Print("GitHub sign-in is off because RUNNERHUB_GITHUB_CLIENT_SECRET is not set; people sign in through the proxy")
		return nil
	}
	if clientID == "" || clientSecret == "" || slug == "" || publicURL == "" {
		log.Fatal("GitHub browser auth requires RUNNERHUB_GITHUB_APP_CLIENT_ID (or legacy RUNNERHUB_GITHUB_APP_ISSUER), RUNNERHUB_GITHUB_CLIENT_SECRET, RUNNERHUB_GITHUB_APP_SLUG, and RUNNERHUB_PUBLIC_URL")
	}
	// A dashboard-created App's owner binding lives with its credentials, and
	// its absence fails ownership closed; operator-configured Apps need the
	// configured owner or an admin key instead.
	bindingDir := ""
	if dashboardApp {
		bindingDir = appDir
	}
	m, err := githubauth.New(githubauth.Config{ClientID: clientID, ClientSecret: clientSecret, AppSlug: slug, PublicURL: publicURL, APIURL: env("RUNNERHUB_GITHUB_API_URL", "https://api.github.com"), StateDir: authStateDir(dbPath), QueueTokens: queueTokens, BindingDir: bindingDir, RequireBinding: dashboardApp, Owner: owner})
	must(err)
	return m
}

func authStateDir(dbPath string) string {
	return env("RUNNERHUB_GITHUB_AUTH_STATE_DIR", filepath.Dir(dbPath))
}

// envPrivateKey reads RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE. A missing or
// empty file (the release bundle mounts /dev/null) means "not configured".
func envPrivateKey() []byte {
	path := os.Getenv("RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE")
	if path == "" {
		return nil
	}
	key, err := os.ReadFile(path) // #nosec G304 G703 -- trusted service configuration.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	must(err)
	// Match the scale-set manager exactly: only a zero-length file is empty.
	if len(key) == 0 {
		return nil
	}
	return key
}

// hasAdminKey reports whether the parsed API keys include an admin key, the
// only credential setup accepts. Malformed specs parse to no keys.
func hasAdminKey(keys map[string]auth.Principal) bool {
	for _, p := range keys {
		if p.IsAdmin() {
			return true
		}
	}
	return false
}

// shutdownWait is how long background work may take to stop before the store
// closes. Docker kills the container 10 seconds after SIGTERM, and no deployment
// file changes that.
const shutdownWait = stuckjobs.StopTimeout

// waitAfterStop returns a function that waits for done, but no longer than
// shutdownWait after ctx ends. Several waits therefore share one limit.
func waitAfterStop(ctx context.Context, done <-chan struct{}, name string) func() {
	late := make(chan struct{})
	context.AfterFunc(ctx, func() { time.AfterFunc(shutdownWait, func() { close(late) }) })
	return func() {
		select {
		case <-done:
		case <-late:
			log.Printf("%s did not stop in time", name)
		}
	}
}

// startStuckJobWatchdog starts the stuck-job watchdog in the mode set by
// RUNNERHUB_STUCK_JOB_WATCHDOG. Only "retry" ever changes anything. The returned
// function stops it and waits, so that an action in progress is recorded before
// the store closes.
func startStuckJobWatchdog(ctx context.Context, st *store.SQLite, gh githubrunner.Backend, svc *apihttp.Service) func() {
	cfg, err := stuckjobs.ParseConfig(os.Getenv)
	must(err)
	if cfg.Mode == stuckjobs.ModeOff {
		return func() {}
	}
	lister, ok := gh.(stuckjobs.QueueLister)
	if !ok {
		log.Printf("stuck-job watchdog disabled: GitHub App is not configured")
		return func() {}
	}
	wd := &stuckjobs.Watchdog{Store: st, GitHub: lister, Policy: stuckjobs.DefaultPolicy(), Interval: 2 * time.Minute}
	if cfg.Mode == stuckjobs.ModeRetry {
		runs, ok := gh.(stuckjobs.RunControl)
		if !ok {
			log.Fatal("RUNNERHUB_STUCK_JOB_WATCHDOG=retry is not supported by this GitHub backend")
		}
		wd.Retry = &stuckjobs.Retry{GitHub: runs, Actions: st, Listeners: svc, Repositories: cfg.Repositories, RetriesPerRun: cfg.RetriesPerRun}
	}
	svc.StuckJobMode = cfg.Mode
	log.Printf("stuck-job watchdog enabled in %s mode; %d repositories allow run retries", cfg.Mode, len(cfg.Repositories))
	return runWatchdog(ctx, "stuck-job watchdog", wd.Run)
}

// startInfraRetryWatchdog starts re-running jobs that failed because their host
// or worker was lost, in the mode set by RUNNERHUB_INFRA_RETRY. The returned
// function stops it and waits, as for startStuckJobWatchdog.
func startInfraRetryWatchdog(ctx context.Context, st *store.SQLite, gh githubrunner.Backend, svc *apihttp.Service) func() {
	cfg, err := infraretry.ParseConfig(os.Getenv)
	must(err)
	if cfg.Mode == stuckjobs.ModeOff {
		return func() {}
	}
	runs, ok := gh.(infraretry.GitHub)
	if !ok {
		log.Printf("infrastructure retries disabled: GitHub App is not configured")
		return func() {}
	}
	wd := &infraretry.Watchdog{Store: st, GitHub: runs, DryRun: cfg.Mode == stuckjobs.ModeDryRun, Repositories: cfg.Repositories}
	svc.InfraRetryMode = cfg.Mode
	log.Printf("infrastructure retries enabled in %s mode; %d repositories allow re-runs", cfg.Mode, len(cfg.Repositories))
	return runWatchdog(ctx, "infrastructure retry watchdog", wd.Run)
}

// runWatchdog runs a watchdog in the background. The returned function stops it
// and waits until it has saved its state.
func runWatchdog(ctx context.Context, name string, run func(context.Context) error) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("%s stopped: %v", name, err)
		}
	}()
	wait := waitAfterStop(ctx, done, name)
	return func() {
		cancel()
		wait()
	}
}

// startAlertWebhook starts outbound fleet alert delivery if a destination is
// set by RUNNERHUB_ALERT_WEBHOOK_URL or RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS. After ctx ends, the returned function
// waits until the last delivery result is saved; the store must stay open.
func startAlertWebhook(ctx context.Context, svc *apihttp.Service, st store.Store, publicURL string) func() {
	cfgs, err := alertwebhook.ConfigFromEnv(publicURL)
	must(err)
	if len(cfgs) == 0 {
		return func() {}
	}
	notifier, err := alertwebhook.New(cfgs, st)
	must(err)
	for _, to := range notifier.Destinations() {
		log.Printf("alert webhook %s enabled: %s format, minimum severity %s, delay %s", to.DisplayName(), to.Format(), to.MinSeverity(), notifier.Delay())
	}
	svc.AlertNotifier = notifier
	done := make(chan struct{})
	go func() {
		defer close(done)
		notifier.Run(ctx, svc.FleetAlertsHeld)
	}()
	return waitAfterStop(ctx, done, "alert webhook")
}
