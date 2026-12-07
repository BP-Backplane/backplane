// Package master implements the Backplane control plane server, state store, and agent session hub.
package master

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	maxStatusBuckets = 24
	maxSensorSamples = 90
)

// SensorPoint stores a single temperature sensor value in a snapshot.
type SensorPoint struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
}

// SensorSnapshot stores one timestamped set of temperature readings for a node.
type SensorSnapshot struct {
	TimestampUnix int64         `json:"ts"`
	Temps         []SensorPoint `json:"temps"`
}

// StatusBucket records whether a node was healthy during a 1-minute UTC slot.
type StatusBucket struct {
	MinuteUnix int64 `json:"m"`
	Up         bool  `json:"up"`
}

// NodeRecord stores persisted node identity, hardware summary, and latest liveness state.
type NodeRecord struct {
	ID            string                    `json:"id"`
	Secret        string                    `json:"secret,omitempty"`
	Status        graph.NodeStatus          `json:"status"`
	AgentVersion  string                    `json:"agent_version"`
	Host          protocol.HostSummary      `json:"host"`
	LastHeartbeat protocol.HeartbeatPayload `json:"last_heartbeat,omitempty"`
	StatusHistory []StatusBucket            `json:"status_history,omitempty"`
	LastSeen      time.Time                 `json:"last_seen"`
	CreatedAt     time.Time                 `json:"created_at"`
}

// PublicView returns a copy of NodeRecord with sensitive credentials stripped.
func (n *NodeRecord) PublicView() NodeRecord {
	copyRec := *n
	copyRec.Secret = ""
	if len(n.StatusHistory) > 0 {
		copyRec.StatusHistory = append([]StatusBucket(nil), n.StatusHistory...)
	}
	return copyRec
}

// TokenRecord represents an agent enrollment token.
type TokenRecord struct {
	Token     string    `json:"token"`
	Reusable  bool      `json:"reusable"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// NodeLayoutOverride stores user-customized canvas coordinates or silkscreen labels for a topology item.
type NodeLayoutOverride struct {
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Label string  `json:"label,omitempty"`
}

// Store abstracts node, topology, layout, and enrollment-token persistence for Master.
type Store interface {
	EnsureInitialToken(preferred string, reusable bool) (string, error)
	CreateToken(reusable bool, ttl time.Duration) (string, error)
	ValidateAndConsumeToken(token string) (bool, error)
	SaveNode(rec *NodeRecord) error
	GetNode(id string) (*NodeRecord, bool)
	VerifyNodeSecret(id, secret string) bool
	ListNodes() []NodeRecord
	UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error
	UpdateHost(nodeID string, host protocol.HostSummary) error
	SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error
	GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool)
	GetSensorHistory(nodeID string) []SensorSnapshot
	SaveNodeLayout(nodeID string, layout map[string]NodeLayoutOverride) error
	GetNodeLayout(nodeID string) map[string]NodeLayoutOverride
	SetNodeStatus(nodeID string, status graph.NodeStatus) error
	MarkOfflineIfExpired(cutoff time.Time) []string
}

type persistedState struct {
	Nodes      map[string]*NodeRecord                   `json:"nodes"`
	Tokens     map[string]*TokenRecord                  `json:"tokens"`
	Topologies map[string]*protocol.NodeTopologyReport    `json:"topologies,omitempty"`
	Layouts    map[string]map[string]NodeLayoutOverride `json:"layouts,omitempty"`
}

// FileStore implements Store with in-memory locking and atomic JSON file persistence.
// When filePath is empty, it operates purely in memory (useful for unit tests).
type FileStore struct {
	mu            sync.RWMutex
	filePath      string
	state         persistedState
	sensorHistory map[string][]SensorSnapshot
}

// NewFileStore initializes a FileStore backed by dataDir/state.json (or memory if dataDir is empty).
func NewFileStore(dataDir string) (*FileStore, error) {
	fs := &FileStore{
		state: persistedState{
			Nodes:      make(map[string]*NodeRecord),
			Tokens:     make(map[string]*TokenRecord),
			Topologies: make(map[string]*protocol.NodeTopologyReport),
			Layouts:    make(map[string]map[string]NodeLayoutOverride),
		},
		sensorHistory: make(map[string][]SensorSnapshot),
	}
	if dataDir == "" {
		return fs, nil
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	fs.filePath = filepath.Join(dataDir, "state.json")

	raw, err := os.ReadFile(fs.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return fs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fs.state); err != nil {
			return nil, fmt.Errorf("parse state file: %w", err)
		}
	}
	if fs.state.Nodes == nil {
		fs.state.Nodes = make(map[string]*NodeRecord)
	}
	if fs.state.Tokens == nil {
		fs.state.Tokens = make(map[string]*TokenRecord)
	}
	if fs.state.Topologies == nil {
		fs.state.Topologies = make(map[string]*protocol.NodeTopologyReport)
	}
	if fs.state.Layouts == nil {
		fs.state.Layouts = make(map[string]map[string]NodeLayoutOverride)
	}
	return fs, nil
}

// EnsureInitialToken returns an existing valid token or creates a bootstrap token on first startup.
func (s *FileStore) EnsureInitialToken(preferred string, reusable bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if preferred != "" {
		s.state.Tokens[preferred] = &TokenRecord{
			Token:     preferred,
			Reusable:  reusable,
			CreatedAt: now,
		}
		return preferred, s.persistLocked()
	}

	for _, tok := range s.state.Tokens {
		if tok.ExpiresAt.IsZero() || tok.ExpiresAt.After(now) {
			return tok.Token, nil
		}
	}

	generated, err := randomHex(16)
	if err != nil {
		return "", err
	}
	tokVal := "bp_" + generated
	s.state.Tokens[tokVal] = &TokenRecord{
		Token:     tokVal,
		Reusable:  reusable,
		CreatedAt: now,
	}
	return tokVal, s.persistLocked()
}

// CreateToken generates and stores a new enrollment token.
func (s *FileStore) CreateToken(reusable bool, ttl time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	generated, err := randomHex(16)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	rec := &TokenRecord{
		Token:     "bp_" + generated,
		Reusable:  reusable,
		CreatedAt: now,
	}
	if ttl > 0 {
		rec.ExpiresAt = now.Add(ttl)
	}
	s.state.Tokens[rec.Token] = rec
	if err := s.persistLocked(); err != nil {
		return "", err
	}
	return rec.Token, nil
}

// ValidateAndConsumeToken checks token validity and removes one-time tokens upon use.
func (s *FileStore) ValidateAndConsumeToken(token string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.state.Tokens[token]
	if !ok {
		return false, nil
	}
	now := time.Now().UTC()
	if !rec.ExpiresAt.IsZero() && rec.ExpiresAt.Before(now) {
		delete(s.state.Tokens, token)
		_ = s.persistLocked()
		return false, nil
	}
	if !rec.Reusable {
		delete(s.state.Tokens, token)
		if err := s.persistLocked(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// SaveNode inserts or replaces a NodeRecord.
func (s *FileStore) SaveNode(rec *NodeRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	copyRec := *rec
	s.state.Nodes[rec.ID] = &copyRec
	return s.persistLocked()
}

// GetNode fetches a copy of a NodeRecord by ID.
func (s *FileStore) GetNode(id string) (*NodeRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.state.Nodes[id]
	if !ok {
		return nil, false
	}
	copyRec := *rec
	if len(rec.StatusHistory) > 0 {
		copyRec.StatusHistory = append([]StatusBucket(nil), rec.StatusHistory...)
	}
	return &copyRec, true
}

// VerifyNodeSecret validates an agent's ID and secret in constant time.
func (s *FileStore) VerifyNodeSecret(id, secret string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.state.Nodes[id]
	if !ok || rec.Secret == "" || secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(rec.Secret), []byte(secret)) == 1
}

// ListNodes returns all known nodes sorted by ID, with secrets stripped.
func (s *FileStore) ListNodes() []NodeRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]NodeRecord, 0, len(s.state.Nodes))
	for _, rec := range s.state.Nodes {
		out = append(out, rec.PublicView())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// UpdateHeartbeat updates a node's liveness timestamp, status, and runtime heartbeat metrics.
func (s *FileStore) UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	now := time.Now().UTC()
	rec.Status = graph.StatusOnline
	rec.LastHeartbeat = hb
	rec.LastSeen = now
	rec.Host.UptimeSec = hb.UptimeSec
	rec.Host.MemUsedBytes = hb.MemUsedBytes
	if hb.StorageTotalBytes > 0 {
		rec.Host.StorageTotalBytes = hb.StorageTotalBytes
		rec.Host.StorageUsedBytes = hb.StorageUsedBytes
	}
	if len(hb.StoragePartitions) > 0 {
		rec.Host.StoragePartitions = hb.StoragePartitions
	}
	recordStatusBucketLocked(rec, now, true)
	return s.persistLocked()
}

// UpdateHost refreshes static host identity metadata for a connected node.
func (s *FileStore) UpdateHost(nodeID string, host protocol.HostSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	rec.Host = host
	rec.LastSeen = time.Now().UTC()
	return s.persistLocked()
}

// SaveTopologyReport stores the latest hardware and virtualization topology report for nodeID.
func (s *FileStore) SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	report.NodeID = nodeID
	copyRep := report
	s.state.Topologies[nodeID] = &copyRep
	rec.LastSeen = time.Now().UTC()
	s.recordSensorSampleLocked(nodeID, report)
	return s.persistLocked()
}

func (s *FileStore) recordSensorSampleLocked(nodeID string, report protocol.NodeTopologyReport) {
	var temps []SensorPoint
	seen := make(map[string]struct{})
	for _, sr := range report.Sensors {
		if sr.Kind != "temp" || sr.Value <= -40 || sr.Value >= 200 {
			continue
		}
		if _, dup := seen[sr.Name]; dup {
			continue
		}
		seen[sr.Name] = struct{}{}
		temps = append(temps, SensorPoint{Name: sr.Name, Value: sr.Value})
	}
	for _, gm := range report.GPUMetrics {
		if gm.TempC <= 0 || gm.TempC >= 200 {
			continue
		}
		label := fmt.Sprintf("GPU#%d %s", gm.Index, gm.Name)
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		temps = append(temps, SensorPoint{Name: label, Value: gm.TempC})
	}
	if len(temps) == 0 {
		return
	}
	ts := report.CollectedAt
	if ts <= 0 {
		ts = time.Now().UTC().Unix()
	}
	hist := append(s.sensorHistory[nodeID], SensorSnapshot{
		TimestampUnix: ts,
		Temps:         temps,
	})
	if len(hist) > maxSensorSamples {
		hist = append([]SensorSnapshot(nil), hist[len(hist)-maxSensorSamples:]...)
	}
	s.sensorHistory[nodeID] = hist
}

// GetSensorHistory returns recent in-memory temperature snapshots for nodeID.
func (s *FileStore) GetSensorHistory(nodeID string) []SensorSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	src := s.sensorHistory[nodeID]
	if len(src) == 0 {
		return nil
	}
	out := make([]SensorSnapshot, len(src))
	copy(out, src)
	return out
}

// GetTopologyReport returns the latest stored NodeTopologyReport for nodeID.
func (s *FileStore) GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rep, ok := s.state.Topologies[nodeID]
	if !ok {
		return nil, false
	}
	copyRep := *rep
	return &copyRep, true
}

// SaveNodeLayout persists user-edited canvas coordinates and silkscreen labels for a node.
func (s *FileStore) SaveNodeLayout(nodeID string, layout map[string]NodeLayoutOverride) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.state.Nodes[nodeID]; !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	copyMap := make(map[string]NodeLayoutOverride, len(layout))
	for k, v := range layout {
		copyMap[k] = v
	}
	s.state.Layouts[nodeID] = copyMap
	return s.persistLocked()
}

// GetNodeLayout returns any saved canvas overrides for nodeID.
func (s *FileStore) GetNodeLayout(nodeID string) map[string]NodeLayoutOverride {
	s.mu.RLock()
	defer s.mu.RUnlock()

	src := s.state.Layouts[nodeID]
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]NodeLayoutOverride, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// SetNodeStatus updates the connectivity state of a node.
func (s *FileStore) SetNodeStatus(nodeID string, status graph.NodeStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	rec.Status = status
	recordStatusBucketLocked(rec, time.Now().UTC(), status == graph.StatusOnline)
	return s.persistLocked()
}

// MarkOfflineIfExpired transitions online nodes whose LastSeen precedes cutoff to offline,
// and advances minute-level status buckets for offline nodes.
func (s *FileStore) MarkOfflineIfExpired(cutoff time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	var expired []string
	changed := false
	for id, rec := range s.state.Nodes {
		if rec.Status == graph.StatusOnline && rec.LastSeen.Before(cutoff) {
			rec.Status = graph.StatusOffline
			expired = append(expired, id)
			if recordStatusBucketLocked(rec, now, false) {
				changed = true
			}
		} else if rec.Status == graph.StatusOffline || rec.Status == graph.StatusUnreachable {
			if recordStatusBucketLocked(rec, now, false) {
				changed = true
			}
		}
	}
	if len(expired) > 0 || changed {
		_ = s.persistLocked()
	}
	return expired
}

func recordStatusBucketLocked(rec *NodeRecord, ts time.Time, up bool) bool {
	minUnix := ts.UTC().Unix() - (ts.UTC().Unix() % 60)
	n := len(rec.StatusHistory)
	if n > 0 {
		last := &rec.StatusHistory[n-1]
		if last.MinuteUnix == minUnix {
			if last.Up != up {
				last.Up = up
				return true
			}
			return false
		}
		if last.MinuteUnix > minUnix {
			return false
		}
	}
	rec.StatusHistory = append(rec.StatusHistory, StatusBucket{
		MinuteUnix: minUnix,
		Up:         up,
	})
	if len(rec.StatusHistory) > maxStatusBuckets {
		start := len(rec.StatusHistory) - maxStatusBuckets
		rec.StatusHistory = append([]StatusBucket(nil), rec.StatusHistory[start:]...)
	}
	return true
}

func (s *FileStore) persistLocked() error {
	if s.filePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	tmpPath := s.filePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := os.Rename(tmpPath, s.filePath); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	return nil
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
