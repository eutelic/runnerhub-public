package main

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	dockerprovider "github.com/eutelic/runnerhub/internal/providers/docker"
)

// registryMirrorConfig reads the opt-in local registry mirror settings.
func registryMirrorConfig(getenv func(string) string) (dockerprovider.RegistryMirrorConfig, error) {
	var c dockerprovider.RegistryMirrorConfig
	if v := strings.TrimSpace(getenv("RUNNERHUB_DOCKER_REGISTRY_MIRROR")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return c, errors.New("RUNNERHUB_DOCKER_REGISTRY_MIRROR must be true or false")
		}
		c.Enabled = enabled
	}
	if !c.Enabled {
		return c, nil
	}
	c.Image = strings.TrimSpace(getenv("RUNNERHUB_DOCKER_REGISTRY_MIRROR_IMAGE"))
	c.MaxBytes = dockerprovider.DefaultRegistryMirrorMaxBytes
	if v := strings.TrimSpace(getenv("RUNNERHUB_DOCKER_REGISTRY_MIRROR_MAX_GIB")); v != "" {
		gib, err := strconv.ParseInt(v, 10, 64)
		if err != nil || gib < 1 || gib > math.MaxInt64>>30 {
			return c, fmt.Errorf("RUNNERHUB_DOCKER_REGISTRY_MIRROR_MAX_GIB must be a whole number of GiB, at least 1")
		}
		c.MaxBytes = gib << 30
	}
	return c, nil
}
