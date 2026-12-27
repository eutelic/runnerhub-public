package auth

import (
	"fmt"
	"strings"
)

// The shortest secrets the control plane starts with. An admin, scaler or
// other API key needs as much as the enrollment token.
const (
	MinKeyLength             = 16
	MinEnrollmentTokenLength = 16
	MinAgentSecretLength     = 32
)

// CheckSecretLengths refuses configured secrets short enough to guess, before
// anything else looks at them. An empty or unset one is not refused here; an API
// key setting of only spaces is, as it would otherwise count as unset.
// Errors name the setting, never the value.
func CheckSecretLengths(getenv func(string) string) error {
	value := func(name string) string { return strings.TrimSpace(getenv(name)) }
	// The container entrypoint fills a setting from its _FILE variant, so name
	// that too when it is what the operator wrote.
	named := func(name string) string {
		if value(name+"_FILE") != "" {
			return name + " (or the file in " + name + "_FILE)"
		}
		return name
	}
	refuse := func(setting, need string) error {
		return fmt.Errorf("%s %s. Make a new one with \"openssl rand -hex 32\", replace the old one everywhere it is set and start RunnerHub again", setting, need)
	}
	for _, name := range []string{"RUNNERHUB_ADMIN_KEY", "RUNNERHUB_SCALESET_KEY", "RUNNERHUB_API_KEYS"} {
		// The entrypoint builds RUNNERHUB_API_KEYS from the first two, so they
		// come first here as well.
		if getenv(name) != "" && value(name) == "" {
			// Removing the setting is not advised: the release stack requires
			// the admin and scaler keys.
			want := "Put a key in it, for example one from \"openssl rand -hex 32\""
			if name == "RUNNERHUB_API_KEYS" {
				want = "Set key:role entries, with keys from \"openssl rand -hex 32\", or leave it empty"
			}
			return fmt.Errorf("%s contains only spaces. %s", named(name), want)
		}
	}
	tooShort := func(n int) string { return fmt.Sprintf("is shorter than %d characters", n) }
	// The admin and scaler keys are checked before RUNNERHUB_API_KEYS to name
	// the setting the operator wrote.
	for _, s := range []struct {
		name string
		min  int
	}{
		{"RUNNERHUB_ENROLLMENT_TOKEN", MinEnrollmentTokenLength},
		{"RUNNERHUB_AGENT_SECRET", MinAgentSecretLength},
		{"RUNNERHUB_ADMIN_KEY", MinKeyLength},
		{"RUNNERHUB_SCALESET_KEY", MinKeyLength},
	} {
		if v := value(s.name); v != "" && len(v) < s.min {
			return refuse(named(s.name), tooShort(s.min))
		}
	}
	for i, entry := range strings.Split(getenv("RUNNERHUB_API_KEYS"), ",") {
		for key, p := range ParseKeys(entry) {
			if len(key) < MinKeyLength {
				return refuse(fmt.Sprintf("the key in entry %d of RUNNERHUB_API_KEYS (role %s)", i+1, roleName(p.Role)), tooShort(MinKeyLength))
			}
		}
	}
	if v := value("RUNNERHUB_VIEWER_KEY"); v != "" && !viewerKeyPattern.MatchString(v) {
		return refuse(named("RUNNERHUB_VIEWER_KEY"), "must be at least 32 letters, digits, - or _")
	}
	return nil
}

func roleName(r Role) string {
	switch r {
	case RoleAdmin:
		return "admin"
	case RoleOperator:
		return "operator"
	case RoleScaler:
		return "scaler"
	default:
		return "viewer"
	}
}
