package main

import (
	"testing"

	dockerprovider "github.com/eutelic/runnerhub/internal/providers/docker"
)

func TestRegistryMirrorConfig(t *testing.T) {
	const (
		on    = "RUNNERHUB_DOCKER_REGISTRY_MIRROR"
		image = "RUNNERHUB_DOCKER_REGISTRY_MIRROR_IMAGE"
		limit = "RUNNERHUB_DOCKER_REGISTRY_MIRROR_MAX_GIB"
	)
	for name, tc := range map[string]struct {
		env     map[string]string
		want    dockerprovider.RegistryMirrorConfig
		wantErr bool
	}{
		"unset":                    {},
		"blank":                    {env: map[string]string{on: " "}},
		"off ignores other values": {env: map[string]string{on: "false", limit: "lots", image: "registry:3"}},
		"defaults":                 {env: map[string]string{on: "true"}, want: dockerprovider.RegistryMirrorConfig{Enabled: true, MaxBytes: 20 << 30}},
		"custom":                   {env: map[string]string{on: "1", limit: "50", image: "r@sha256:x"}, want: dockerprovider.RegistryMirrorConfig{Enabled: true, MaxBytes: 50 << 30, Image: "r@sha256:x"}},
		"bad switch":               {env: map[string]string{on: "yes please"}, wantErr: true},
		"zero limit":               {env: map[string]string{on: "true", limit: "0"}, wantErr: true},
		"unit in limit":            {env: map[string]string{on: "true", limit: "20GB"}, wantErr: true},
		"overflowing limit":        {env: map[string]string{on: "true", limit: "9223372036854775807"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := registryMirrorConfig(func(k string) string { return tc.env[k] })
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v, want error=%t", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
