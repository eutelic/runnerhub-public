//go:build unix

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
)

// Listening time must not count while the certificate is still being read.
func TestServeAPIReadsTheCertificateBeforeListening(t *testing.T) {
	source := httptest.NewTLSServer(nil)
	defer source.Close()
	pair := source.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(certFile, 0o600); err != nil {
		t.Fatal(err)
	}

	addr := make(chan string, 1)
	server := &http.Server{
		Addr: "127.0.0.1:0", TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		Handler:     http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		BaseContext: func(l net.Listener) context.Context { addr <- l.Addr().String(); return t.Context() },
	}
	var listening atomic.Bool
	done := make(chan error, 1)
	go func() { done <- serveAPI(server, certFile, keyFile, func() { listening.Store(true) }) }()

	fifo, err := os.OpenFile(certFile, os.O_WRONLY, 0) // returns once serveAPI is reading
	if err != nil {
		t.Fatal(err)
	}
	if listening.Load() || len(addr) != 0 {
		t.Error("counted as listening before the certificate was read")
	}
	if err := errors.Join(pem.Encode(fifo, &pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), fifo.Close()); err != nil {
		t.Fatal(err)
	}

	base := "https://" + <-addr
	if !listening.Load() {
		t.Error("serving without counting as listening")
	}
	h2 := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: source.Client().Transport.(*http.Transport).TLSClientConfig}}
	resp, err := h2.Get(base)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.TLS.Version < tls.VersionTLS12 {
		t.Errorf("served %s with TLS %x", resp.Proto, resp.TLS.Version)
	}
	h2.CloseIdleConnections()
	server.Close()
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		t.Error(err)
	}
}

func TestServeAPIBadCertificateNeverListens(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	server := &http.Server{Addr: "127.0.0.1:0", TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	err := serveAPI(server, missing, missing, func() { t.Error("counted as listening") })
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err=%v", err)
	}
}
