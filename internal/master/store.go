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
	"sync/atomic"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	maxStatusBuckets        = 24
	maxSensorSamples        = 90
	sensorRetentionSec      = 24 * 3600
	sensorBucketIntervalSec = 120 // 2-min buckets -> max 720 points per 24h
	maxSensorBuckets24h     = 720
	maxRecentMetricSamples  = 180 // 15 min @ 5s
	metricRetentionSec      = 7 * 24 * 3600
	metricFineRetentionSec  = 24 * 3600
	metricRollupSec         = 15 * 60
	maxStoredKernelLogLines = 100000
)

// HostMetricSample captures one timestamped CPU, memory, network, and disk IO point for a node.
type HostMetricSample struct {
	TS            int64   `json:"ts"`
	CPUPct        float64 `json:"cpu_pct"`
	MemUsedPct    float64 `json:"mem_used_pct"`
	MemUsedBytes  uint64  `json:"mem_used_bytes"`
	MemTotalBytes uint64  `json:"mem_total_bytes"`
	NetRxBps      uint64  `json:"net_rx_bps"`
	NetTxBps      uint64  `json:"net_tx_bps"`
	DiskReadBps   uint64  `json:"disk_read_bps"`
	DiskWriteBps  uint64  `json:"disk_write_bps"`
	DiskIOPS      float64 `json:"disk_iops"`
}

type metricAccumulator struct {
	bucketTS     int64
	count        uint64
	cpuSum       float64
	memPctSum    float64
	memUsedLast  uint64
	memTotalLast uint64
	netRxSum     uint64
	netTxSum     uint64
	diskReadSum  uint64
	diskWriteSum uint64
	diskIOPSSum  float64
}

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
	Meta          NodeMeta                  `json:"meta,omitempty"`
}

// PublicView returns a copy of NodeRecord with sensitive credentials stripped.
func (n *NodeRecord) PublicView() NodeRecord {
	copyRec := *n
	copyRec.Secret = ""
	if len(n.StatusHistory) > 0 {
		copyRec.StatusHistory = append([]StatusBucket(nil), n.StatusHistory...)
	}
	if len(n.Meta.Tags) > 0 {
		copyRec.Meta.Tags = append([]string(nil), n.Meta.Tags...)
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
	// GetNodeWithRev returns a copy of the node record together with the
	// store's monotonic nodeMetaRev counter sampled in the same critical
	// section (P0-02/R10 dispatch authorization linearization).
	GetNodeWithRev(id string) (*NodeRecord, uint64, bool)
	VerifyNodeSecret(id, secret string) bool
	ListNodes() []NodeRecord
	NodeCounts() (total, online int)
	UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error
	UpdateHost(nodeID string, host protocol.HostSummary) error
	SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error
	GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool)
	// UpdateNodeMeta replaces user-managed display metadata for a node.
	UpdateNodeMeta(nodeID string, meta NodeMeta) (*NodeRecord, error)
	// DeleteNode removes a node and all associated state; online nodes are rejected.
	DeleteNode(nodeID string) error
	GetSensorHistory(nodeID string) []SensorSnapshot
	GetSensorHistory24h(nodeID string) []SensorSnapshot
	GetNodeMetricsHistory(nodeID string, sinceTS int64) []HostMetricSample
	GetNodeKernelLogs(nodeID string) []protocol.DmesgEntry
	MergeNodeKernelLogs(nodeID string, incoming []protocol.DmesgEntry) ([]protocol.DmesgEntry, error)
	SaveNodeLayout(nodeID string, layout map[string]NodeLayoutOverride) error
	Close() error
	GetNodeLayout(nodeID string) map[string]NodeLayoutOverride
	SetNodeStatus(nodeID string, status graph.NodeStatus) error
	MarkOfflineIfExpired(cutoff time.Time) []string
	ListManualAIEndpoints(nodeID string) []protocol.ManualAIEndpoint
	GetManualAIEndpoint(id string) (protocol.ManualAIEndpoint, bool)
	UpsertManualAIEndpoint(ep protocol.ManualAIEndpoint) (protocol.ManualAIEndpoint, error)
	DeleteManualAIEndpoint(id string) error
}

type persistedState struct {
	Nodes             map[string]*NodeRecord                   `json:"nodes"`
	Tokens            map[string]*TokenRecord                  `json:"tokens"`
	Topologies        map[string]*protocol.NodeTopologyReport  `json:"topologies,omitempty"`
	Layouts           map[string]map[string]NodeLayoutOverride `json:"layouts,omitempty"`
	ManualAIEndpoints []protocol.ManualAIEndpoint              `json:"manual_ai_endpoints,omitempty"`
}

// FileStore implements Store with in-memory locking and atomic JSON file persistence.
// When filePath is empty, it operates purely in memory (useful for unit tests).
type FileStore struct {
	mu               sync.RWMutex
	persistMu        sync.Mutex
	klogMu           map[string]*sync.Mutex
	filePath         string
	sensorPath       string
	metricsPath      string
	kernelLogsDir    string
	lastStatePersist time.Time
	// lastSensorPersist holds the last persist time as UnixNano so the 120s
	// throttle in SaveTopologyReport (read under s.mu) can run concurrently with
	// persistSensorSnapshot (write under persistMu) without a data race on the
	// time.Time struct.
	lastSensorPersist  atomic.Int64
	lastMetricsPersist time.Time
	metricRetention    int64
	sensorLoadFailed   bool
	metricsLoadFailed  bool
	state              persistedState
	sensorHistory      map[string][]SensorSnapshot
	sensorArchive      map[string][]SensorSnapshot
	metricHistory      map[string][]HostMetricSample
	metricArchive      map[string][]HostMetricSample
	metricAcc          map[string]*metricAccumulator
	kernelLogs         map[string][]protocol.DmesgEntry
	// nodeMetaRev 是节点授权相关状态（存在性/分组/在线状态）的单调修订计数
	// （P0-02/R10）：SaveNode、UpdateNodeMeta、SetNodeStatus、DeleteNode 在
	// s.mu 下递增；GetNodeWithRev 与节点读取在同一临界区内返回。严格单调保证
	// 值相等的两次读取之间绝无节点变更（含 prod → dev → prod 的 ABA 转换）。
	nodeMetaRev uint64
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
		sensorHistory:   make(map[string][]SensorSnapshot),
		sensorArchive:   make(map[string][]SensorSnapshot),
		metricHistory:   make(map[string][]HostMetricSample),
		metricArchive:   make(map[string][]HostMetricSample),
		metricAcc:       make(map[string]*metricAccumulator),
		metricRetention: metricRetentionSec,
		kernelLogs:      make(map[string][]protocol.DmesgEntry),
		klogMu:          make(map[string]*sync.Mutex),
	}
	if dataDir == "" {
		return fs, nil
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	fs.filePath = filepath.Join(dataDir, "state.json")
	fs.sensorPath = filepath.Join(dataDir, "sensor_history.json")
	fs.metricsPath = filepath.Join(dataDir, "metrics_history.json")
	fs.kernelLogsDir = filepath.Join(dataDir, "kernel_logs")
	fs.loadSensorArchive()
	fs.loadMetricsArchive()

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
	now := time.Now().UTC()
	var tokVal string
	persist := false
	if preferred != "" {
		s.state.Tokens[preferred] = &TokenRecord{
			Token:     preferred,
			Reusable:  reusable,
			CreatedAt: now,
		}
		tokVal = preferred
		persist = true
	} else {
		for _, tok := range s.state.Tokens {
			if tok.ExpiresAt.IsZero() || tok.ExpiresAt.After(now) {
				tokVal = tok.Token
				break
			}
		}
		if tokVal == "" {
			generated, err := randomHex(16)
			if err != nil {
				s.mu.Unlock()
				return "", err
			}
			tokVal = "bp_" + generated
			s.state.Tokens[tokVal] = &TokenRecord{
				Token:     tokVal,
				Reusable:  reusable,
				CreatedAt: now,
			}
			persist = true
		}
	}
	s.mu.Unlock()
	if !persist {
		return tokVal, nil
	}
	return tokVal, s.persistLocked()
}

// CreateToken generates and stores a new enrollment token.
func (s *FileStore) CreateToken(reusable bool, ttl time.Duration) (string, error) {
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
	s.mu.Lock()
	s.state.Tokens[rec.Token] = rec
	s.mu.Unlock()
	if err := s.persistLocked(); err != nil {
		return "", err
	}
	return rec.Token, nil
}

// ValidateAndConsumeToken checks token validity and removes one-time tokens upon use.
func (s *FileStore) ValidateAndConsumeToken(token string) (bool, error) {
	s.mu.Lock()
	rec, ok := s.state.Tokens[token]
	if !ok {
		s.mu.Unlock()
		return false, nil
	}
	now := time.Now().UTC()
	if !rec.ExpiresAt.IsZero() && rec.ExpiresAt.Before(now) {
		delete(s.state.Tokens, token)
		s.mu.Unlock()
		_ = s.persistLocked()
		return false, nil
	}
	reusable := rec.Reusable
	if !reusable {
		delete(s.state.Tokens, token)
	}
	s.mu.Unlock()
	if !reusable {
		if err := s.persistLocked(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// SaveNode inserts or replaces a NodeRecord.
func (s *FileStore) SaveNode(rec *NodeRecord) error {
	s.mu.Lock()
	copyRec := *rec
	s.state.Nodes[rec.ID] = &copyRec
	s.nodeMetaRev++
	s.mu.Unlock()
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

// GetNodeWithRev fetches a copy of a NodeRecord by ID together with the
// monotonic nodeMetaRev counter, sampled in the same read critical section
// (P0-02/R10). Two observations with equal rev are guaranteed to have seen
// no intervening node mutation, including ABA transitions.
func (s *FileStore) GetNodeWithRev(id string) (*NodeRecord, uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.state.Nodes[id]
	if !ok {
		return nil, s.nodeMetaRev, false
	}
	copyRec := *rec
	if len(rec.StatusHistory) > 0 {
		copyRec.StatusHistory = append([]StatusBucket(nil), rec.StatusHistory...)
	}
	return &copyRec, s.nodeMetaRev, true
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

// NodeCounts returns total and currently online node counts without allocating or sorting records.
func (s *FileStore) NodeCounts() (total, online int) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	total = len(s.state.Nodes)
	for _, rec := range s.state.Nodes {
		if rec.Status == graph.StatusOnline {
			online++
		}
	}
	return total, online
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
