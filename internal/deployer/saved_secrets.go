package deployer

import (
	"errors"
	"os"
	"path/filepath"
)

// SavedSecrets returns the credentials that deployer setup saved under root, by
// description. It is empty when no deployer was set up. The workflow token is
// not included, as only its hash is saved.
func SavedSecrets(root string) (map[string]string, error) {
	out := map[string]string{}
	for file, name := range map[string]string{
		"truenas-api-key":           "the TrueNAS API key saved for the deployer",
		"runnerhub-maintenance-key": "the maintenance key saved for the deployer",
	} {
		value, err := os.ReadFile(filepath.Join(root, "secrets", file)) // #nosec G304 -- trusted service configuration.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[name] = string(value)
	}
	return out, nil
}
