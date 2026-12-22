package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed index.html app.js dashboard/*.js dashboard/manifest.json style.css diagnostics.html diagnostics.js queue-diagnostics.js incident-workbench.js job-timeline.js operations.html operations.js runnerhub-logo.png runnerhub-logo-black.png
var content embed.FS

func Handler() http.Handler {
	sub, _ := fs.Sub(content, ".")
	files := http.FileServer(http.FS(sub))
	script := dashboardBundle(content)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		if r.URL.Path == "/app.js" {
			serveDashboard(w, r, script)
			return
		}
		files.ServeHTTP(w, r)
	})
}
