package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/deployer"
)

func TestServerLimitsHowLongARequestMayTakeToArrive(t *testing.T) {
	if server := newServer("", nil); server.ReadTimeout != time.Minute {
		t.Fatalf("limit is %s", server.ReadTimeout)
	}
}

func TestReadPrivateSecretAcceptsPrivateRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readPrivateSecret(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "secret-value\n" {
		t.Fatalf("secret=%q", got)
	}
}

func TestReadPrivateSecretRejectsUntrustedPathsAndFiles(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "private")
	if err := os.WriteFile(private, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	worldReadable := filepath.Join(dir, "world-readable")
	if err := os.WriteFile(worldReadable, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(worldReadable, 0o644); err != nil { // Test the unsafe mode even with a restrictive umask.
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "linked")
	if err := os.Symlink(private, symlink); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"relative-secret", worldReadable, symlink, dir} {
		t.Run(path, func(t *testing.T) {
			if _, err := readPrivateSecret(path); err == nil {
				t.Fatalf("readPrivateSecret(%q) unexpectedly succeeded", path)
			}
		})
	}
}

func TestValidatePrivateSecretFileInfoRejectsPathSwap(t *testing.T) {
	dir := t.TempDir()
	originalPath := filepath.Join(dir, "original")
	replacementPath := filepath.Join(dir, "replacement")
	for _, path := range []string{originalPath, replacementPath} {
		if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	original, err := os.Lstat(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := os.Stat(replacementPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := validatePrivateSecretFileInfo(original, replacement); err == nil {
		t.Fatal("replaced secret file identity was accepted")
	}
}

func TestConfiguredGHCRResolver(t *testing.T) {
	t.Run("unset returns nil", func(t *testing.T) {
		t.Setenv("RUNNERHUB_GHCR_USERNAME", "")
		t.Setenv("RUNNERHUB_GHCR_TOKEN_FILE", "")
		resolver, err := configuredGHCRResolver()
		if err != nil || resolver != nil {
			t.Fatalf("resolver=%#v err=%v", resolver, err)
		}
	})

	t.Run("partial configuration fails", func(t *testing.T) {
		t.Setenv("RUNNERHUB_GHCR_USERNAME", "runnerhub-bot")
		t.Setenv("RUNNERHUB_GHCR_TOKEN_FILE", "")
		if _, err := configuredGHCRResolver(); err == nil {
			t.Fatal("expected error when only username is set")
		}
	})

	t.Run("valid private secret file configures resolver", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ghcr-token")
		if err := os.WriteFile(path, []byte("ghp_readonly\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RUNNERHUB_GHCR_USERNAME", "runnerhub-bot")
		t.Setenv("RUNNERHUB_GHCR_TOKEN_FILE", path)
		resolver, err := configuredGHCRResolver()
		if err != nil {
			t.Fatal(err)
		}
		got, ok := resolver.(deployer.GHCRDigestResolver)
		if !ok || got.Username != "runnerhub-bot" || got.Token != "ghp_readonly" {
			t.Fatalf("unexpected resolver: %#v", resolver)
		}
	})
}
