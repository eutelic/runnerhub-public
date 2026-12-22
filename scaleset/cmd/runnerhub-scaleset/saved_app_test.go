package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadSavedGitHubApp(t *testing.T) {
	dir := t.TempDir()
	if _, _, ok, err := readSavedGitHubApp(dir); ok || err != nil {
		t.Fatalf("empty dir: ok=%v err=%v", ok, err)
	}
	// A key without app.json is an incomplete write and is not used yet.
	if err := os.WriteFile(filepath.Join(dir, "private-key.pem"), []byte("PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := readSavedGitHubApp(dir); ok {
		t.Fatal("used an App before app.json existed")
	}
	if err := os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"client_id":"Iv23x","client_secret":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	id, key, ok, err := readSavedGitHubApp(dir)
	if err != nil || !ok || id != "Iv23x" || key != "PEM" {
		t.Fatalf("got %q %q %v %v", id, key, ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := readSavedGitHubApp(dir); err == nil {
		t.Fatal("accepted app.json without a client id")
	}
}

func TestWaitForSavedGitHubAppReturnsOnceWritten(t *testing.T) {
	dir := t.TempDir()
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(dir, "private-key.pem"), []byte("PEM"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"client_id":"Iv23y"}`), 0o600)
	}()
	id, key, err := waitForSavedGitHubApp(context.Background(), dir, 5*time.Millisecond)
	if err != nil || id != "Iv23y" || key != "PEM" {
		t.Fatalf("got %q %q %v", id, key, err)
	}
}
