package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

func (s *Service) deployerApps(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("deployer configuration requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("deployer is not configured"))
		return
	}
	apps, err := s.DeployerBootstrap.ManagedApps(r.Context())
	if err != nil {
		problem(w, http.StatusBadGateway, errors.New(deployerFailure("list_truenas_apps", "all apps", err)))
		return
	}
	// An unreadable publishing-rules file must not hide the apps (and their
	// Redeploy now buttons); report it alongside the list instead.
	rules, rulesErr := s.DeployerBootstrap.AutoPublishRules()
	byApp := make(map[string]deployer.AutoPublishRule, len(rules))
	for _, rule := range rules {
		byApp[rule.App] = rule
	}
	type appWithPublishing struct {
		deployer.ManagedApp
		Automatic *deployer.AutoPublishRule `json:"automatic,omitempty"`
	}
	response := make([]appWithPublishing, 0, len(apps))
	for _, app := range apps {
		item := appWithPublishing{ManagedApp: app}
		if rule, ok := byApp[app.Name]; ok {
			item.Automatic = &rule
		}
		response = append(response, item)
	}
	out := map[string]any{"apps": response}
	if rulesErr != nil {
		publicerr.Log("automatic publishing settings", rulesErr)
		out["publishingWarning"] = "Automatic publishing settings could not be read; see the RunnerHub server log."
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Service) setDeployerApp(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("deployer configuration requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("deployer is not configured"))
		return
	}
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Enabled == nil {
		problem(w, http.StatusBadRequest, errors.New("enabled boolean is required"))
		return
	}
	app := r.PathValue("app")
	err := s.DeployerBootstrap.SetManagedApp(r.Context(), app, *input.Enabled)
	if err == nil && !*input.Enabled {
		err = s.DeployerBootstrap.DisableAutoPublish(app)
	}
	if err != nil {
		reason := deployerFailure("configure_truenas_redeploy", app, err)
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: "configure_truenas_redeploy",
			ResourceType: "deployment", ResourceID: app, Result: "error", SafeDetail: reason,
		})
		problem(w, deployer.ManagedActionStatus(err), errors.New(reason))
		return
	}
	detail, _ := json.Marshal(map[string]bool{"enabled": *input.Enabled})
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor: actor(r.Context()), Action: "configure_truenas_redeploy",
		ResourceType: "deployment", ResourceID: app, Result: "ok", SafeDetail: string(detail),
	})
	writeJSON(w, http.StatusOK, map[string]any{"name": app, "enabled": *input.Enabled})
}

func (s *Service) redeployApp(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("deployer configuration requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("deployer is not configured"))
		return
	}
	// ContentLength is -1 for chunked bodies, so read one byte instead.
	var probe [1]byte
	if n, _ := io.ReadFull(io.LimitReader(r.Body, 1), probe[:]); n != 0 {
		problem(w, http.StatusBadRequest, errors.New("redeploy request body must be empty"))
		return
	}
	app := r.PathValue("app")
	// Snapshot any automatic-publishing hold before pulling: this pull can
	// clear only a hold that already existed when it started.
	// An unreadable rules file must not block manual redeploys; it only
	// means no automatic-publishing hold can be cleared afterwards.
	hold, holdErr := s.DeployerBootstrap.AutoPublishHoldFor(app)
	// The deployer pull keeps running if the browser goes away, so finish
	// hold-clearing and the audit trail on a context the request cannot cancel.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Minute)
	defer cancel()
	if err := s.DeployerBootstrap.RedeployManagedApp(ctx, app); err != nil {
		reason := deployerFailure("redeploy_truenas_app", app, err)
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{
			Actor: actor(ctx), Action: "redeploy_truenas_app",
			ResourceType: "deployment", ResourceID: app, Result: "error", SafeDetail: reason,
		})
		problem(w, deployer.ManagedActionStatus(err), errors.New(reason))
		return
	}
	if holdErr != nil {
		log.Printf("redeploy_truenas_app for %q: automatic publishing state unreadable: %v", app, holdErr)
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{
			Actor: actor(ctx), Action: "redeploy_truenas_app",
			ResourceType: "deployment", ResourceID: app, Result: "error",
			SafeDetail: "TrueNAS redeployed; automatic publishing state unreadable, see the RunnerHub server log",
		})
		problem(w, http.StatusInternalServerError, errors.New("TrueNAS redeployed, but the automatic publishing settings could not be read, so any automatic-publishing hold was left in place"))
		return
	}
	// A successful operator-initiated redeployment is the recovery step for a
	// failed or interrupted auto-publish. Only release the hold after success.
	if err := s.DeployerBootstrap.MarkManualAutoPublishRecovery(ctx, app, hold); err != nil {
		log.Printf("redeploy_truenas_app for %q: automatic publishing recovery: %v", app, err)
		_ = s.Store.AppendAudit(ctx, core.AuditEvent{
			Actor: actor(ctx), Action: "redeploy_truenas_app",
			ResourceType: "deployment", ResourceID: app, Result: "error",
			SafeDetail: "TrueNAS redeployed; automatic publishing recovery could not be verified, see the RunnerHub server log",
		})
		problem(w, http.StatusInternalServerError, errors.New("TrueNAS redeployed but automatic publishing recovery could not be verified; inspect the app image and publishing status before resuming"))
		return
	}
	_ = s.Store.AppendAudit(ctx, core.AuditEvent{
		Actor: actor(ctx), Action: "redeploy_truenas_app",
		ResourceType: "deployment", ResourceID: app, Result: "ok",
	})
	writeJSON(w, http.StatusOK, map[string]string{"name": app, "state": "deployed"})
}
