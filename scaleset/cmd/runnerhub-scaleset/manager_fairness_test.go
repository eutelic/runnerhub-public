package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A and B fail as soon as they start. By the third tick A is eligible
// again, but C has never had a chance to open a session.
func TestManagerGivesEveryPoolAStartupSlot(t *testing.T) {
	t.Setenv("RUNNERHUB_READY_FILE", "")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		// Zero max runners fails locally before any GitHub request.
		var configs []managedConfig
		for _, key := range []string{"c", "b", "a", "y", "x"} {
			installation := int64(1)
			if key >= "x" {
				installation = 2
			}
			configs = append(configs, managedConfig{
				RegistrationURL: "https://github.com/example/" + key, Name: "test", PoolID: key, AppInstallationID: installation,
			})
		}
		body, err := json.Marshal(configs)
		if err != nil {
			t.Fatal(err)
		}
		var starts []string
		waiting := map[string][]string{}
		original := http.DefaultTransport
		defer func() { http.DefaultTransport = original }()
		http.DefaultTransport = demandTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/scalesets/configs":
				return demandResponse(string(body))
			case "/api/v1/scalesets/status":
				var status scaleSetStatusReport
				if err := json.NewDecoder(r.Body).Decode(&status); err != nil {
					t.Fatal(err)
				}
				if status.State == "starting" {
					starts = append(starts, status.PoolID)
				}
				if strings.HasPrefix(status.Detail, "waiting for its turn") {
					waiting[status.PoolID] = append(waiting[status.PoolID], status.State+": "+status.Detail)
				}
				return demandResponse("{}")
			default:
				t.Fatalf("unexpected request %s", r.URL)
				return nil, nil
			}
		})
		if err := runDynamicManager(ctx, config{ControlURL: "http://control"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if want := []string{"a", "x", "b", "y", "c", "x"}; !slices.Equal(starts, want) {
			t.Fatalf("starts = %v, want %v", starts, want)
		}
		// C waits through two checks before its first start. A was due again
		// at the third, so it still shows why it failed.
		const turn = "waiting for its turn to connect to GitHub"
		if want := []string{"pending: " + turn, "pending: " + turn}; !slices.Equal(waiting["c"], want) {
			t.Fatalf("c reported %q, want %q", waiting["c"], want)
		}
		if got := waiting["a"]; len(got) != 1 || !strings.HasPrefix(got[0], "backing_off: "+turn+"; last failure: ") {
			t.Fatalf("a reported %q", got)
		}
	})
}
