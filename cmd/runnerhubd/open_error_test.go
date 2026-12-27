package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/store"
)

func TestOpenErrorSaysWhatToDo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	sound, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	noFile := filepath.Join(t.TempDir(), "missing", "runnerhub.db")
	for name, test := range map[string]struct {
		path, want string
		content    []byte
	}{
		"not a database": {path, "RUNNERHUB_DB may name the wrong file", bytes.Repeat([]byte("x"), 8192)},
		"cut short":      {path, "Restore a snapshot", sound[:len(sound)/2]},
		"no directory":   {noFile, "permissions of its directory", nil},
	} {
		t.Run(name, func(t *testing.T) {
			if test.content != nil {
				if err := os.WriteFile(test.path, test.content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := store.OpenSQLite(test.path)
			if err == nil {
				t.Fatal("opened")
			}
			if got := explainOpenError(test.path, err).Error(); !strings.Contains(got, test.path) || !strings.Contains(got, test.want) {
				t.Errorf("got %q, want the path and %q", got, test.want)
			}
		})
	}

	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openStoreAt(context.Background(), path, "new", newBackups(path), func(string) {}); err == nil || !strings.Contains(err.Error(), "Restore a snapshot") {
		t.Errorf("startup error = %v", err)
	}
}
