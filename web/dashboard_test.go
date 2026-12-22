package web

import (
	"bytes"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardBundleUsesEveryFeatureAndPrivateScope(t *testing.T) {
	bundle := dashboardBundle(content)
	if !bytes.HasPrefix(bundle, []byte("(function () {\n'use strict';")) || !bytes.HasSuffix(bundle, []byte("})();\n")) {
		t.Fatal("dashboard must keep mutable feature state private")
	}
	files, err := fs.Glob(content, "dashboard/*.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if bytes.Count(bundle, []byte("// "+file+"\n")) != 1 {
			t.Errorf("feature %s must occur exactly once", file)
		}
	}
	if bytes.Count(bundle, []byte("setInterval(")) != 1 {
		t.Fatal("dashboard must have one refresh timer")
	}
	if bytes.Count(bundle, []byte("els.token.addEventListener('input'")) != 1 {
		t.Fatal("event handlers must be installed once")
	}
}

func TestDashboardHandlerServesBundleAndRevalidatesCachedAssets(t *testing.T) {
	handler := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != 200 || response.Header().Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatalf("script response=%d %v", response.Code, response.Header())
	}
	if !strings.Contains(response.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatal("CSP changed")
	}
	if !bytes.Equal(response.Body.Bytes(), dashboardBundle(content)) {
		t.Fatal("production and tested bundles differ")
	}
	etag := response.Header().Get("ETag")
	if etag == "" || response.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("dashboard must revalidate across releases")
	}
	req = httptest.NewRequest(http.MethodGet, "/app.js", nil)
	req.Header.Set("If-None-Match", etag)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusNotModified {
		t.Fatalf("cached script response=%d", response.Code)
	}
	req = httptest.NewRequest(http.MethodHead, "/app.js", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != 200 || response.Body.Len() != 0 {
		t.Fatal("HEAD must not send the bundle")
	}
}
