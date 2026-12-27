package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apihttp "github.com/eutelic/runnerhub/internal/api"
	"github.com/eutelic/runnerhub/internal/store"
)

// The deferred wait must keep main from closing the store until the result of
// a request in flight is saved; otherwise a restart sends it again.
func TestAlertWebhookIsJoinedBeforeTheStoreCloses(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	alert := store.FleetAlert{ID: "a", State: store.FleetAlertResolved, FirstSeenAt: now}
	pending := store.FleetAlertDelivery{ID: "e", IncidentID: "i", Event: store.FleetAlertEventResolve, State: store.DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now}
	if err := st.FinishFleetAlertDelivery(t.Context(), pending); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_URL", srv.URL+"/hook")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &apihttp.Service{Store: st}
	// Nothing is sent before a first sample, and the webhook looks only every 15
	// seconds, so take the sample first.
	go svc.RunFleetAlertMonitor(ctx, time.Hour)
	for svc.FleetAlertsHeld(ctx) {
		time.Sleep(time.Millisecond)
	}
	wait := startAlertWebhook(ctx, svc, st, "")
	<-started
	cancel()
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	wait()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err = store.OpenSQLite(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	last, err := st.LastFleetAlertDelivery(t.Context(), "")
	if err != nil || last.State != store.DeliveryDelivered {
		t.Fatalf("last=%+v err=%v", last, err)
	}
}

// Without the container entrypoint, the webhook reads its _FILE settings
// itself, so the metrics key must be compared with what it reads.
func TestLoadAPIKeysComparesAlertWebhookSecretFiles(t *testing.T) {
	const viewer = "0123456789abcdef0123456789abcdef"
	const url, token, signing = "RUNNERHUB_ALERT_WEBHOOK_URL", "RUNNERHUB_ALERT_WEBHOOK_TOKEN", "RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET"
	const more = "RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS"
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	same, newline := file("same", viewer), file("newline", viewer+"\n")
	other, empty, missing := file("other", "another-secret"), file("empty", " \n"), filepath.Join(dir, "missing")
	const hook = "https://example.com/hook"
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // In the error; empty means startup continues.
	}{
		"token file":                       {map[string]string{url: hook, token + "_FILE": same}, "must differ from " + token},
		"signing secret file":              {map[string]string{url: hook, signing + "_FILE": same}, "must differ from " + signing},
		"trailing newline":                 {map[string]string{url: hook, token + "_FILE": newline}, "must differ from " + token},
		"different file":                   {map[string]string{url: hook, token + "_FILE": other, signing + "_FILE": other}, ""},
		"variable wins over same file":     {map[string]string{url: hook, token: "another-secret", token + "_FILE": same}, ""},
		"same variable wins over file":     {map[string]string{url: hook, token: viewer, token + "_FILE": other}, "must differ from " + token},
		"blank variable falls to file":     {map[string]string{url: hook, token: " ", token + "_FILE": same}, "must differ from " + token},
		"unreadable token file":            {map[string]string{url: hook, token + "_FILE": missing}, token + "_FILE"},
		"unreadable signing secret file":   {map[string]string{url: hook, signing + "_FILE": missing}, signing + "_FILE"},
		"empty file":                       {map[string]string{url: hook, token + "_FILE": empty}, token + "_FILE"},
		"URL from a file":                  {map[string]string{url + "_FILE": file("url", hook), token + "_FILE": missing}, token + "_FILE"},
		"unreadable URL file":              {map[string]string{url + "_FILE": missing}, url + "_FILE"},
		"destination token":                {map[string]string{url: hook, more: `[{"name":"a","token":"` + viewer + `"}]`}, "must differ from " + more},
		"destination signing secret file":  {map[string]string{more + "_FILE": file("list", `[{"name":"a"},{"name":"b","signingSecret":"`+viewer+`"}]`)}, "must differ from " + more},
		"unreadable destinations":          {map[string]string{more: viewer}, more},
		"webhook off, same file":           {map[string]string{token + "_FILE": same}, "must differ from " + token},
		"webhook off, unreadable file":     {map[string]string{token + "_FILE": missing}, ""},
		"webhook off, second file clashes": {map[string]string{token + "_FILE": missing, signing + "_FILE": same}, "must differ from " + signing},
	} {
		t.Run(name, func(t *testing.T) {
			load := func(key string) error {
				_, err := loadAPIKeys(func(name string) string {
					switch name {
					case "RUNNERHUB_API_KEYS":
						return "admin:admin:a"
					case "RUNNERHUB_VIEWER_KEY":
						return key
					}
					return tc.env[name]
				}, "", dir)
				return err
			}
			err := load(viewer)
			if (err == nil) != (tc.want == "") || (err != nil && (!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), viewer))) {
				t.Errorf("err=%v, want %q", err, tc.want)
			}
			if err := load(""); err != nil {
				t.Errorf("without a metrics key: %v", err)
			}
		})
	}
}
