package auth

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var viewerKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,}$`)

// AddViewerKey adds the optional standalone read-only key to keys, as returned
// by ParseKeys. An empty key changes nothing. A key that is also another
// credential is refused: it would replace that key's role, or give a metrics
// scraper the other credential's power. reserved maps setting names to their
// values. Errors name settings, never values.
func AddViewerKey(keys map[string]Principal, viewer string, reserved map[string]string) error {
	// ParseKeys and startup trim credentials the same way before using them.
	viewer = strings.TrimSpace(viewer)
	if viewer == "" {
		return nil
	}
	if !viewerKeyPattern.MatchString(viewer) {
		return errors.New("must be at least 32 letters, digits, - or _")
	}
	if len(keys) == 0 {
		// Without API keys, loopback callers are trusted as admin. A viewer key
		// alone would silently turn that off.
		return errors.New("needs an admin key in RUNNERHUB_API_KEYS, or RUNNERHUB_ADMIN_KEY with RUNNERHUB_SCALESET_KEY")
	}
	if _, used := keys[viewer]; used {
		return errors.New("must differ from every other RunnerHub API key")
	}
	for name, value := range reserved {
		if strings.TrimSpace(value) == viewer {
			return fmt.Errorf("must differ from %s", name)
		}
	}
	keys[viewer] = Principal{Name: "metrics", Role: RoleViewer}
	return nil
}
