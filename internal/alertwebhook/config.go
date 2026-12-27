// Package alertwebhook delivers durable fleet alert events to
// administrator-configured HTTP endpoints.
package alertwebhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	FormatJSON    = "json"
	FormatNtfy    = "ntfy"
	FormatSlack   = "slack"
	FormatDiscord = "discord"

	// DefaultName is how the destination in RUNNERHUB_ALERT_WEBHOOK_URL is
	// shown. Its Config and its stored events have no name.
	DefaultName     = "default"
	maxDestinations = 10

	defaultDelay = 5 * time.Minute
	// The sampler runs once a minute, so a shorter delay could page for a blip
	// seen by only two samples.
	minDelay = 2 * time.Minute
	maxDelay = 24 * time.Hour

	envPrefix = "RUNNERHUB_ALERT_WEBHOOK_"
)

// Kinds are the alert causes that a destination can be limited to.
var Kinds = []string{"host_offline", "lost_cleanup_full", "listener_error", "listener_heartbeat_stale", "listener_outage", "no_ready_listeners",
	"runtime_degraded", "worker_cleanup_backlog", "runner_startup_failures", "shared_machine_placement_domain", "egress_isolation_lost", "host_wake_failed",
	"runner_version_refused", "runner_version_support", "runners_exposed", "pool_repository_not_found"}

var (
	validName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	errBadName = fmt.Errorf("%sDESTINATIONS: every destination needs a name of up to 32 lowercase letters, digits, - or _, other than %q", envPrefix, DefaultName)
)

// Config is the delivery configuration of one destination. URL, Token and SigningSecret are
// secrets: an ntfy topic or a webhook path is often the only credential.
type Config struct {
	// Name identifies the destination in stored events; see DefaultName.
	Name          string
	URL           string
	Format        string
	Token         string
	SigningSecret string
	MinSeverity   string
	Kinds         []string // empty means every kind
	Delay         time.Duration
	AllowHTTP     bool
	// PublicURL is the dashboard base URL used for links; it may be empty.
	PublicURL string
}

// String keeps secrets out of logs if a Config is ever formatted.
func (Config) String() string   { return "alertwebhook.Config{redacted}" }
func (Config) GoString() string { return "alertwebhook.Config{redacted}" }

// ConfigFromEnv reads the RUNNERHUB_ALERT_WEBHOOK_* settings: the destination in
// _URL first, then those in _DESTINATIONS. It returns none when neither is set.
// Errors never contain a configured value, except the name of a destination.
func ConfigFromEnv(publicURL string) ([]Config, error) {
	first := Config{PublicURL: strings.TrimRight(strings.TrimSpace(publicURL), "/")}
	target, err := secretEnv(os.Getenv, "URL")
	if err != nil {
		return nil, err
	}
	more, err := destinationsEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if target == "" {
		warnUnusedEnv(len(more))
	}
	if target == "" && len(more) == 0 {
		return nil, nil
	}
	if v := plainEnv("DELAY"); v != "" {
		if first.Delay, err = time.ParseDuration(v); err != nil || first.Delay <= 0 {
			return nil, errors.New(envPrefix + "DELAY must be a duration such as 5m")
		}
	}
	if v := plainEnv("ALLOW_HTTP"); v != "" {
		if first.AllowHTTP, err = strconv.ParseBool(v); err != nil {
			return nil, errors.New(envPrefix + "ALLOW_HTTP must be true or false")
		}
	}
	var all []Config
	if target != "" {
		cfg := first
		cfg.URL = target
		if cfg.Token, err = secretEnv(os.Getenv, "TOKEN"); err != nil {
			return nil, err
		}
		if cfg.SigningSecret, err = secretEnv(os.Getenv, "SIGNING_SECRET"); err != nil {
			return nil, err
		}
		cfg.Format, cfg.MinSeverity = plainEnv("FORMAT"), plainEnv("MIN_SEVERITY")
		if v := plainEnv("KINDS"); v != "" {
			cfg.Kinds = strings.Split(v, ",")
		}
		all = append(all, cfg)
	}
	for _, d := range more {
		if d.Name == "" {
			return nil, errBadName // only the destination in _URL has none
		}
		cfg := first
		cfg.Name, cfg.URL, cfg.Format, cfg.Token, cfg.SigningSecret = d.Name, strings.TrimSpace(d.URL), d.Format, strings.TrimSpace(d.Token), strings.TrimSpace(d.SigningSecret)
		cfg.MinSeverity, cfg.Kinds = d.MinSeverity, d.Kinds
		all = append(all, cfg)
	}
	return validateAll(all)
}

// warnUnusedEnv logs settings that have no effect without a URL, given the
// number of entries in the list. It never logs a value.
func warnUnusedEnv(listed int) {
	if listed == 0 {
		if plainEnv("DESTINATIONS") != "" || plainEnv("DESTINATIONS_FILE") != "" {
			log.Printf("alert webhook is off: the list in %sDESTINATIONS is empty", envPrefix)
		}
		return
	}
	var unused []string
	// The compose files always set the defaults.
	for name, standard := range map[string]string{"FORMAT": FormatJSON, "MIN_SEVERITY": "warning", "KINDS": "", "TOKEN": "", "TOKEN_FILE": "", "SIGNING_SECRET": "", "SIGNING_SECRET_FILE": ""} {
		if v := plainEnv(name); v != "" && !strings.EqualFold(v, standard) {
			unused = append(unused, envPrefix+name)
		}
	}
	if len(unused) > 0 {
		slices.Sort(unused)
		log.Printf("alert webhook: ignoring %s, which only apply to %sURL; set them for each entry of %sDESTINATIONS instead", strings.Join(unused, ", "), envPrefix, envPrefix)
	}
}

// destination is one entry of RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS.
type destination struct {
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	Format        string   `json:"format"`
	Token         string   `json:"token"`
	SigningSecret string   `json:"signingSecret"`
	MinSeverity   string   `json:"minSeverity"`
	Kinds         []string `json:"kinds"`
}

// destinationsEnv never reports the parser's own error, which can quote the
// value.
func destinationsEnv(getenv func(string) string) ([]destination, error) {
	raw, err := secretEnv(getenv, "DESTINATIONS")
	if err != nil || raw == "" {
		return nil, err
	}
	var out []destination
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, errors.New(envPrefix + "DESTINATIONS must be a JSON list of objects with name, url, and optionally format, token, signingSecret, minSeverity and kinds")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New(envPrefix + "DESTINATIONS must be a single JSON list")
	}
	return out, nil
}

// validateAll checks each destination, and that events cannot be mixed up
// between two of them.
func validateAll(all []Config) ([]Config, error) {
	if len(all) > maxDestinations {
		return nil, fmt.Errorf("alert notifications support at most %d destinations", maxDestinations)
	}
	out := make([]Config, 0, len(all))
	seen := map[string]bool{}
	for i, cfg := range all {
		if cfg.Name == "" && i > 0 || cfg.Name != "" && (!validName.MatchString(cfg.Name) || cfg.Name == DefaultName) {
			return nil, errBadName
		}
		if seen[cfg.Name] {
			return nil, fmt.Errorf("%sDESTINATIONS: the name %q is used twice", envPrefix, cfg.Name)
		}
		seen[cfg.Name] = true
		cfg, err := cfg.validate()
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, nil
}

// SecretsFromEnv returns the tokens and signing secrets by setting name, with
// the values ConfigFromEnv uses, so that other credentials can be compared with
// them. While no URL is set nothing uses its secrets, so one that cannot be
// read is logged instead of returned as an error. Neither contains a value.
func SecretsFromEnv(getenv func(string) string) (map[string]string, error) {
	target, err := secretEnv(getenv, "URL")
	if err != nil {
		return nil, err
	}
	secrets := map[string]string{}
	for _, name := range []string{"TOKEN", "SIGNING_SECRET"} {
		v, err := secretEnv(getenv, name)
		if err != nil && target != "" {
			return nil, err
		}
		if err != nil {
			log.Printf("alert webhook is off, so an unused secret was not compared with other keys: %v", err)
			continue
		}
		secrets[envPrefix+name] = v
	}
	more, err := destinationsEnv(getenv)
	if err != nil {
		return nil, err
	}
	for i, d := range more {
		at := fmt.Sprintf("%sDESTINATIONS entry %d ", envPrefix, i+1)
		secrets[at+"token"], secrets[at+"signingSecret"] = strings.TrimSpace(d.Token), strings.TrimSpace(d.SigningSecret)
	}
	return secrets, nil
}

func plainEnv(name string) string { return strings.TrimSpace(os.Getenv(envPrefix + name)) }

// secretEnv reads a value, or the file named by its _FILE variant.
func secretEnv(getenv func(string) string, name string) (string, error) {
	if v := strings.TrimSpace(getenv(envPrefix + name)); v != "" {
		return v, nil
	}
	path := strings.TrimSpace(getenv(envPrefix + name + "_FILE"))
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path) // #nosec G304 G703 -- trusted service configuration.
	if err != nil {
		return "", fmt.Errorf("cannot read the file set in %s%s_FILE", envPrefix, name)
	}
	v := strings.TrimSpace(string(data))
	if v == "" {
		return "", fmt.Errorf("the file set in %s%s_FILE is empty", envPrefix, name)
	}
	return v, nil
}

// setting names one of the destination's settings in an error.
func (c Config) setting(env, field string) string {
	if c.Name == "" {
		return envPrefix + env
	}
	return fmt.Sprintf("%sDESTINATIONS: %s of %q", envPrefix, field, c.Name)
}

func (c Config) validate() (Config, error) {
	c.Format = strings.ToLower(strings.TrimSpace(c.Format))
	switch c.Format {
	case "":
		c.Format = FormatJSON
	case FormatJSON, FormatNtfy, FormatSlack, FormatDiscord:
	default:
		return Config{}, errors.New(c.setting("FORMAT", "format") + " must be json, ntfy, slack or discord")
	}
	c.MinSeverity = strings.ToLower(strings.TrimSpace(c.MinSeverity))
	switch c.MinSeverity {
	case "":
		c.MinSeverity = "warning"
	case "warning", "critical":
	default:
		return Config{}, errors.New(c.setting("MIN_SEVERITY", "minSeverity") + " must be warning or critical")
	}
	kinds := make([]string, 0, len(c.Kinds))
	for _, kind := range c.Kinds {
		kind = strings.ToLower(strings.TrimSpace(kind))
		if !slices.Contains(Kinds, kind) {
			// A misspelled kind would silently drop alerts.
			return Config{}, errors.New(c.setting("KINDS", "kinds") + " may only contain " + strings.Join(Kinds, ", "))
		}
		kinds = append(kinds, kind)
	}
	c.Kinds = kinds
	if c.Delay == 0 {
		c.Delay = defaultDelay
	}
	if c.Delay < minDelay || c.Delay > maxDelay {
		return Config{}, fmt.Errorf("%sDELAY must be between %s and %s", envPrefix, minDelay, maxDelay)
	}
	if strings.ContainsAny(c.Token, "\r\n") {
		return Config{}, errors.New(c.setting("TOKEN", "token") + " must be a single line")
	}
	u, err := c.endpoint()
	if err != nil {
		return Config{}, err
	}
	if u.Scheme == "http" && !c.AllowHTTP && !localHost(u.Hostname()) {
		return Config{}, errors.New(c.setting("URL", "url") + " must use https; http is allowed only for localhost or a loopback or private IP address, or with " + envPrefix + "ALLOW_HTTP=true")
	}
	if c.Format == FormatNtfy {
		if _, topic := splitTopic(u); topic == "" {
			return Config{}, errors.New(c.setting("URL", "url") + " must end with the ntfy topic, such as https://ntfy.example.com/topic")
		}
	}
	return c, nil
}

// endpoint never wraps url.Parse errors: they quote the whole URL.
func (c Config) endpoint() (*url.URL, error) {
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, errors.New(c.setting("URL", "url") + " must be an absolute https URL")
	}
	if u.User != nil {
		return nil, errors.New(c.setting("URL", "url") + " must not contain credentials; use " + c.setting("TOKEN", "token"))
	}
	if u.Fragment != "" {
		return nil, errors.New(c.setting("URL", "url") + " must not contain a fragment")
	}
	return u, nil
}

func splitTopic(u *url.URL) (base string, topic string) {
	path := strings.TrimRight(u.Path, "/")
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return "", ""
	}
	root := *u
	root.Path, root.RawPath = path[:i+1], ""
	return root.String(), path[i+1:]
}

func localHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && localIP(ip)
}

func localIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate()
}

// forbiddenIP blocks destinations that are never a webhook receiver, mainly
// cloud instance metadata services.
func forbiddenIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip == netip.MustParseAddr("fd00:ec2::254")
}

// SeverityRank orders alert severities; unknown values rank as warning.
func SeverityRank(severity string) int {
	switch severity {
	case "":
		return 0
	case "critical":
		return 2
	default:
		return 1
	}
}
