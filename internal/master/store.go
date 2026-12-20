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

// UpdateHeartbeat updates a node's liveness timestamp, status, and runtime heartbeat metrics.
// An actual online-state transition (e.g. offline → online recovery) increments nodeMetaRev
// (R11-P1-01).
func (s *FileStore) UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error {
	s.mu.Lock()

	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	now := time.Now().UTC()
	// R11-P1-01：在线状态实际转换（如 offline → online 心跳恢复）递增
	// nodeMetaRev，派发终界修订线性化覆盖心跳状态变更（含 ABA 回摆）。
	prevStatus := rec.Status
	rec.Status = graph.StatusOnline
	if prevStatus != graph.StatusOnline {
		s.nodeMetaRev++
	}
	rec.LastHeartbeat = hb
	if hb.AgentVersion != "" {
		rec.AgentVersion = hb.AgentVersion
	}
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
	s.recordNodeMetricLocked(nodeID, rec, hb, now.Unix())

	persistState := s.filePath != "" && time.Since(s.lastStatePersist) >= 60*time.Second
	persistMetrics := s.metricsPath != "" && time.Since(s.lastMetricsPersist) >= time.Minute
	if persistMetrics {
		s.lastMetricsPersist = now
	}
	s.mu.Unlock()

	if persistState {
		_ = s.persistLocked()
	}
	if persistMetrics {
		if err := s.persistMetrics(); err != nil {
			s.mu.Lock()
			s.lastMetricsPersist = time.Time{}
			s.mu.Unlock()
		}
	}
	return nil
}

// UpdateHost refreshes static host identity metadata for a connected node.
func (s *FileStore) UpdateHost(nodeID string, host protocol.HostSummary) error {
	s.mu.Lock()
	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	rec.Host = host
	rec.LastSeen = time.Now().UTC()
	s.mu.Unlock()
	return s.persistLocked()
}

// SaveTopologyReport stores the latest hardware and virtualization topology report for nodeID.
func (s *FileStore) SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error {
	s.mu.Lock()
	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	report.NodeID = nodeID
	copyRep := report
	s.state.Topologies[nodeID] = &copyRep
	rec.LastSeen = time.Now().UTC()
	s.recordSensorSampleLocked(nodeID, report)

	persistState := s.filePath != "" && time.Since(s.lastStatePersist) >= 60*time.Second
	persistSensor := s.sensorPath != "" && time.Since(time.Unix(0, s.lastSensorPersist.Load())) >= 120*time.Second
	s.mu.Unlock()

	if persistState {
		_ = s.persistLocked()
	}
	if persistSensor {
		_ = s.persistSensorSnapshot()
	}
	return nil
}

// UpdateNodeMeta replaces a node's display metadata, persists state.json atomically,
// and returns a public view copy with secrets stripped. The input meta is deep-copied
// into the store, so later caller mutations of meta.Tags cannot rewrite stored state.
func (s *FileStore) UpdateNodeMeta(nodeID string, meta NodeMeta) (*NodeRecord, error) {
	s.mu.Lock()
	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("unknown node %q", nodeID)
	}
	rec.Meta = meta
	if len(meta.Tags) > 0 {
		rec.Meta.Tags = append([]string(nil), meta.Tags...)
	}
	s.nodeMetaRev++
	view := rec.PublicView()
	s.mu.Unlock()
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	return &view, nil
}

// DeleteNode cascades removal of a node's persisted and in-memory state.
// Online nodes are never deleted; kernel_logs/{id}.json is removed when present.
// Persistence strategy: sensor_history.json and metrics_history.json are rewritten
// whole (re-marshaled after the entry is dropped) whenever the node had an entry,
// since both files are flat per-node maps; only os.ErrNotExist is tolerated on
// the kernel-log removal, other removal errors propagate.
func (s *FileStore) DeleteNode(nodeID string) error {
	s.mu.Lock()
	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	if rec.Status == graph.StatusOnline {
		s.mu.Unlock()
		return ErrNodeOnlineDeleteForbidden
	}
	_, hadSensor := s.sensorArchive[nodeID]
	_, hadSensorRecent := s.sensorHistory[nodeID]
	_, hadMetric := s.metricArchive[nodeID]
	_, hadMetricRecent := s.metricHistory[nodeID]
	// Per-node kernel-log lock coordinates deletion with in-flight merges so a
	// merge that already passed its existence check cannot resurrect the file
	// after DeleteNode removed it. Created under s.mu, held across the delete.
	km := s.klogMu[nodeID]
	if km == nil {
		km = &sync.Mutex{}
		s.klogMu[nodeID] = km
	}
	s.mu.Unlock()

	km.Lock()
	defer km.Unlock()

	s.mu.Lock()
	delete(s.state.Nodes, nodeID)
	s.nodeMetaRev++
	delete(s.state.Topologies, nodeID)
	delete(s.state.Layouts, nodeID)
	delete(s.sensorHistory, nodeID)
	delete(s.sensorArchive, nodeID)
	delete(s.metricHistory, nodeID)
	delete(s.metricArchive, nodeID)
	delete(s.metricAcc, nodeID)
	delete(s.kernelLogs, nodeID)
	logPath := s.kernelLogFilePath(nodeID)
	s.mu.Unlock()

	if logPath != "" {
		if err := os.Remove(logPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove kernel log file: %w", err)
		}
	}
	if err := s.persistLocked(); err != nil {
		return err
	}
	// Whole-file rewrites keep the archives free of deleted-node entries.
	if hadSensor || hadSensorRecent {
		if err := s.persistSensorSnapshot(); err != nil {
			return err
		}
	}
	if hadMetric || hadMetricRecent {
		return s.persistMetrics()
	}
	return nil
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
	cutoff := ts - sensorRetentionSec
	hist := append(s.sensorHistory[nodeID], SensorSnapshot{
		TimestampUnix: ts,
		Temps:         temps,
	})
	if len(hist) > maxSensorSamples {
		hist = append([]SensorSnapshot(nil), hist[len(hist)-maxSensorSamples:]...)
	}
	s.sensorHistory[nodeID] = hist

	// Maintain 24h downsampled 2-minute archive buckets
	bucketTS := ts - (ts % sensorBucketIntervalSec)
	arch := s.sensorArchive[nodeID]
	snap := SensorSnapshot{TimestampUnix: bucketTS, Temps: temps}
	if n := len(arch); n > 0 && arch[n-1].TimestampUnix == bucketTS {
		arch[n-1] = snap
	} else {
		arch = append(arch, snap)
	}
	drop := 0
	for drop < len(arch) && arch[drop].TimestampUnix < cutoff {
		drop++
	}
	if len(arch)-drop > maxSensorBuckets24h {
		drop = len(arch) - maxSensorBuckets24h
	}
	if drop > 0 {
		arch = append([]SensorSnapshot(nil), arch[drop:]...)
	}
	s.sensorArchive[nodeID] = arch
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

// GetSensorHistory24h returns merged 24-hour temperature history (2-min archive + recent high-res tail).
func (s *FileStore) GetSensorHistory24h(nodeID string) []SensorSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	arch := s.sensorArchive[nodeID]
	recent := s.sensorHistory[nodeID]
	if len(arch) == 0 && len(recent) == 0 {
		return nil
	}

	var latestTS int64
	if len(recent) > 0 {
		latestTS = recent[len(recent)-1].TimestampUnix
	}
	if len(arch) > 0 && arch[len(arch)-1].TimestampUnix > latestTS {
		latestTS = arch[len(arch)-1].TimestampUnix
	}
	cutoff := latestTS - sensorRetentionSec
	oldestRecent := latestTS + 1
	if len(recent) > 0 {
		ts0 := recent[0].TimestampUnix
		oldestRecent = ts0 - (ts0 % sensorBucketIntervalSec)
	}

	out := make([]SensorSnapshot, 0, len(arch)+len(recent))
	for _, a := range arch {
		if a.TimestampUnix >= cutoff && a.TimestampUnix < oldestRecent {
			out = append(out, a)
		}
	}
	for _, r := range recent {
		if r.TimestampUnix >= cutoff {
			out = append(out, r)
		}
	}
	return out
}

func (s *FileStore) loadSensorArchive() {
	if s.sensorPath == "" {
		return
	}
	raw, err := os.ReadFile(s.sensorPath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.sensorLoadFailed = true
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved map[string][]SensorSnapshot
	if err := json.Unmarshal(raw, &saved); err != nil {
		s.preserveCorruptFile(s.sensorPath, raw, &s.sensorLoadFailed)
		return
	}
	cutoff := time.Now().UTC().Unix() - sensorRetentionSec
	for nid, list := range saved {
		var valid []SensorSnapshot
		for _, item := range list {
			if item.TimestampUnix >= cutoff {
				valid = append(valid, item)
			}
		}
		if len(valid) > maxSensorBuckets24h {
			valid = valid[len(valid)-maxSensorBuckets24h:]
		}
		if len(valid) > 0 {
			s.sensorArchive[nid] = valid
		}
	}
}

// preserveCorruptFile 尽力把损坏文件的原始字节保存为 <path>.corrupt.<unix>，
// 保证原始字节不会被后续写入静默丢失。保存失败则置 *flag = true，让写入方
// 拒绝覆盖目标文件。
func (s *FileStore) preserveCorruptFile(path string, raw []byte, flag *bool) {
	corruptPath := fmt.Sprintf("%s.corrupt.%d", path, time.Now().Unix())
	if err := os.WriteFile(corruptPath, raw, 0o600); err != nil {
		*flag = true
	}
}

func (s *FileStore) recordNodeMetricLocked(nodeID string, rec *NodeRecord, hb protocol.HeartbeatPayload, nowUnix int64) {
	ts := hb.TimestampUnix
	if ts < nowUnix-300 || ts > nowUnix+300 {
		ts = nowUnix
	}
	if recent := s.metricHistory[nodeID]; len(recent) > 0 && ts <= recent[len(recent)-1].TS {
		return
	}
	if archive := s.metricArchive[nodeID]; len(archive) > 0 && ts < archive[len(archive)-1].TS {
		return
	}
	var memPct float64
	if rec.Host.MemTotalBytes > 0 {
		memPct = float64(int(((float64(hb.MemUsedBytes)/float64(rec.Host.MemTotalBytes))*100)*10+0.5)) / 10
	}
	var rxBps, txBps uint64
	if hb.NetRxBps > 0 {
		rxBps = uint64(hb.NetRxBps)
	}
	if hb.NetTxBps > 0 {
		txBps = uint64(hb.NetTxBps)
	}
	sample := HostMetricSample{
		TS:            ts,
		CPUPct:        float64(int(hb.CPUUsagePct*10+0.5)) / 10,
		MemUsedPct:    memPct,
		MemUsedBytes:  hb.MemUsedBytes,
		MemTotalBytes: rec.Host.MemTotalBytes,
		NetRxBps:      rxBps,
		NetTxBps:      txBps,
		DiskReadBps:   hb.DiskReadBps,
		DiskWriteBps:  hb.DiskWriteBps,
		DiskIOPS:      hb.DiskIOPS,
	}

	cutoff := ts - metricFineRetentionSec
	hist := append(s.metricHistory[nodeID], sample)
	var prunedRecent []HostMetricSample
	for _, item := range hist {
		if item.TS >= cutoff {
			prunedRecent = append(prunedRecent, item)
		}
	}
	if len(prunedRecent) > maxRecentMetricSamples {
		prunedRecent = prunedRecent[len(prunedRecent)-maxRecentMetricSamples:]
	}
	s.metricHistory[nodeID] = prunedRecent

	bucketTS := ts - (ts % 60)
	acc := s.metricAcc[nodeID]
	if acc == nil || acc.bucketTS != bucketTS {
		acc = &metricAccumulator{bucketTS: bucketTS}
		s.metricAcc[nodeID] = acc
	}
	acc.add(sample)
	rolled := acc.sample()
	arch := s.metricArchive[nodeID]
	n := len(arch)
	if n > 0 && arch[n-1].TS == bucketTS {
		arch[n-1] = rolled
	} else {
		arch = append(arch, rolled)
		if n > 0 && arch[n-1].TS/metricRollupSec != bucketTS/metricRollupSec {
			arch = compactMetricsArchive(arch, ts, s.metricRetention)
		}
	}
	s.metricArchive[nodeID] = arch
}

// GetNodeMetricsHistory returns retained CPU, memory, network, and disk history.
func (s *FileStore) GetNodeMetricsHistory(nodeID string, sinceTS int64) []HostMetricSample {
	s.mu.RLock()
	defer s.mu.RUnlock()

	arch := s.metricArchive[nodeID]
	recent := s.metricHistory[nodeID]
	if len(arch) == 0 && len(recent) == 0 {
		return []HostMetricSample{}
	}

	var latestTS int64
	if len(recent) > 0 {
		latestTS = recent[len(recent)-1].TS
	}
	if len(arch) > 0 && arch[len(arch)-1].TS > latestTS {
		latestTS = arch[len(arch)-1].TS
	}
	cutoff := time.Now().Unix() - s.metricRetention
	oldestRecent := latestTS + 1
	if len(recent) > 0 {
		ts0 := recent[0].TS
		oldestRecent = ts0 - (ts0 % 60)
	}

	out := make([]HostMetricSample, 0, len(arch)+len(recent))
	for _, a := range arch {
		if a.TS >= cutoff && a.TS < oldestRecent && a.TS > sinceTS {
			out = append(out, a)
		}
	}
	for _, r := range recent {
		if r.TS >= cutoff && r.TS > sinceTS {
			out = append(out, r)
		}
	}
	return out
}

func (s *FileStore) loadMetricsArchive() {
	if s.metricsPath == "" {
		return
	}
	raw, err := os.ReadFile(s.metricsPath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.metricsLoadFailed = true
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved map[string][]HostMetricSample
	if err := json.Unmarshal(raw, &saved); err != nil {
		s.preserveCorruptFile(s.metricsPath, raw, &s.metricsLoadFailed)
		return
	}
	now := time.Now().Unix()
	for nid, list := range saved {
		if valid := compactMetricsArchive(list, now, s.metricRetention); len(valid) > 0 {
			s.metricArchive[nid] = valid
		}
	}
}

// persistMetrics snapshots the metric archive under s.mu and writes it to
// metrics_history.json under persistMu. The global lock order is persistMu
// before s.mu (never the reverse), matching persistLocked/persistSensorSnapshot.
// 若加载时 metrics_history.json 读取失败或备份失败（metricsLoadFailed），
// 拒绝覆盖目标文件，避免静默销毁历史数据。
func (s *FileStore) persistMetrics() error {
	if s.metricsPath == "" {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.metricsLoadFailed {
		return nil
	}
	s.mu.RLock()
	data, err := json.Marshal(s.metricArchive)
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	return writeStoreFile(s.metricsPath, data)
}

// Close flushes state and sensor and metric archives synchronously.
func (s *FileStore) Close() error {
	return errors.Join(s.persistLocked(), s.persistSensorSnapshot(), s.persistMetrics())
}

func (s *FileStore) writeBytesAtomic(path string, data []byte) error {
	if path == "" || len(data) == 0 {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	return writeStoreFile(path, data)
}

func writeStoreFile(path string, data []byte) error {
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write temp file %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename file %s: %w", path, err)
	}
	return nil
}

func (s *FileStore) kernelLogFilePath(nodeID string) string {
	if s.kernelLogsDir == "" || nodeID == "" || nodeID == "." || nodeID == ".." {
		return ""
	}
	clean := filepath.Base(nodeID)
	if clean == "" || clean == "." || clean == ".." {
		return ""
	}
	return filepath.Join(s.kernelLogsDir, clean+".json")
}

func (s *FileStore) loadKernelLogsLocked(nodeID string) []protocol.DmesgEntry {
	if logs, ok := s.kernelLogs[nodeID]; ok {
		return logs
	}
	p := s.kernelLogFilePath(nodeID)
	if p == "" {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var entries []protocol.DmesgEntry
	if json.Unmarshal(raw, &entries) == nil {
		s.kernelLogs[nodeID] = entries
		return entries
	}
	return nil
}

// GetNodeKernelLogs returns the persisted complete kernel log lines for nodeID.
func (s *FileStore) GetNodeKernelLogs(nodeID string) []protocol.DmesgEntry {
	s.mu.RLock()
	if src, ok := s.kernelLogs[nodeID]; ok {
		out := make([]protocol.DmesgEntry, len(src))
		copy(out, src)
		s.mu.RUnlock()
		return out
	}
	s.mu.RUnlock()

	s.mu.Lock()
	src := s.loadKernelLogsLocked(nodeID)
	var out []protocol.DmesgEntry
	if len(src) > 0 {
		out = make([]protocol.DmesgEntry, len(src))
		copy(out, src)
	}
	s.mu.Unlock()
	return out
}

// MergeNodeKernelLogs deduplicates overlapping suffix/prefix lines, appends new entries,
// and persists the full kernel log archive for nodeID only when entries changed (outside s.mu).
// Race guard: node existence is re-checked under the second lock, so a DeleteNode that
// lands between the two locked sections makes this call fail with an unknown-node error
// instead of writing merged entries back to memory or the kernel_logs file.
func (s *FileStore) MergeNodeKernelLogs(nodeID string, incoming []protocol.DmesgEntry) ([]protocol.DmesgEntry, error) {
	s.mu.Lock()
	if _, ok := s.state.Nodes[nodeID]; !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("unknown node %q", nodeID)
	}
	existingSrc := s.loadKernelLogsLocked(nodeID)
	existing := make([]protocol.DmesgEntry, len(existingSrc))
	copy(existing, existingSrc)
	logPath := s.kernelLogFilePath(nodeID)
	logsDir := s.kernelLogsDir
	// Per-node kernel-log lock; created under s.mu, held across the merge and
	// disk write so DeleteNode (which takes the same lock) serializes with it.
	km := s.klogMu[nodeID]
	if km == nil {
		km = &sync.Mutex{}
		s.klogMu[nodeID] = km
	}
	s.mu.Unlock()

	km.Lock()
	defer km.Unlock()

	// Run O(M+K) KMP merge outside s.mu so other API/heartbeat traffic is never blocked.
	merged := MergeKernelLogEntries(existing, incoming)
	// Content-aware change detection: compare element-wise instead of only
	// first/last (which missed middle-only edits) and never treat a nil-vs-empty
	// difference as a change.
	changed := len(merged) != len(existing)
	if !changed {
		for i := range merged {
			if merged[i] != existing[i] {
				changed = true
				break
			}
		}
	}

	s.mu.Lock()
	// Re-check under the lock: a concurrent DeleteNode must not be resurrected
	// by an in-flight merge writing kernel logs (or the file) back to disk.
	if _, ok := s.state.Nodes[nodeID]; !ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("unknown node %q", nodeID)
	}
	if changed || s.kernelLogs[nodeID] == nil {
		s.kernelLogs[nodeID] = merged
	}
	s.mu.Unlock()

	// Rewrite the disk archive only when content actually changed, or when the
	// persisted file does not exist yet (first save / externally deleted).
	// The old `len(diskBytes) > 0` check silently skipped persistence whenever
	// a merge produced no content change, so a restart after an external file
	// deletion could never re-save the in-memory archive.
	needWrite := changed
	if !needWrite && logPath != "" {
		if _, statErr := os.Stat(logPath); statErr != nil {
			needWrite = true
		}
	}
	if needWrite && logPath != "" {
		diskBytes, _ := json.Marshal(merged)
		if err := os.MkdirAll(logsDir, 0o700); err != nil {
			return nil, fmt.Errorf("create kernel logs dir: %w", err)
		}
		if err := s.writeBytesAtomic(logPath, diskBytes); err != nil {
			return nil, fmt.Errorf("write kernel log file: %w", err)
		}
	}

	out := make([]protocol.DmesgEntry, len(merged))
	copy(out, merged)
	return out, nil
}

// MergeKernelLogEntries combines existing stored dmesg entries with a fresh snapshot
// in O(M+K) time via KMP suffix-prefix matching without dropping earlier wrapped lines.
func MergeKernelLogEntries(existing, incoming []protocol.DmesgEntry) []protocol.DmesgEntry {
	if len(existing) == 0 {
		if len(incoming) > maxStoredKernelLogLines {
			return append([]protocol.DmesgEntry(nil), incoming[len(incoming)-maxStoredKernelLogLines:]...)
		}
		return append([]protocol.DmesgEntry(nil), incoming...)
	}
	if len(incoming) == 0 {
		return append([]protocol.DmesgEntry(nil), existing...)
	}

	m := len(existing)
	k := len(incoming)
	maxOverlap := m
	if k < maxOverlap {
		maxOverlap = k
	}

	entryEq := func(a, b protocol.DmesgEntry) bool {
		return a.Level == b.Level && a.Message == b.Message
	}

	// Build KMP prefix function over incoming[:maxOverlap].
	pi := make([]int, maxOverlap)
	for i := 1; i < maxOverlap; i++ {
		j := pi[i-1]
		for j > 0 && !entryEq(incoming[i], incoming[j]) {
			j = pi[j-1]
		}
		if entryEq(incoming[i], incoming[j]) {
			j++
		}
		pi[i] = j
	}

	// Scan existing[m-maxOverlap : m] to find the longest suffix matching a prefix of incoming.
	q := 0
	for i := m - maxOverlap; i < m; i++ {
		for q > 0 && (q == maxOverlap || !entryEq(existing[i], incoming[q])) {
			q = pi[q-1]
		}
		if q < maxOverlap && entryEq(existing[i], incoming[q]) {
			q++
		}
	}

	// Guard against accidental 1-2 line coincidence when timestamps do not match.
	for q > 0 && q < 3 {
		timeMatch := true
		for i := 0; i < q; i++ {
			if existing[m-q+i].Time != incoming[i].Time {
				timeMatch = false
				break
			}
		}
		if timeMatch {
			break
		}
		q = pi[q-1]
	}

	totalLen := m + (k - q)
	if totalLen <= maxStoredKernelLogLines {
		merged := make([]protocol.DmesgEntry, 0, totalLen)
		merged = append(merged, existing...)
		merged = append(merged, incoming[q:]...)
		return merged
	}
	// Trim oldest lines into a freshly sized slice so old backing arrays are freed.
	drop := totalLen - maxStoredKernelLogLines
	merged := make([]protocol.DmesgEntry, 0, maxStoredKernelLogLines)
	if drop < m {
		merged = append(merged, existing[drop:]...)
		merged = append(merged, incoming[q:]...)
	} else {
		inStart := q + (drop - m)
		merged = append(merged, incoming[inStart:]...)
	}
	return merged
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
	if _, ok := s.state.Nodes[nodeID]; !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	copyMap := make(map[string]NodeLayoutOverride, len(layout))
	for k, v := range layout {
		copyMap[k] = v
	}
	s.state.Layouts[nodeID] = copyMap
	s.mu.Unlock()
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
	rec, ok := s.state.Nodes[nodeID]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown node %q", nodeID)
	}
	now := time.Now().UTC()
	rec.Status = status
	if status == graph.StatusOnline {
		rec.LastSeen = now
	}
	s.nodeMetaRev++
	recordStatusBucketLocked(rec, now, status == graph.StatusOnline)
	s.mu.Unlock()
	return s.persistLocked()
}

// MarkOfflineIfExpired transitions online nodes whose LastSeen precedes cutoff to offline,
// and advances minute-level status buckets for offline nodes. Each online → offline
// transition increments nodeMetaRev (R11-P1-01).
func (s *FileStore) MarkOfflineIfExpired(cutoff time.Time) []string {
	s.mu.Lock()

	now := time.Now().UTC()
	var expired []string
	changed := false
	for id, rec := range s.state.Nodes {
		if rec.Status == graph.StatusOnline && rec.LastSeen.Before(cutoff) {
			rec.Status = graph.StatusOffline
			// R11-P1-01：online → offline 过期转换递增 nodeMetaRev，派发
			// 终界修订线性化检出收割器造成的状态变化。
			s.nodeMetaRev++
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
	persistState := len(expired) > 0
	if !persistState && changed {
		persistState = s.filePath != "" && time.Since(s.lastStatePersist) >= 60*time.Second
	}
	s.mu.Unlock()

	if persistState {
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

// persistLocked snapshots the full state under s.mu and writes it to state.json
// under persistMu. The caller must NOT hold s.mu. The global lock order is
// persistMu before s.mu (never the reverse). Because the snapshot is taken
// inside persistMu, the last writer to acquire persistMu publishes the newest
// snapshot, so an older snapshot can never overwrite newer committed state.
func (s *FileStore) persistLocked() error {
	if s.filePath == "" {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.Lock()
	s.lastStatePersist = time.Now()
	data, err := json.Marshal(s.state)
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	return writeStoreFile(s.filePath, data)
}

// persistSensorSnapshot snapshots the sensor archive under s.mu and writes it
// to sensor_history.json under persistMu, following the same lock order as
// persistLocked. 若加载时 sensor_history.json 读取失败或备份失败
// （sensorLoadFailed），拒绝覆盖目标文件，避免静默销毁历史温度数据。
func (s *FileStore) persistSensorSnapshot() error {
	if s.sensorPath == "" {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.sensorLoadFailed {
		return nil
	}
	s.mu.RLock()
	data, err := json.Marshal(s.sensorArchive)
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	s.lastSensorPersist.Store(time.Now().UnixNano())
	return writeStoreFile(s.sensorPath, data)
}

// ListManualAIEndpoints returns persisted custom AI endpoints (optionally filtered by nodeID).
// Returned records include raw APIKey for internal agent probing; HTTP handlers must mask it before serializing.
func (s *FileStore) ListManualAIEndpoints(nodeID string) []protocol.ManualAIEndpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]protocol.ManualAIEndpoint, 0, len(s.state.ManualAIEndpoints))
	for _, ep := range s.state.ManualAIEndpoints {
		if nodeID != "" && ep.NodeID != nodeID {
			continue
		}
		ep.HasKey = ep.APIKey != ""
		out = append(out, ep)
	}
	return out
}

// GetManualAIEndpoint fetches a single persisted custom AI endpoint by ID.
func (s *FileStore) GetManualAIEndpoint(id string) (protocol.ManualAIEndpoint, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, ep := range s.state.ManualAIEndpoints {
		if ep.ID == id {
			ep.HasKey = ep.APIKey != ""
			return ep, true
		}
	}
	return protocol.ManualAIEndpoint{}, false
}

// UpsertManualAIEndpoint creates or updates a custom AI endpoint and persists state.json atomically.
func (s *FileStore) UpsertManualAIEndpoint(ep protocol.ManualAIEndpoint) (protocol.ManualAIEndpoint, error) {
	s.mu.Lock()
	if ep.ID == "" {
		suffix, err := randomHex(6)
		if err != nil {
			s.mu.Unlock()
			return protocol.ManualAIEndpoint{}, err
		}
		ep.ID = "ai_ep_" + suffix
	}
	if ep.Created == "" {
		ep.Created = time.Now().UTC().Format(time.RFC3339)
	}

	updated := false
	for i := range s.state.ManualAIEndpoints {
		if s.state.ManualAIEndpoints[i].ID == ep.ID {
			if ep.APIKey == "" && ep.HasKey {
				ep.APIKey = s.state.ManualAIEndpoints[i].APIKey
			}
			if s.state.ManualAIEndpoints[i].Created != "" {
				ep.Created = s.state.ManualAIEndpoints[i].Created
			}
			ep.HasKey = ep.APIKey != ""
			s.state.ManualAIEndpoints[i] = ep
			updated = true
			break
		}
	}
	if !updated {
		ep.HasKey = ep.APIKey != ""
		s.state.ManualAIEndpoints = append(s.state.ManualAIEndpoints, ep)
	}
	s.mu.Unlock()
	if err := s.persistLocked(); err != nil {
		return protocol.ManualAIEndpoint{}, err
	}
	return ep, nil
}

// DeleteManualAIEndpoint removes a custom AI endpoint by ID and persists state.json atomically.
func (s *FileStore) DeleteManualAIEndpoint(id string) error {
	s.mu.Lock()
	idx := -1
	for i := range s.state.ManualAIEndpoints {
		if s.state.ManualAIEndpoints[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return fmt.Errorf("未找到指定的 AI 端点 (%s)", id)
	}
	s.state.ManualAIEndpoints = append(s.state.ManualAIEndpoints[:idx], s.state.ManualAIEndpoints[idx+1:]...)
	s.mu.Unlock()
	return s.persistLocked()
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
