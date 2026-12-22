package dbbackup

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// databaseFile returns the absolute file behind a RUNNERHUB_DB value with
// links resolved, so locks and SQLite's own companion files are found under
// one name. It is empty for a database without a file, such as ":memory:".
func databaseFile(dsn string) (string, error) {
	name, options, _ := strings.Cut(dsn, "?")
	if strings.HasPrefix(name, "file:") {
		return uriFile(name, options)
	}
	if name == "" || name == ":memory:" { // SQLite uses a temporary file for "".
		return "", nil
	}
	return resolve(name)
}

// resolve follows links the way opening name does, also when the last file
// does not exist yet. Cleaning a path that still has links in it would be
// wrong: "link/.." is the parent of the directory that link points to.
func resolve(name string) (string, error) {
	const maxLinks = 40 // Like Linux.
	for range maxLinks {
		if !filepath.IsAbs(name) {
			wd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			name = wd + string(filepath.Separator) + name
		}
		if real, err := filepath.EvalSymlinks(name); err == nil {
			return real, nil
		}
		dir, file := filepath.Split(name)
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return filepath.Clean(name), nil // SQLite cannot open it either.
		}
		name = filepath.Join(dir, file)
		target, err := os.Readlink(name)
		if err != nil {
			return name, nil // A missing file, not a link to one.
		}
		if !filepath.IsAbs(target) {
			target = dir + string(filepath.Separator) + target
		}
		name = target
	}
	return "", fmt.Errorf("resolve RUNNERHUB_DB: too many links in %s", name)
}

// uriFile asks SQLite, the authority on its URIs, for the file. It leaves out
// the driver's own options, such as _pragma: those run statements, which fail
// on a damaged or partly restored database. Without them nothing is read.
func uriFile(name, options string) (string, error) {
	kept := slices.DeleteFunc(strings.Split(options, "&"), func(option string) bool {
		key, _, _ := strings.Cut(option, "=")
		key, err := url.QueryUnescape(key)
		return err != nil || strings.HasPrefix(key, "_")
	})
	db, err := sql.Open("sqlite", name+"?"+strings.Join(kept, "&"))
	if err != nil {
		return "", err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var seq int
	var schema, file string
	if err := db.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &schema, &file); err != nil {
		return "", fmt.Errorf("resolve RUNNERHUB_DB: %w", err)
	}
	return file, nil
}
