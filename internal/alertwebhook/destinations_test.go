package alertwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/eutelic/runnerhub/internal/store"
)

var allFormats = []string{FormatJSON, FormatNtfy, FormatSlack, FormatDiscord}

func hostDown(now time.Time) store.FleetAlertDelivery {
	return store.FleetAlertDelivery{ID: "e1", IncidentID: "i1", Event: store.FleetAlertEventOpen, CreatedAt: now, Alert: store.FleetAlert{
		Title: "Host build_1 offline", Detail: "No heartbeat <!here> & @everyone", Severity: "critical", Cause: "host_offline",
		AffectedType: "host", AffectedID: "h-1", AffectedName: "build_1", FirstSeenAt: now}}
}

func render(t *testing.T, format, publicURL string, d store.FleetAlertDelivery) string {
	t.Helper()
	n := testNotifier(t, Config{URL: "https://example.com/hook", Format: format, PublicURL: publicURL}, openStore(t, filepath.Join(t.TempDir(), "db")), nil)
	body, err := n.body(d)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out) // undo the escaping of < > & for readable tests
	enc.SetEscapeHTML(false)
	if err := enc.Encode(json.RawMessage(body)); err != nil {
		t.Fatal(err)
	}
	var plain any
	if err := json.Unmarshal(body, &plain); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := enc.Encode(plain); err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(strings.TrimSpace(out.String()), "\u200b", "{zwsp}")
}

func TestSlackPayload(t *testing.T) {
	d := hostDown(time.Date(2026, 12, 22, 15, 17, 0, 0, time.UTC))
	const want = `{"blocks":[` +
		`{"text":{"text":"*Critical: Host build_1 offline*\nNo heartbeat &lt;!here&gt; &amp; @{zwsp}everyone","type":"mrkdwn","verbatim":true},"type":"section"},` +
		`{"fields":[{"text":"*Severity*\nCritical","type":"mrkdwn","verbatim":true},{"text":"*Kind*\nhost_offline","type":"mrkdwn","verbatim":true},` +
		`{"text":"*Host*\nbuild_1","type":"mrkdwn","verbatim":true},{"text":"*First seen*\n2026-12-22 15:17 UTC","type":"mrkdwn","verbatim":true}],"type":"section"},` +
		`{"text":{"text":"<https://hub.example.com/|Open RunnerHub>","type":"mrkdwn","verbatim":true},"type":"section"}],` +
		`"text":"Critical: Host build_1 offline"}`
	if got := render(t, FormatSlack, "https://hub.example.com", d); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := render(t, FormatSlack, "", d); strings.Contains(got, "Open RunnerHub") {
		t.Fatalf("link without a public URL: %s", got)
	}
}

func TestDiscordPayload(t *testing.T) {
	d := hostDown(time.Date(2026, 12, 22, 15, 17, 0, 0, time.UTC))
	const want = `{"allowed_mentions":{"parse":[]},"embeds":[{"color":13574702,` +
		`"description":"No heartbeat \\<!here\\> & @{zwsp}everyone\n\n[Open RunnerHub](https://hub.example.com/)",` +
		`"fields":[{"inline":true,"name":"Severity","value":"Critical"},{"inline":true,"name":"Kind","value":"host\\_offline"},` +
		`{"inline":true,"name":"Host","value":"build\\_1"},{"inline":true,"name":"First seen","value":"2026-12-22 15:17 UTC"}],` +
		`"timestamp":"2026-12-22T15:17:00Z","title":"Critical: Host build\\_1 offline"}]}`
	if got := render(t, FormatDiscord, "https://hub.example.com", d); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := render(t, FormatDiscord, "", d); strings.Contains(got, "Open RunnerHub") {
		t.Fatalf("link without a public URL: %s", got)
	}
}

func TestChatEvents(t *testing.T) {
	now := time.Now().UTC()
	resolve, fleet, test := hostDown(now), hostDown(now), hostDown(now)
	resolve.Event = store.FleetAlertEventResolve
	fleet.Alert.Severity, fleet.Alert.AffectedType, fleet.Alert.Repository = "warning", "fleet", "acme/app"
	for i := range 41 {
		fleet.Alert.AffectedPools = append(fleet.Alert.AffectedPools, store.FleetAlertPool{Name: fmt.Sprintf("p%02d", i)})
	}
	test.Event = store.FleetAlertEventTest
	for _, format := range []string{FormatSlack, FormatDiscord} {
		if got := render(t, format, "", resolve); !strings.Contains(got, "Resolved: Host") {
			t.Errorf("%s resolve: %s", format, got)
		}
		got := render(t, format, "", fleet)
		for _, want := range []string{"Warning: Host", "Pools (41)", "p00, p01", "p09 and 31 more", "acme/app"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s fleet alert lacks %q: %s", format, want, got)
			}
		}
		if got := render(t, format, "", test); strings.Contains(got, `"fields"`) {
			t.Errorf("%s test has fields: %s", format, got)
		}
	}
}

func TestChatPayloadsStayWithinServiceLimits(t *testing.T) {
	now := time.Now().UTC()
	for _, fill := range []string{"a", "&", "<", "*", "@", "😀"} {
		long := strings.Repeat(fill, 9000)
		d := hostDown(now)
		d.Alert.Title, d.Alert.Detail, d.Alert.Cause, d.Alert.AffectedName, d.Alert.Repository = long, long, long, long, long
		d.Alert.AffectedPools = []store.FleetAlertPool{{Name: long}, {Name: long}}
		link := "https://hub.example.com/" + strings.Repeat("x", 400)
		units := func(s string) int { return len(utf16.Encode([]rune(s))) }

		slack := slackBody(d, link)
		if units(slack.Text) > 3000 || len(slack.Blocks) > 50 {
			t.Errorf("%q: Slack text has %d units", fill, units(slack.Text))
		}
		for _, b := range slack.Blocks {
			if b.Text != nil && units(b.Text.Text) > 3000 || len(b.Fields) > 10 {
				t.Errorf("%q: Slack section too long", fill)
			}
			for _, f := range b.Fields {
				if units(f.Text) > 2000 {
					t.Errorf("%q: Slack field too long", fill)
				}
			}
		}
		embed := discordBody(d, link).Embeds[0]
		total := units(embed.Title) + units(embed.Description)
		for _, f := range embed.Fields {
			total += units(f.Name) + units(f.Value)
			if units(f.Value) > 1024 || f.Value == "" {
				t.Errorf("%q: Discord field has %d units", fill, units(f.Value))
			}
		}
		if units(embed.Title) > 256 || units(embed.Description) > 4096 || len(embed.Fields) > 25 || total > 6000 {
			t.Errorf("%q: Discord embed has %d units", fill, total)
		}
	}
	// A cut must not leave half an escape sequence.
	for limit := 1; limit < 30; limit++ {
		got := escape("a&b&c&d&e&f", limit, slackRune)
		rest := strings.NewReplacer("&amp;", "", "…", "").Replace(got)
		if strings.Contains(rest, "&") || len(utf16.Encode([]rune(got))) > limit {
			t.Errorf("limit %d: %q", limit, got)
		}
	}
	if got := escape("exact", 5, slackRune); got != "exact" {
		t.Errorf("cut text that fits: %q", got)
	}
}

func TestDestinationsFromEnv(t *testing.T) {
	const list = `[{"name":"ops","url":"https://example.com/slack","format":"slack","minSeverity":"critical"},
	 {"name":"hosts","url":"https://example.com/discord","format":"discord","token":"tok","kinds":["host_offline"]}]`
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS", list)
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DELAY", "7m")
	cfgs, err := ConfigFromEnv("https://hub.example.com")
	if err != nil || len(cfgs) != 2 || cfgs[0].Name != "ops" || cfgs[0].Format != FormatSlack || cfgs[0].MinSeverity != "critical" ||
		cfgs[1].Token != "tok" || cfgs[1].MinSeverity != "warning" || cfgs[1].Kinds[0] != "host_offline" ||
		cfgs[1].Delay != 7*time.Minute || cfgs[1].PublicURL != "https://hub.example.com" {
		t.Fatalf("%d destinations, err=%v", len(cfgs), err)
	}
	// The single-destination variables add one more, which comes first.
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_URL", "https://example.com/first")
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_TOKEN", "first")
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_KINDS", "host_offline, lost_cleanup_full")
	cfgs, err = ConfigFromEnv("")
	if err != nil || len(cfgs) != 3 || cfgs[0].Name != "" || cfgs[0].Token != "first" || len(cfgs[0].Kinds) != 2 || cfgs[1].Token != "" || len(cfgs[1].Kinds) != 0 {
		t.Fatalf("%d destinations, err=%v", len(cfgs), err)
	}
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS", "")
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte(list+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS_FILE", path)
	if cfgs, err = ConfigFromEnv(""); err != nil || len(cfgs) != 3 {
		t.Fatalf("from a file: %d destinations, err=%v", len(cfgs), err)
	}
}

func TestInvalidDestinationsAreRefusedWithoutLeaking(t *testing.T) {
	entry := func(fields string) string { return `[{"name":"ops","url":"https://example.com/s3cret"` + fields + `}]` }
	for name, tc := range map[string]struct{ value, want string }{
		"not JSON":       {"https://example.com/s3cret", "JSON list"},
		"bad syntax":     {`[{"name":"ops","url":"https://example.com/s3cret`, "JSON list"},
		"object":         {`{"url":"https://example.com/s3cret"}`, "JSON list"},
		"unknown field":  {entry(`,"s3cret":1`), "JSON list"},
		"wrong type":     {entry(`,"token":["s3cret"]`), "JSON list"},
		"trailing data":  {entry("") + "s3cret", "single JSON list"},
		"no name":        {`[{"url":"https://example.com/s3cret"}]`, "needs a name"},
		"bad name":       {`[{"name":"https://example.com/s3cret"}]`, "needs a name"},
		"reserved name":  {`[{"name":"default","url":"https://example.com/s3cret"}]`, "needs a name"},
		"same name":      {`[{"name":"ops","url":"https://example.com/s3cret"},{"name":"ops","url":"https://example.com/s3cret"}]`, "used twice"},
		"no URL":         {`[{"name":"ops"}]`, `url of "ops"`},
		"public http":    {`[{"name":"ops","url":"http://example.com/s3cret"}]`, "must use https"},
		"bad format":     {entry(`,"format":"s3cret"`), `format of "ops"`},
		"bad severity":   {entry(`,"minSeverity":"s3cret"`), `minSeverity of "ops"`},
		"unknown kind":   {entry(`,"kinds":["host_offline","s3cret"]`), `kinds of "ops" may only contain host_offline`},
		"token newline":  {entry(`,"token":"s3cret\nX: y"`), `token of "ops"`},
		"too many":       {"[" + strings.TrimSuffix(strings.Repeat(`{"name":"a","url":"https://example.com/s3cret"},`, 11), ",") + "]", "at most 10"},
		"ntfy, no topic": {`[{"name":"ops","url":"https://example.com/","format":"ntfy"}]`, "topic"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS", tc.value)
			_, err := ConfigFromEnv("")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestSecretsOfEveryDestinationAreListed(t *testing.T) {
	secrets, err := SecretsFromEnv(func(name string) string {
		if name == "RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS" {
			return `[{"name":"a","token":"t1"},{"name":"b","signingSecret":"s2"}]`
		}
		return ""
	})
	if err != nil || secrets["RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS entry 1 token"] != "t1" || secrets["RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS entry 2 signingSecret"] != "s2" {
		t.Fatalf("%d secrets, err=%v", len(secrets), err)
	}
}

func TestDiscordIsAskedToConfirm(t *testing.T) {
	queries := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { queries <- r.URL.RawQuery }))
	defer srv.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	d, err := testNotifier(t, Config{URL: srv.URL + "/hook?thread_id=5", Format: FormatDiscord}, st, nil).sendTest(t.Context())
	if err != nil || d.State != store.DeliveryDelivered {
		t.Fatalf("d=%+v err=%v", d, err)
	}
	if got := <-queries; got != "thread_id=5&wait=true" {
		t.Fatal(got)
	}
}

// Every format goes through the same delivery: retries, redirects, blocked
// addresses and redaction must not depend on it.
func TestDeliveryRulesHoldForEveryFormat(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "redirect") {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "bad "+r.Header.Get("Authorization")+r.URL.String())
	}))
	defer srv.Close()
	for _, format := range allFormats {
		st := openStore(t, filepath.Join(t.TempDir(), "db"))
		now := time.Now().UTC().Truncate(time.Millisecond)
		queueOpen(t, st, "e1", now)
		cfg := Config{URL: srv.URL + "/s3cret-path/s3cret-topic", Format: format, Token: "s3cret-token", SigningSecret: "s3cret-sign"}
		n := testNotifier(t, cfg, st, &now)
		if sent, err := n.deliverNext(t.Context()); !sent || err != nil {
			t.Fatal(format, sent, err)
		}
		last, _ := st.LastFleetAlertDelivery(t.Context(), "")
		if last.State != store.DeliveryPending || last.LastStatus != 429 || !last.NextAttemptAt.Equal(now.Add(2*time.Minute)) {
			t.Errorf("%s: %+v", format, last)
		}
		stored, _ := json.Marshal(last)
		if shown := fmt.Sprintf("%s %s %v %+v %#v", stored, n.Endpoint(), n, n, n); strings.Contains(shown, "s3cret") {
			t.Errorf("%s leaks: %s", format, shown)
		}
		cfg.URL = srv.URL + "/redirect/topic"
		if d, _ := testNotifier(t, cfg, st, nil).sendTest(t.Context()); d.LastStatus != 307 || followed.Load() {
			t.Errorf("%s: redirect: %+v", format, d)
		}
		cfg.URL = "https://169.254.169.254/latest/topic"
		if d, _ := testNotifier(t, cfg, st, nil).sendTest(t.Context()); d.LastError != errBlockedAddress.Error() {
			t.Errorf("%s: blocked address: %+v", format, d)
		}
	}
	if logs.Len() == 0 || strings.Contains(logs.String(), "s3cret") {
		t.Fatalf("logs: %q", logs.String())
	}
}

// A start with a misspelled destination must not lose what waits for it.
func TestResolveSurvivesARunWithoutItsDestination(t *testing.T) {
	got := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path + " " + r.Header.Get("X-RunnerHub-Event")
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "db")
	st := openStore(t, path)
	now := time.Now().UTC()
	alert := store.FleetAlert{ID: "a", Title: "t", State: store.FleetAlertResolved, FirstSeenAt: now}
	resolve := store.FleetAlertDelivery{ID: "r", IncidentID: "i", Destination: "ops", Event: store.FleetAlertEventResolve,
		State: store.DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now}
	if err := st.FinishFleetAlertDelivery(t.Context(), resolve); err != nil {
		t.Fatal(err)
	}
	start := func(name string) (stop func()) {
		d, err := New([]Config{{Name: name, URL: srv.URL + "/" + name}}, st)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { d.Run(ctx, nil); close(done) }()
		return func() { cancel(); <-done }
	}
	stop := start("osp")
	time.Sleep(200 * time.Millisecond) // long enough for the clean-up at startup
	stop()
	_ = st.Close()
	if len(got) != 0 {
		t.Fatalf("sent to the wrong destination: %s", <-got)
	}
	st = openStore(t, path)
	stop = start("ops")
	defer stop()
	select {
	case request := <-got:
		if request != "/ops resolve" {
			t.Fatal(request)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the resolve was lost")
	}
}

func TestSettingsWithoutEffectAreLogged(t *testing.T) {
	const prefix = "RUNNERHUB_ALERT_WEBHOOK_"
	const list = `[{"name":"ops","url":"https://example.com/s3cret"}]`
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // empty means nothing is logged
	}{
		"nothing set":      {map[string]string{"FORMAT": "json"}, ""},
		"empty list":       {map[string]string{"DESTINATIONS": "[]"}, "is off"},
		"null":             {map[string]string{"DESTINATIONS": "null"}, "is off"},
		"empty, with URL":  {map[string]string{"DESTINATIONS": "[]", "URL": "https://example.com/s3cret"}, ""},
		"compose defaults": {map[string]string{"DESTINATIONS": list, "FORMAT": "json", "MIN_SEVERITY": "warning"}, ""},
		"used":             {map[string]string{"DESTINATIONS": list, "URL": "https://example.com/s3cret", "TOKEN": "s3cret"}, ""},
		"ignored": {map[string]string{"DESTINATIONS": list, "FORMAT": "slack", "MIN_SEVERITY": "critical", "TOKEN": "s3cret", "KINDS": "host_offline"},
			prefix + "FORMAT, " + prefix + "KINDS, " + prefix + "MIN_SEVERITY, " + prefix + "TOKEN, which"},
	} {
		t.Run(name, func(t *testing.T) {
			for name, value := range tc.env {
				t.Setenv(prefix+name, value)
			}
			var logs bytes.Buffer
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			if _, err := ConfigFromEnv(""); err != nil {
				t.Fatal(err)
			}
			if got := logs.String(); (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) || strings.Contains(got, "s3cret") {
				t.Fatalf("logged %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChatTextCannotFormatOrLink(t *testing.T) {
	const text = "*b* _i_ ~s~ `c` my_repo_1 https://evil.example/x"
	if got := escape(text, 500, slackRune); got != "∗b∗ ＿i＿ ∼s∼ ˋcˋ my_repo_1 https://evil.example/x" { // verbatim stops the link
		t.Errorf("Slack: %s", got)
	}
	if got := escape(text, 500, discordRune); got != `\*b\* \_i\_ \~s\~ `+"\\`c\\`"+` my\_repo\_1 https\://evil.example/x` {
		t.Errorf("Discord: %s", got)
	}
}

func TestChatLinkIsMeasuredAfterEncoding(t *testing.T) {
	const base = "https://hub.example.com/"
	if got := chatLink(base + strings.Repeat("(", 300)); got != "" {
		t.Errorf("link of %d bytes", len(got))
	}
	if got := chatLink(base + "(x)"); got != base+"%28x%29" {
		t.Error(got)
	}
}

func TestOneDeadDestinationDoesNotBlockAnother(t *testing.T) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	got := make(chan string, 4)
	fast := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got <- r.Header.Get("X-RunnerHub-Event-Id") }))
	defer fast.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	now := time.Now().UTC()
	alert := store.FleetAlert{ID: "a", Title: "t", State: store.FleetAlertActive, FirstSeenAt: now}
	event := store.FleetAlertDelivery{Event: store.FleetAlertEventOpen, State: store.DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now}
	second := event
	second.Destination = "fast"
	if err := st.SaveFleetAlertIncident(t.Context(), alert, "inc", []store.FleetAlertDelivery{event, second}); err != nil {
		t.Fatal(err)
	}
	d, err := New([]Config{{URL: slow.URL + "/hook"}, {Name: "fast", URL: fast.URL + "/hook"}}, st)
	if err != nil {
		t.Fatal(err)
	}
	go d.Run(t.Context(), nil)
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the second destination waited for the first")
	}
}
