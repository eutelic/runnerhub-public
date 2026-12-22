package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"time"
)

// dashboardSource is deliberately shared by the production bundle and embed
// tests: no generated asset or separate build tool can drift from the manifest.
func dashboardSource(files fs.FS) ([]byte, error) {
	manifest, err := fs.ReadFile(files, "dashboard/manifest.json")
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(manifest, &names); err != nil {
		return nil, err
	}
	var source bytes.Buffer
	for _, name := range names {
		if name != "app.js" && (!fs.ValidPath(name) || len(name) < 10 || name[:10] != "dashboard/") {
			return nil, fmt.Errorf("invalid dashboard asset %q", name)
		}
		data, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&source, "\n// %s\n", name)
		source.Write(data)
		source.WriteByte('\n')
	}
	return source.Bytes(), nil
}

func dashboardBundle(files fs.FS) []byte {
	source, err := dashboardSource(files)
	if err != nil {
		panic(fmt.Sprintf("invalid embedded dashboard: %v", err))
	}
	// All feature state and functions are private to this single script. Other
	// pages continue to use their own scripts, without dashboard globals.
	return append(append([]byte("(function () {\n'use strict';\n"), source...), []byte("\n})();\n")...)
}

func serveDashboard(w http.ResponseWriter, r *http.Request, script []byte) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(script)))
	http.ServeContent(w, r, "app.js", time.Time{}, bytes.NewReader(script))
}
