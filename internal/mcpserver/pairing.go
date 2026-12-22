package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type pairCredential struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	Scope string `json:"scope,omitempty"`
}

func loadPairToken(baseURL, path string) (string, string, error) {
	var legacyPath string
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", "", err
		}
		root := filepath.Join(dir, "runnerhub-mcp")
		digest := sha256.Sum256([]byte(baseURL))
		path = filepath.Join(root, fmt.Sprintf("credentials-%x.json", digest[:16]))
		legacyPath = filepath.Join(root, "credentials.json")
	}
	credential, err := readPairCredential(path)
	if err == nil && credential.URL == baseURL {
		return credential.Token, path, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	unlock, err := lockPairFile(ctx, path)
	if err != nil {
		return "", "", err
	}
	defer unlock()

	credential, err = readPairCredential(path)
	switch {
	case err == nil && credential.URL == baseURL:
		return credential.Token, path, nil
	case err == nil || os.IsNotExist(err):
		if legacyPath != "" {
			legacy, legacyErr := readPairCredential(legacyPath)
			if legacyErr == nil && legacy.URL == baseURL {
				return legacy.Token, path, savePairCredential(path, legacy)
			}
		}
		token, err := writePairToken(baseURL, path)
		return token, path, err
	default:
		return "", "", err
	}
}

func readPairCredential(path string) (pairCredential, error) {
	var credential pairCredential
	info, err := os.Lstat(path)
	if err != nil {
		return credential, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		return credential, errors.New("MCP credentials must be a regular file with mode 0600")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return credential, err
	}
	if err := json.Unmarshal(data, &credential); err != nil || len(credential.Token) < 40 {
		return pairCredential{}, errors.New("invalid MCP credential file")
	}
	return credential, nil
}

func writePairToken(url, path string) (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(random)
	return token, savePairCredential(path, pairCredential{URL: url, Token: token})
}

func savePairCredential(path string, credential pairCredential) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(credential)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pair-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return nil
}

type PairingStatus struct {
	Status         string    `json:"status"`
	PairingVersion int       `json:"pairing_version,omitempty"`
	Scope          string    `json:"scope,omitempty"`
	RequestID      string    `json:"request_id,omitempty"`
	Code           string    `json:"code,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitzero"`
	ApprovalURL    string    `json:"approval_url,omitempty"`
}

func (s *Server) approvedScope() string {
	credential, err := readPairCredential(s.credentialFile)
	if err == nil && credential.URL == s.baseURL {
		return credential.Scope
	}
	return ""
}

func (s *Server) refreshCredential() error {
	credential, err := readPairCredential(s.credentialFile)
	if err != nil {
		return err
	}
	if credential.URL != s.baseURL {
		return errors.New("MCP credential belongs to a different RunnerHub URL")
	}
	s.mu.Lock()
	s.token = credential.Token
	s.mu.Unlock()
	return nil
}

func (s *Server) PairStatus(ctx context.Context) (PairingStatus, error) {
	var result PairingStatus
	if s.pair {
		if err := s.refreshCredential(); err != nil {
			return result, err
		}
	}
	err := s.requestRaw(ctx, http.MethodGet, "/api/v1/mcp/pair/status", nil, &result)
	s.setApprovalURL(&result)
	return result, err
}

func (s *Server) setApprovalURL(status *PairingStatus) {
	if status.Status != "pending" {
		return
	}
	status.ApprovalURL = s.baseURL + "/mcp/connections"
	if status.RequestID != "" {
		status.ApprovalURL += "?request=" + url.QueryEscape(status.RequestID)
	}
}

func (s *Server) RequestAccess(ctx context.Context, name string) (PairingStatus, error) {
	if !s.pair {
		return PairingStatus{}, errors.New("device pairing mode is disabled")
	}
	unlock, err := lockPairFile(ctx, s.credentialFile)
	if err != nil {
		return PairingStatus{}, err
	}
	defer unlock()

	status, err := s.PairStatus(ctx)
	if err != nil || status.Status != "unregistered" {
		return status, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		hostname, _ := os.Hostname()
		name = "RunnerHub MCP"
		if hostname != "" && len(hostname) <= 65 {
			name += " · " + hostname
		}
	}
	if len(name) > 80 {
		return status, errors.New("device name must be at most 80 bytes")
	}
	// Rotate after denial, expiry or revocation so a previously disclosed
	// device credential can never regain access through a new approval.
	token, err := writePairToken(s.baseURL, s.credentialFile)
	if err != nil {
		return status, err
	}
	s.mu.Lock()
	s.token = token
	s.mu.Unlock()
	body, err := json.Marshal(map[string]string{"token": token, "name": name})
	if err != nil {
		return status, err
	}
	status = PairingStatus{}
	err = s.requestRaw(ctx, http.MethodPost, "/api/v1/mcp/pair/request", bytes.NewReader(body), &status)
	s.setApprovalURL(&status)
	return status, err
}

// RememberApproval lets an operator's tool be discovered immediately after login.
func (s *Server) RememberApproval(ctx context.Context) (PairingStatus, error) {
	unlock, err := lockPairFile(ctx, s.credentialFile)
	if err != nil {
		return PairingStatus{}, err
	}
	defer unlock()
	status, err := s.PairStatus(ctx)
	if err != nil {
		return status, err
	}
	if status.Status != "approved" {
		return status, errors.New("device access is not approved")
	}
	s.mu.RLock()
	token := s.token
	s.mu.RUnlock()
	return status, savePairCredential(s.credentialFile, pairCredential{URL: s.baseURL, Token: token, Scope: status.Scope})
}
