package auth

import (
	"maps"
	"strings"
	"testing"
)

func TestCheckSecretLengths(t *testing.T) {
	long := strings.Repeat("k", MinKeyLength)
	short := strings.Repeat("s", MinKeyLength-1)
	agent := strings.Repeat("a", MinAgentSecretLength)
	check := func(env map[string]string) error {
		return CheckSecretLengths(func(name string) string { return env[name] })
	}
	if err := check(map[string]string{"RUNNERHUB_ADMIN_KEY": "", "RUNNERHUB_SCALESET_KEY": "", "RUNNERHUB_API_KEYS": ""}); err != nil {
		t.Errorf("nothing set: %v", err)
	}
	valid := map[string]string{
		"RUNNERHUB_ENROLLMENT_TOKEN": long,
		"RUNNERHUB_AGENT_SECRET":     agent,
		"RUNNERHUB_ADMIN_KEY":        " " + long + "\n",
		"RUNNERHUB_SCALESET_KEY":     long,
		"RUNNERHUB_API_KEYS":         long + ":admin:a, " + long + ":scaler,ignored-entry,x:no-such-role",
		"RUNNERHUB_VIEWER_KEY":       agent,
	}
	if err := check(valid); err != nil {
		t.Errorf("long secrets: %v", err)
	}
	for want, change := range map[string]map[string]string{
		"RUNNERHUB_ADMIN_KEY (or the file in RUNNERHUB_ADMIN_KEY_FILE) contains only spaces":       {"RUNNERHUB_ADMIN_KEY": "  ", "RUNNERHUB_ADMIN_KEY_FILE": "/run/key", "RUNNERHUB_API_KEYS": "  :admin:a"},
		"RUNNERHUB_SCALESET_KEY (or the file in RUNNERHUB_SCALESET_KEY_FILE) contains only spaces": {"RUNNERHUB_SCALESET_KEY": "\t\r\n ", "RUNNERHUB_SCALESET_KEY_FILE": "/run/key"},
		"RUNNERHUB_API_KEYS contains only spaces":                                                  {"RUNNERHUB_API_KEYS": "  "},
		"RUNNERHUB_ENROLLMENT_TOKEN is shorter than 16":                                            {"RUNNERHUB_ENROLLMENT_TOKEN": short},
		"RUNNERHUB_AGENT_SECRET is shorter than 32":                                                {"RUNNERHUB_AGENT_SECRET": agent[1:]},
		"RUNNERHUB_ADMIN_KEY is shorter than 16":                                                   {"RUNNERHUB_ADMIN_KEY": short, "RUNNERHUB_API_KEYS": short + ":admin:a"},
		"RUNNERHUB_SCALESET_KEY is shorter":                                                        {"RUNNERHUB_SCALESET_KEY": " " + short + " "},
		"RUNNERHUB_ADMIN_KEY (or the file in RUNNERHUB_ADMIN_KEY_FILE) is shorter":                 {"RUNNERHUB_ADMIN_KEY": short, "RUNNERHUB_ADMIN_KEY_FILE": "/run/key"},
		"RUNNERHUB_AGENT_SECRET (or the file in RUNNERHUB_AGENT_SECRET_FILE) is shorter":           {"RUNNERHUB_AGENT_SECRET": short, "RUNNERHUB_AGENT_SECRET_FILE": "/run/key"},
		"RUNNERHUB_VIEWER_KEY must be at least 32":                                                 {"RUNNERHUB_VIEWER_KEY": long},
		"RUNNERHUB_VIEWER_KEY (or the file in RUNNERHUB_VIEWER_KEY_FILE) must be at least 32":      {"RUNNERHUB_VIEWER_KEY": short, "RUNNERHUB_VIEWER_KEY_FILE": "/run/key"},
		"entry 2 of RUNNERHUB_API_KEYS (role scaler)":                                              {"RUNNERHUB_API_KEYS": long + ":admin:a," + short + ":scaler:s"},
		"entry 1 of RUNNERHUB_API_KEYS (role viewer)":                                              {"RUNNERHUB_API_KEYS": " " + short + " :viewer"},
		"entry 1 of RUNNERHUB_API_KEYS (role operator)":                                            {"RUNNERHUB_API_KEYS": short + ":operator:o"},
		"the key in entry 1 of RUNNERHUB_API_KEYS (role admin) is":                                 {"RUNNERHUB_API_KEYS": "abc:admin:local-admin"},
	} {
		env := maps.Clone(valid)
		maps.Copy(env, change)
		err := check(env)
		if err != nil && strings.Contains(err.Error(), "remove the setting") {
			t.Errorf("%s: the release stack requires that setting: %v", want, err)
		}
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "openssl rand -hex 32") || strings.Contains(err.Error(), short) || strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: err=%v", want, err)
		}
	}
}
