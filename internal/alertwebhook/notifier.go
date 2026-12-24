package alertwebhook

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

const (
	requestTimeout = 10 * time.Second
	pollInterval   = 15 * time.Second
	// On shutdown a request in flight gets a little longer, and its result is
	// then saved. Together they fit Docker's default 10-second stop timeout.
	shutdownGrace = 4 * time.Second
	saveTimeout   = 3 * time.Second
	// Attempts back off 30s, 1m, 2m ... up to 30m, about two hours in total.
	maxAttempts  = 10
	firstBackoff = 30 * time.Second
	maxBackoff   = 30 * time.Minute
	// maxPayloadPools bounds the request for very large fleets.
	maxPayloadPools = 50
)

var errBlockedAddress = errors.New("destination address is not allowed")

// Notifier sends one destination's queued events from the durable outbox. All
// HTTP happens on its own goroutine (or a test request's), never inside a store
// transaction.
type Notifier struct {
	cfg    Config
	target string // final request URL
	topic  string
	store  store.FleetAlertDeliveryStore
	client *http.Client
	wake   chan struct{}
	now    func() time.Time
}

// String keeps secrets out of logs if a Notifier is ever formatted.
func (*Notifier) String() string   { return "alertwebhook.Notifier{redacted}" }
func (*Notifier) GoString() string { return "alertwebhook.Notifier{redacted}" }

func newNotifier(cfg Config, st store.Store) (*Notifier, error) {
	cfg, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	outbox, ok := st.(store.FleetAlertDeliveryStore)
	if !ok {
		return nil, errors.New("alert webhook delivery requires the durable store")
	}
	u, err := cfg.endpoint()
	if err != nil {
		return nil, err
	}
	n := &Notifier{cfg: cfg, target: u.String(), store: outbox, wake: make(chan struct{}, 1), now: func() time.Time { return time.Now().UTC() }}
	if cfg.Format == FormatNtfy {
		n.target, n.topic = splitTopic(u)
	}
	if cfg.Format == FormatDiscord {
		// Without wait, Discord answers 204 even if it drops the message.
		q := u.Query()
		q.Set("wait", "true")
		u.RawQuery = q.Encode()
		n.target = u.String()
	}
	requireLocal := u.Scheme == "http" && !cfg.AllowHTTP
	dialer := &net.Dialer{Timeout: requestTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		// Runs after DNS resolution, so a name cannot point somewhere forbidden.
		addr, err := netip.ParseAddrPort(address)
		if err != nil || forbiddenIP(addr.Addr()) || (requireLocal && !localIP(addr.Addr())) {
			return errBlockedAddress
		}
		return nil
	}}
	n.client = &http.Client{
		Timeout: requestTimeout,
		// No proxy: it would see the request and bypass the address check.
		Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true,
			TLSHandshakeTimeout: requestTimeout, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}},
		// Following a redirect could send the token or topic elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return n, nil
}

// Name identifies the destination in stored events; it is empty for the one in
// RUNNERHUB_ALERT_WEBHOOK_URL.
func (n *Notifier) Name() string        { return n.cfg.Name }
func (n *Notifier) MinSeverity() string { return n.cfg.MinSeverity }
func (n *Notifier) Format() string      { return n.cfg.Format }

// Kinds are the alert causes to send; empty means all.
func (n *Notifier) Kinds() []string { return n.cfg.Kinds }

// DisplayName is Name for people.
func (n *Notifier) DisplayName() string { return cmp.Or(n.cfg.Name, DefaultName) }

// Wants reports whether alerts with this cause and severity go here.
func (n *Notifier) Wants(cause, severity string) bool {
	return SeverityRank(severity) >= SeverityRank(n.cfg.MinSeverity) && (len(n.cfg.Kinds) == 0 || slices.Contains(n.cfg.Kinds, cause))
}

// Endpoint is the scheme and host only; the path and query may be secret.
func (n *Notifier) Endpoint() string {
	u, err := url.Parse(n.target)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Wake asks Run to look for due events now. It never blocks.
func (n *Notifier) Wake() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// run delivers due events until ctx ends; see Dispatcher.Run.
func (n *Notifier) run(ctx context.Context, held func(context.Context) bool) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		for ctx.Err() == nil && (held == nil || !held(ctx)) {
			sent, err := n.deliverNext(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("alert webhook %s: delivery state: %v", n.DisplayName(), err)
			}
			if err != nil || !sent {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-n.wake:
		}
	}
}

func (n *Notifier) deliverNext(ctx context.Context) (bool, error) {
	now := n.now()
	// The claim is a lease longer than the request, so a crash or a failed
	// write below ends in a retry of the same event ID.
	d, ok, err := n.store.ClaimFleetAlertDelivery(ctx, n.cfg.Name, now, now.Add(firstBackoff+requestTimeout))
	if err != nil || !ok {
		return false, err
	}
	sendCtx, stopSend := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSend()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(shutdownGrace, stopSend) })()
	res := n.send(sendCtx, d)
	if ctx.Err() != nil && res.uncertain {
		return false, nil // Shutting down: the lease already schedules a retry.
	}
	d = applyResult(d, res)
	if d.State == store.DeliveryPending {
		if d.Attempts >= maxAttempts {
			d.State = store.DeliveryFailed
		} else {
			d.NextAttemptAt = n.now().Add(max(backoff(d.Attempts), min(res.retryAfter, maxBackoff)))
		}
	}
	if d.State != store.DeliveryDelivered {
		log.Printf("alert webhook %s: event %s attempt %d of %d failed: %s", n.DisplayName(), d.ID, d.Attempts, maxAttempts, d.LastError)
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	return true, n.store.FinishFleetAlertDelivery(saveCtx, d)
}

func applyResult(d store.FleetAlertDelivery, res result) store.FleetAlertDelivery {
	d.LastStatus, d.LastError = res.status, res.err
	d.Uncertain = d.Uncertain || res.uncertain
	if res.err == "" {
		d.State = store.DeliveryDelivered
	}
	return d
}

func backoff(attempts int) time.Duration {
	return min(firstBackoff<<max(attempts-1, 0), maxBackoff)
}

// sendTest makes one attempt to send a test event and records its outcome.
func (n *Notifier) sendTest(ctx context.Context) (store.FleetAlertDelivery, error) {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	now := n.now()
	d := store.FleetAlertDelivery{
		ID: hex.EncodeToString(id), Destination: n.cfg.Name, IncidentID: "test", Event: store.FleetAlertEventTest, State: store.DeliveryFailed,
		CreatedAt: now, LastAttemptAt: now, Attempts: 1,
		Alert: store.FleetAlert{ID: "test", Title: "RunnerHub test notification", Severity: "warning", Cause: "test",
			Detail: "Fleet alert delivery is working. No action is needed.", FirstSeenAt: now},
	}
	d = applyResult(d, n.send(ctx, d))
	// Record the outcome even if the requester has gone away.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return d, n.store.FinishFleetAlertDelivery(saveCtx, d)
}

type result struct {
	status     int
	err        string // sanitized; empty means delivered
	uncertain  bool   // the receiver may have processed the request
	retryAfter time.Duration
}

func (n *Notifier) send(ctx context.Context, d store.FleetAlertDelivery) result {
	body, err := n.body(d)
	if err != nil {
		return result{err: "could not encode the notification"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.target, bytes.NewReader(body))
	if err != nil {
		return result{err: "could not build the request"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "RunnerHub")
	req.Header.Set("X-RunnerHub-Event", d.Event)
	req.Header.Set("X-RunnerHub-Event-Id", d.ID)
	if n.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	}
	if n.cfg.SigningSecret != "" {
		timestamp := strconv.FormatInt(n.now().Unix(), 10)
		req.Header.Set("X-RunnerHub-Timestamp", timestamp)
		req.Header.Set("X-RunnerHub-Signature", "sha256="+sign(n.cfg.SigningSecret, timestamp, body))
	}
	res, err := n.client.Do(req)
	if err != nil {
		reason, uncertain := classify(err)
		return result{err: reason, uncertain: uncertain}
	}
	defer res.Body.Close()
	// The body is untrusted and may echo secrets, so it is never reported.
	_, _ = io.CopyN(io.Discard, res.Body, 4<<10)
	out := result{status: res.StatusCode}
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
	case res.StatusCode >= 300 && res.StatusCode < 400:
		out.err = "HTTP " + strconv.Itoa(res.StatusCode) + ": redirects are not followed"
	default:
		out.err = "HTTP " + strconv.Itoa(res.StatusCode)
		// A gateway may give up after the receiver accepted the event.
		out.uncertain = res.StatusCode == http.StatusBadGateway || res.StatusCode == http.StatusGatewayTimeout
		if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 {
			out.retryAfter = time.Duration(min(seconds, int(maxBackoff/time.Second))) * time.Second
		}
	}
	return out
}

func sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// classify maps a transport error to fixed text. Go's errors quote the URL.
func classify(err error) (reason string, uncertain bool) {
	var dns *net.DNSError
	var op *net.OpError
	var cert *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var record tls.RecordHeaderError
	var timeout net.Error
	switch {
	case errors.Is(err, errBlockedAddress):
		return errBlockedAddress.Error(), false
	case errors.As(err, &dns):
		return "host name lookup failed", false
	case errors.As(err, &cert), errors.As(err, &authority), errors.As(err, &record):
		return "TLS verification failed", false
	case errors.As(err, &op) && op.Op == "dial":
		return "connection failed", false
	case errors.As(err, &timeout) && timeout.Timeout():
		return "request timed out", true
	default:
		return "request failed before a response arrived", true
	}
}

type payload struct {
	Version    int          `json:"version"`
	Event      string       `json:"event"`
	EventID    string       `json:"eventId"`
	IncidentID string       `json:"incidentId"`
	OccurredAt time.Time    `json:"occurredAt"`
	Alert      payloadAlert `json:"alert"`
	URL        string       `json:"url,omitempty"`
}

type payloadAlert struct {
	ID                string        `json:"id"`
	Title             string        `json:"title"`
	Detail            string        `json:"detail"`
	Severity          string        `json:"severity"`
	Cause             string        `json:"cause"`
	AffectedType      string        `json:"affectedType,omitempty"`
	AffectedID        string        `json:"affectedId,omitempty"`
	Repository        string        `json:"repository,omitempty"`
	AffectedPoolCount int           `json:"affectedPoolCount,omitempty"`
	AffectedPools     []payloadPool `json:"affectedPools,omitempty"`
	FirstSeenAt       time.Time     `json:"firstSeenAt"`
	ResolvedAt        time.Time     `json:"resolvedAt,omitzero"`
}

type payloadPool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ntfyMessage struct {
	Topic    string   `json:"topic"`
	Title    string   `json:"title"`
	Message  string   `json:"message"`
	Priority int      `json:"priority"`
	Tags     []string `json:"tags"`
	Click    string   `json:"click,omitempty"`
}

func (n *Notifier) body(d store.FleetAlertDelivery) ([]byte, error) {
	link := ""
	if n.cfg.PublicURL != "" {
		link = n.cfg.PublicURL + "/"
	}
	switch n.cfg.Format {
	case FormatSlack:
		return json.Marshal(slackBody(d, link))
	case FormatDiscord:
		return json.Marshal(discordBody(d, link))
	case FormatNtfy:
		msg := ntfyMessage{Topic: n.topic, Title: d.Alert.Title, Message: d.Alert.Detail, Priority: 4, Tags: []string{"warning"}, Click: link}
		switch {
		case d.Event == store.FleetAlertEventResolve:
			msg.Title, msg.Priority, msg.Tags = "Resolved: "+msg.Title, 3, []string{"white_check_mark"}
		case d.Event == store.FleetAlertEventTest:
			msg.Priority, msg.Tags = 3, []string{"bell"}
		case d.Alert.Severity == "critical":
			msg.Priority, msg.Tags = 5, []string{"rotating_light"}
		}
		return json.Marshal(msg)
	}
	a := d.Alert
	out := payload{Version: 1, Event: d.Event, EventID: d.ID, IncidentID: d.IncidentID, OccurredAt: d.CreatedAt, URL: link,
		Alert: payloadAlert{ID: a.ID, Title: a.Title, Detail: a.Detail, Severity: a.Severity, Cause: a.Cause, AffectedType: a.AffectedType,
			AffectedID: a.AffectedID, Repository: a.Repository, AffectedPoolCount: len(a.AffectedPools), FirstSeenAt: a.FirstSeenAt, ResolvedAt: a.ResolvedAt}}
	for _, p := range a.AffectedPools[:min(len(a.AffectedPools), maxPayloadPools)] {
		out.Alert.AffectedPools = append(out.Alert.AffectedPools, payloadPool{ID: p.ID, Name: p.Name})
	}
	return json.Marshal(out)
}
