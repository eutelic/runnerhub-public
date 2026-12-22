//go:build !localtest && unix

package dbbackup

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// The database that is locked, copied and restored must be the one SQLite
// opens, however its name leads there.
func TestDatabaseFileIsTheOneSQLiteOpens(t *testing.T) {
	build := func(t *testing.T) string {
		root := t.TempDir()
		for _, dir := range []string{"real/deep/dir", "work"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for link, target := range map[string]string{
			"link":            filepath.Join(root, "real/deep/dir"),
			"relative":        "real/deep",
			"file.db":         "real/there.db",
			"dangling.db":     "link/../later.db",
			"dangling-abs.db": filepath.Join(root, "link/../later-abs.db"),
			"chain.db":        "dangling.db",
			"cwd":             "work",
		} {
			if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"there.db", "real/there.db", "real/deep/there.db", "real/deep/dir/there.db"} {
			rawExec(t, filepath.Join(root, name), "CREATE TABLE t(x)")
		}
		return root
	}
	for _, name := range []string{
		"there.db", "./there.db", "link/there.db", "link/../there.db", "link/../../there.db", "relative/../there.db",
		"link//..//./there.db", "file.db", "missing.db", "link/missing.db", "link/../missing.db", "relative/../missing.db",
		"dangling.db", "dangling-abs.db", "chain.db", "work/../link/../there.db",
	} {
		for _, form := range []struct{ prefix, before, options string }{
			{"", "", ""}, {"", "", "?_pragma=busy_timeout(1)"}, {"", "../", ""}, {"file:", "", ""}, {"file:", "", "?_pragma=busy_timeout(1)"},
		} {
			for _, absolute := range []bool{true, false} {
				root := build(t)
				value := form.before + name
				if absolute {
					if form.before != "" {
						continue
					}
					value = root + "/" + name
				} else if form.before != "" {
					t.Chdir(filepath.Join(root, "cwd")) // Through a link itself.
				} else {
					t.Chdir(root)
				}
				value = form.prefix + value + form.options
				got, err := databaseFile(value)
				if err != nil {
					t.Errorf("%s: %v", value, err)
					continue
				}
				if _, err := os.Stat(got); form.prefix == "" && filepath.Base(name) != "there.db" && name != "file.db" && err == nil {
					t.Errorf("%s: finding the name created %s", value, got)
				}
				db, err := sql.Open("sqlite", value)
				if err != nil {
					t.Fatal(err)
				}
				var seq int
				var schema, want string
				err = db.QueryRow("PRAGMA database_list").Scan(&seq, &schema, &want)
				db.Close()
				if err != nil {
					t.Fatalf("%s: %v", value, err)
				}
				if got != want {
					t.Errorf("%s (absolute %v): %s, but SQLite opens %s", value, absolute, got, want)
				}
			}
		}
	}
}
