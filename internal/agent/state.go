// Package agent implements the Backplane node probe: enrollment, credential persistence, and reverse tunnel heartbeats.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Credentials holds the persisted node identity assigned by Master during enrollment.
type Credentials struct {
	MasterURL            string `json:"master_url"`
	NodeID               string `json:"node_id"`
	NodeSecret           string `json:"node_secret"`
	HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
}

// CredentialStore loads and saves node credentials on disk (or memory if dir is empty).
type CredentialStore struct {
	filePath string
	mem      *Credentials
}

// NewCredentialStore constructs a CredentialStore rooted at stateDir.
func NewCredentialStore(stateDir string) *CredentialStore {
	if stateDir == "" {
		return &CredentialStore{}
	}
	return &CredentialStore{
		filePath: filepath.Join(stateDir, "credentials.json"),
	}
}

// Load returns persisted credentials, or (nil, nil) if the node is not yet enrolled.
func (s *CredentialStore) Load() (*Credentials, error) {
	if s.filePath == "" {
		return s.mem, nil
	}
	raw, err := os.ReadFile(s.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("parse credentials: %w", err)
	}
	if creds.NodeID == "" || creds.NodeSecret == "" {
		return nil, nil
	}
	return &creds, nil
}

// Save atomically persists credentials with restrictive 0600 permissions.
func (s *CredentialStore) Save(creds *Credentials) error {
	if s.filePath == "" {
		copyCreds := *creds
		s.mem = &copyCreds
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	raw, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	tmpPath := s.filePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o600); err != nil {
		return fmt.Errorf("write temp credentials: %w", err)
	}
	if err := os.Rename(tmpPath, s.filePath); err != nil {
		return fmt.Errorf("rename credentials file: %w", err)
	}
	return nil
}

// Clear removes persisted credentials so the agent can re-enroll with Master.
func (s *CredentialStore) Clear() error {
	s.mem = nil
	if s.filePath == "" {
		return nil
	}
	if err := os.Remove(s.filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove credentials: %w", err)
	}
	return nil
}
