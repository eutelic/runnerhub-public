// Package alertwebhook delivers durable fleet alert events to one
// administrator-configured HTTP endpoint.
package alertwebhook

import (
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	FormatJSON = "json"
	FormatNtfy = "ntfy"

	defaultDelay = 5 * time.Minute
	// The sampler runs once a minute, so a shorter delay could page for a blip
	// seen by only two samples.
	minDelay = 2 * time.Minute
	maxDelay = 24 * time.Hour

	envPrefix = "RUNNERHUB_ALERT_WEBHOOK_"
)

// Config is validated delivery configuration. URL, Token and SigningSecret are
// secrets: an ntfy topic or a webhook path is often the only credential.
type Config struct {
	URL           string
	Format        string
	Token         string
	SigningSecret string
	MinSeverity   string
	Delay         time.Duration
	AllowHTTP     bool
	// PublicURL is the dashboard base URL used for links; it may be empty.
	PublicURL string
}

// String keeps secrets out of logs if a Config is ever formatted.
func (Config) String() string   { return "alertwebhook.Config{redacted}" }
func (Config) GoString() string { return "alertwebhook.Config{redacted}" }

// ConfigFromEnv reads the RUNNERHUB_ALERT_WEBHOOK_* settings. It returns false
// when no URL is set. Errors never contain a configured value.
func ConfigFromEnv(publicURL string) (Config, bool, error) {
	var cfg Config
	target, err := secretEnv(os.Getenv, "URL")
	if err != nil || target == "" {
		return Config{}, false, err
	}
	cfg.URL = target
	if cfg.Token, err = secretEnv(os.Getenv, "TOKEN"); err != nil {
		return Config{}, false, err
	}
	if cfg.SigningSecret, err = secretEnv(os.Getenv, "SIGNING_SECRET"); err != nil {
		return Config{}, false, err
	}
	cfg.Format = strings.ToLower(plainEnv("FORMAT"))
	cfg.MinSeverity = strings.ToLower(plainEnv("MIN_SEVERITY"))
	if v := plainEnv("DELAY"); v != "" {
		if cfg.Delay, err = time.ParseDuration(v); err != nil || cfg.Delay <= 0 {
			return Config{}, false, errors.New(envPrefix + "DELAY must be a duration such as 5m")
		}
	}
	if v := plainEnv("ALLOW_HTTP"); v != "" {
		if cfg.AllowHTTP, err = strconv.ParseBool(v); err != nil {
			return Config{}, false, errors.New(envPrefix + "ALLOW_HTTP must be true or false")
		}
	}
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	cfg, err = cfg.validate()
	return cfg, err == nil, err
}

// SecretsFromEnv returns the token and signing secret by setting name, with the
// values ConfigFromEnv uses, so that other credentials can be compared with
// them. While no URL is set nothing uses the secrets, so one that cannot be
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

func (c Config) validate() (Config, error) {
	switch c.Format {
	case "":
		c.Format = FormatJSON
	case FormatJSON, FormatNtfy:
	default:
		return Config{}, errors.New(envPrefix + "FORMAT must be json or ntfy")
	}
	switch c.MinSeverity {
	case "":
		c.MinSeverity = "warning"
	case "warning", "critical":
	default:
		return Config{}, errors.New(envPrefix + "MIN_SEVERITY must be warning or critical")
	}
	if c.Delay == 0 {
		c.Delay = defaultDelay
	}
	if c.Delay < minDelay || c.Delay > maxDelay {
		return Config{}, fmt.Errorf("%sDELAY must be between %s and %s", envPrefix, minDelay, maxDelay)
	}
	if strings.ContainsAny(c.Token, "\r\n") {
		return Config{}, errors.New(envPrefix + "TOKEN must be a single line")
	}
	u, err := parseEndpoint(c.URL)
	if err != nil {
		return Config{}, err
	}
	if u.Scheme == "http" && !c.AllowHTTP && !localHost(u.Hostname()) {
		return Config{}, errors.New(envPrefix + "URL must use https; http is allowed only for localhost or a loopback or private IP address, or with " + envPrefix + "ALLOW_HTTP=true")
	}
	if c.Format == FormatNtfy {
		if _, topic := splitTopic(u); topic == "" {
			return Config{}, errors.New(envPrefix + "URL must end with the ntfy topic, such as https://ntfy.example.com/topic")
		}
	}
	return c, nil
}

// parseEndpoint never wraps url.Parse errors: they quote the whole URL.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, errors.New(envPrefix + "URL must be an absolute https URL")
	}
	if u.User != nil {
		return nil, errors.New(envPrefix + "URL must not contain credentials; use " + envPrefix + "TOKEN")
	}
	if u.Fragment != "" {
		return nil, errors.New(envPrefix + "URL must not contain a fragment")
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
