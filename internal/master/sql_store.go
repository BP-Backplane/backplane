// sql_store.go — SQLStore（PostgreSQL/MySQL 后端 + 内存 FileStore 缓存的 Store 实现，自 sql_backend.go 拆分）。
package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// SQLStore implements Store backed by PostgreSQL or MySQL plus an in-memory FileStore cache.
type SQLStore struct {
	mem       *FileStore
	repo      *sqlRepo
	logger    *log.Logger
	retention RetentionConfig

	mu            sync.Mutex
	lastMetricsTS map[string]time.Time
	lastSensorsTS map[string]time.Time

	// flushWg tracks outstanding async node-scoped flushes (metrics, sensors,
	// kernel logs) so Close can wait for them before the final synchronous
	// flush and DB shutdown.
	flushWg sync.WaitGroup

	// nodeCommitMu serializes per-node commits and nodeCommitState tracks the
	// newest committed snapshot version per node, so older async upserts can
	// never land after a newer update.
	nodeCommitMu sync.Mutex
	nodeCommit   map[string]*nodeCommitState

	// nodeLifeMu guards nodeLife, a map of per-node lifecycle mutexes. Each
	// per-node persistence path (snapshots, metrics, sensors, kernel logs) and
	// DeleteNode hold the same mutex, so deletion is fully serialized with all
	// async flushes for one node.
	nodeLifeMu sync.Mutex
	nodeLife   map[string]*sync.Mutex
}

// nodeCommitState records the snapshot sequence counter and the highest
// snapshot version already committed to SQL for one node. tombstone absorbs
// every snapshot sequence assigned before a deletion; commits with seq <=
// tombstone are rejected so late async tasks cannot resurrect a deleted node.
type nodeCommitState struct {
	nextSeq    uint64
	lastCommit uint64
	tombstone  uint64
}

// NewSQLStore initializes schema in PostgreSQL/MySQL and hydrates an in-memory cache from SQL tables.
func NewSQLStore(repo *sqlRepo, retention RetentionConfig, logger *log.Logger) (*SQLStore, error) {
	if logger == nil {
		logger = log.Default()
	}
	mem, err := NewFileStore("")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := repo.ensureSchema(ctx); err != nil {
		return nil, err
	}

	s := &SQLStore{
		mem:           mem,
		repo:          repo,
		logger:        logger,
		retention:     retention,
		lastMetricsTS: make(map[string]time.Time),
		lastSensorsTS: make(map[string]time.Time),
		nodeCommit:    make(map[string]*nodeCommitState),
		nodeLife:      make(map[string]*sync.Mutex),
	}
	if retention.MetricsHours > 0 {
		mem.metricRetention = int64(max(retention.MetricsHours, 24)) * 3600
	}
	if err := s.hydrateFromSQL(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SQLStore) hydrateFromSQL(ctx context.Context) error {
	// 1. Nodes + topologies + layouts
	rows, err := s.repo.db.QueryContext(ctx, "SELECT id, node_secret, record_json, topology_json, layout_json FROM "+s.repo.qid(s.repo.tbl("nodes")))
	if err != nil {
		return fmt.Errorf("加载 SQL nodes 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, nodeSecret, recRaw, topoRaw, layoutRaw string
		if err := rows.Scan(&id, &nodeSecret, &recRaw, &topoRaw, &layoutRaw); err != nil {
			return fmt.Errorf("扫描 SQL nodes 行失败: %w", err)
		}
		var rec NodeRecord
		if err := json.Unmarshal([]byte(recRaw), &rec); err != nil {
			return fmt.Errorf("解码 SQL node %q 失败: %w", id, err)
		}
		if rec.ID == "" {
			return fmt.Errorf("SQL node 行 %q 缺少 id", id)
		}
		if rec.Secret == "" && nodeSecret != "" {
			rec.Secret = nodeSecret
		}
		s.mem.state.Nodes[rec.ID] = &rec
		if topoRaw != "" && topoRaw != "null" {
			var topo protocol.NodeTopologyReport
			if err := json.Unmarshal([]byte(topoRaw), &topo); err != nil {
				return fmt.Errorf("解码 %s 的 SQL topology 失败: %w", id, err)
			}
			if topo.NodeID == "" {
				return fmt.Errorf("%s 的 SQL topology 行缺少 node_id", id)
			}
			s.mem.state.Topologies[topo.NodeID] = &topo
		}
		if layoutRaw != "" && layoutRaw != "{}" {
			var layout map[string]NodeLayoutOverride
			if err := json.Unmarshal([]byte(layoutRaw), &layout); err != nil {
				return fmt.Errorf("解码 %s 的 SQL layout 失败: %w", id, err)
			}
			if len(layout) == 0 {
				return fmt.Errorf("%s 的 SQL layout 行为空", id)
			}
			s.mem.state.Layouts[id] = layout
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL nodes 失败: %w", err)
	}

	// 2. Tokens
	tRows, err := s.repo.db.QueryContext(ctx, "SELECT token_json FROM "+s.repo.qid(s.repo.tbl("tokens")))
	if err != nil {
		return fmt.Errorf("加载 SQL tokens 失败: %w", err)
	}
	defer func() { _ = tRows.Close() }()
	for tRows.Next() {
		var raw string
		if err := tRows.Scan(&raw); err != nil {
			return fmt.Errorf("扫描 SQL tokens 行失败: %w", err)
		}
		var tok TokenRecord
		if err := json.Unmarshal([]byte(raw), &tok); err != nil {
			return fmt.Errorf("解码 SQL token 失败: %w", err)
		}
		if tok.Token == "" {
			return fmt.Errorf("SQL token 行缺少 token 字段")
		}
		s.mem.state.Tokens[tok.Token] = &tok
	}
	if err := tRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL tokens 失败: %w", err)
	}

	// 3. Manual AI Endpoints
	aiRows, err := s.repo.db.QueryContext(ctx, "SELECT endpoint_json FROM "+s.repo.qid(s.repo.tbl("ai_endpoints")))
	if err != nil {
		return fmt.Errorf("加载 SQL ai_endpoints 失败: %w", err)
	}
	defer func() { _ = aiRows.Close() }()
	for aiRows.Next() {
		var raw string
		if err := aiRows.Scan(&raw); err != nil {
			return fmt.Errorf("扫描 SQL ai_endpoints 行失败: %w", err)
		}
		var ep protocol.ManualAIEndpoint
		if err := json.Unmarshal([]byte(raw), &ep); err != nil {
			return fmt.Errorf("解码 SQL AI 端点失败: %w", err)
		}
		if ep.ID == "" {
			return fmt.Errorf("SQL AI 端点行缺少 id")
		}
		s.mem.state.ManualAIEndpoints = append(s.mem.state.ManualAIEndpoints, ep)
	}
	if err := aiRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL ai_endpoints 失败: %w", err)
	}

	// 4. Metrics & Sensors (bounded retention)
	now := time.Now().Unix()
	since := now - s.mem.metricRetention
	mRows, err := s.repo.db.QueryContext(ctx, s.repo.rebind("SELECT node_id, tier, sample_json FROM "+s.repo.qid(s.repo.tbl("metrics_samples"))+" WHERE ts >= ? AND (tier = ? OR ts >= ?) ORDER BY ts ASC"), since, "archive", now-metricFineRetentionSec)
	if err != nil {
		return fmt.Errorf("加载 SQL metrics_samples 失败: %w", err)
	}
	defer func() { _ = mRows.Close() }()
	for mRows.Next() {
		var nid, tier, raw string
		if err := mRows.Scan(&nid, &tier, &raw); err != nil {
			return fmt.Errorf("扫描 SQL metrics_samples 行失败: %w", err)
		}
		var smp HostMetricSample
		if err := json.Unmarshal([]byte(raw), &smp); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 指标样本失败: %w", nid, err)
		}
		if tier == "archive" {
			s.mem.metricArchive[nid] = append(s.mem.metricArchive[nid], smp)
		} else {
			s.mem.metricHistory[nid] = append(s.mem.metricHistory[nid], smp)
		}
	}
	if err := mRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL metrics_samples 失败: %w", err)
	}

	for nodeID, samples := range s.mem.metricArchive {
		s.mem.metricArchive[nodeID] = compactMetricsArchive(samples, now, s.mem.metricRetention)
	}
	for nodeID, samples := range s.mem.metricHistory {
		start := sort.Search(len(samples), func(i int) bool { return samples[i].TS >= now-metricFineRetentionSec })
		start = max(start, len(samples)-maxRecentMetricSamples)
		s.mem.metricHistory[nodeID] = samples[start:]
	}

	sSince := time.Now().UTC().Add(-time.Duration(max(s.retention.SensorHours, 24)) * time.Hour).Unix()
	sRows, err := s.repo.db.QueryContext(ctx, s.repo.rebind("SELECT node_id, tier, snapshot_json FROM "+s.repo.qid(s.repo.tbl("sensor_samples"))+" WHERE ts >= ? ORDER BY ts ASC"), sSince)
	if err != nil {
		return fmt.Errorf("加载 SQL sensor_samples 失败: %w", err)
	}
	defer func() { _ = sRows.Close() }()
	for sRows.Next() {
		var nid, tier, raw string
		if err := sRows.Scan(&nid, &tier, &raw); err != nil {
			return fmt.Errorf("扫描 SQL sensor_samples 行失败: %w", err)
		}
		var snap SensorSnapshot
		if err := json.Unmarshal([]byte(raw), &snap); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 传感器快照失败: %w", nid, err)
		}
		if tier == "archive" {
			s.mem.sensorArchive[nid] = append(s.mem.sensorArchive[nid], snap)
		} else {
			s.mem.sensorHistory[nid] = append(s.mem.sensorHistory[nid], snap)
		}
	}
	if err := sRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL sensor_samples 失败: %w", err)
	}

	// 5. Kernel logs
	kRows, err := s.repo.db.QueryContext(ctx, "SELECT node_id, entry_json FROM "+s.repo.qid(s.repo.tbl("kernel_logs"))+" ORDER BY seq_id ASC")
	if err != nil {
		return fmt.Errorf("加载 SQL kernel_logs 失败: %w", err)
	}
	defer func() { _ = kRows.Close() }()
	for kRows.Next() {
		var nid, raw string
		if err := kRows.Scan(&nid, &raw); err != nil {
			return fmt.Errorf("扫描 SQL kernel_logs 行失败: %w", err)
		}
		var entry protocol.DmesgEntry
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 内核日志失败: %w", nid, err)
		}
		s.mem.kernelLogs[nid] = append(s.mem.kernelLogs[nid], entry)
	}
	if err := kRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL kernel_logs 失败: %w", err)
	}

	return nil
}

// deepCopy returns an immutable snapshot of the record: every slice field is
// re-allocated so concurrent heartbeats mutating the live record cannot race
// with marshaling this copy.
func (n NodeRecord) deepCopy() NodeRecord {
	out := n
	out.StatusHistory = append([]StatusBucket(nil), n.StatusHistory...)
	out.Host.StoragePartitions = append([]protocol.StoragePartition(nil), n.Host.StoragePartitions...)
	out.Host.PrimaryIPs = append([]string(nil), n.Host.PrimaryIPs...)
	out.Host.PrimaryCIDRs = append([]string(nil), n.Host.PrimaryCIDRs...)
	out.Host.TunnelIPs = append([]string(nil), n.Host.TunnelIPs...)
	out.LastHeartbeat.StoragePartitions = append([]protocol.StoragePartition(nil), n.LastHeartbeat.StoragePartitions...)
	out.LastHeartbeat.NetInterfaces = append([]protocol.InterfaceThroughput(nil), n.LastHeartbeat.NetInterfaces...)
	out.Meta.Tags = append([]string(nil), n.Meta.Tags...)
	return out
}

func (s *SQLStore) persistNodeSnapshot(nodeID string) error {
	s.mem.mu.RLock()
	rec := s.mem.state.Nodes[nodeID]
	if rec == nil {
		s.mem.mu.RUnlock()
		return nil
	}
	snap := rec.deepCopy()
	var topo *protocol.NodeTopologyReport
	if t := s.mem.state.Topologies[nodeID]; t != nil {
		cp := *t
		topo = &cp
	}
	var layout map[string]NodeLayoutOverride
	if l := s.mem.state.Layouts[nodeID]; len(l) > 0 {
		layout = make(map[string]NodeLayoutOverride, len(l))
		for k, v := range l {
			layout[k] = v
		}
	}
	seq := s.bumpNodeSeq(nodeID)
	s.mem.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return s.commitNodeState(ctx, nodeID, seq, snap, topo, layout)
}

// nodeLifecycle returns the shared per-node lifecycle mutex. Callers hold it
// across a check plus SQL write (or a full deletion) so one node's persistence
// steps never interleave with its deletion.
func (s *SQLStore) nodeLifecycle(nodeID string) *sync.Mutex {
	s.nodeLifeMu.Lock()
	defer s.nodeLifeMu.Unlock()
	m, ok := s.nodeLife[nodeID]
	if !ok {
		m = &sync.Mutex{}
		s.nodeLife[nodeID] = m
	}
	return m
}

// tombstone returns the current deletion watermark for a node.
func (s *SQLStore) tombstone(nodeID string) uint64 {
	s.nodeCommitMu.Lock()
	defer s.nodeCommitMu.Unlock()
	if st, ok := s.nodeCommit[nodeID]; ok {
		return st.tombstone
	}
	return 0
}

func (s *SQLStore) bumpNodeSeq(nodeID string) uint64 {
	s.nodeCommitMu.Lock()
	defer s.nodeCommitMu.Unlock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	st.nextSeq++
	return st.nextSeq
}

// commitNodeState writes the snapshot to SQL unless a newer snapshot for the
// same node already committed or the node was deleted (tombstone) before this
// snapshot was assigned. The per-node lifecycle mutex is held across the
// check and the write so commits for one node are fully serialized, the
// highest version always lands last, and DeleteNode fully serializes with it.
func (s *SQLStore) commitNodeState(ctx context.Context, nodeID string, seq uint64, rec NodeRecord, topo *protocol.NodeTopologyReport, layout map[string]NodeLayoutOverride) error {
	life := s.nodeLifecycle(nodeID)
	life.Lock()
	defer life.Unlock()

	s.nodeCommitMu.Lock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	if seq <= st.tombstone || seq <= st.lastCommit {
		s.nodeCommitMu.Unlock()
		return nil
	}
	err := s.repo.upsertNodeState(ctx, s.repo.db, &rec, topo, layout)
	if err == nil {
		st.lastCommit = seq
	}
	s.nodeCommitMu.Unlock()
	return err
}

func (s *SQLStore) EnsureInitialToken(preferred string, reusable bool) (string, error) {
	tok, err := s.mem.EnsureInitialToken(preferred, reusable)
	if err != nil {
		return "", err
	}
	s.mem.mu.RLock()
	rec := s.mem.state.Tokens[tok]
	s.mem.mu.RUnlock()
	if rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.repo.upsertToken(ctx, s.repo.db, rec); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func (s *SQLStore) CreateToken(reusable bool, ttl time.Duration) (string, error) {
	tok, err := s.mem.CreateToken(reusable, ttl)
	if err != nil {
		return "", err
	}
	s.mem.mu.RLock()
	rec := s.mem.state.Tokens[tok]
	s.mem.mu.RUnlock()
	if rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.repo.upsertToken(ctx, s.repo.db, rec); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func (s *SQLStore) ValidateAndConsumeToken(token string) (bool, error) {
	s.mem.mu.RLock()
	rec, exists := s.mem.state.Tokens[token]
	reusable := exists && rec.Reusable
	s.mem.mu.RUnlock()

	// One-time and expired tokens: remove the durable SQL row transactionally
	// first, then mirror the removal in memory. If the SQL delete fails,
	// nothing is consumed anywhere and the caller gets an error.
	if !reusable {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tx, err := s.repo.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		res, err := tx.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("tokens"))+" WHERE token = ?"), token)
		if err != nil {
			return false, err
		}
		if _, err := res.RowsAffected(); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
	}
	ok, err := s.mem.ValidateAndConsumeToken(token)
	if err != nil {
		return ok, err
	}
	return ok, nil
}

func (s *SQLStore) SaveNode(rec *NodeRecord) error {
	if err := s.mem.SaveNode(rec); err != nil {
		return err
	}
	return s.persistNodeSnapshot(rec.ID)
}

func (s *SQLStore) GetNode(id string) (*NodeRecord, bool) { return s.mem.GetNode(id) }

// GetNodeWithRev delegates to the in-memory FileStore (P0-02/R10).
func (s *SQLStore) GetNodeWithRev(id string) (*NodeRecord, uint64, bool) {
	return s.mem.GetNodeWithRev(id)
}
func (s *SQLStore) VerifyNodeSecret(id, secret string) bool {
	return s.mem.VerifyNodeSecret(id, secret)
}
func (s *SQLStore) ListNodes() []NodeRecord         { return s.mem.ListNodes() }
func (s *SQLStore) NodeCounts() (total, online int) { return s.mem.NodeCounts() }

func (s *SQLStore) UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error {
	if err := s.mem.UpdateHeartbeat(nodeID, hb); err != nil {
		return err
	}
	now := time.Now()
	s.mu.Lock()
	shouldFlushMetrics := now.Sub(s.lastMetricsTS[nodeID]) >= 15*time.Second
	if shouldFlushMetrics {
		s.lastMetricsTS[nodeID] = now
	}
	s.mu.Unlock()

	if shouldFlushMetrics {
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			s.flushNodeMetricsToSQL(nodeID)
		}()
	}
	return nil
}

// sqlTestFlushGate, when non-nil, is invoked at a deterministic point inside
// each per-node async flush (after the in-memory snapshot is taken, before the
// SQL write under the node lifecycle lock). Tests use it to interleave
// DeleteNode with an in-flight flush without racing the real clock.
var sqlTestFlushGate func(nodeID string)

func (s *SQLStore) flushNodeMetricsToSQL(nodeID string) {
	life := s.nodeLifecycle(nodeID)
	gen := s.tombstone(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		// Node deleted; a stale flush must not resurrect its rows.
		s.mem.mu.RUnlock()
		return
	}
	recent := append([]HostMetricSample(nil), s.mem.metricHistory[nodeID]...)
	archive := append([]HostMetricSample(nil), s.mem.metricArchive[nodeID]...)
	s.mem.mu.RUnlock()

	_ = s.persistNodeSnapshot(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		s.mem.mu.RUnlock()
		return
	}
	s.mem.mu.RUnlock()

	if sqlTestFlushGate != nil {
		sqlTestFlushGate(nodeID)
	}

	if len(recent) > 10 {
		recent = recent[len(recent)-10:]
	}
	archive = sqlMinuteMetrics(archive, time.Now().Unix())
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}

	life.Lock()
	defer life.Unlock()
	if s.tombstone(nodeID) > gen {
		// Node deleted after this flush started; reject the late writes.
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.repo.upsertMetricsSamples(ctx, s.repo.db, nodeID, "recent", recent)
	_ = s.repo.upsertMetricsSamples(ctx, s.repo.db, nodeID, "archive", archive)

	now := time.Now().Unix()
	_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("metrics_samples"))+" WHERE node_id = ? AND (ts < ? OR (tier = ? AND ts < ?))"), nodeID, now-s.mem.metricRetention, "recent", now-metricFineRetentionSec)
}

// SQL keeps the original minute rows, which are compacted in memory on load.
func sqlMinuteMetrics(archive []HostMetricSample, now int64) []HostMetricSample {
	boundary := (now-metricFineRetentionSec)/metricRollupSec*metricRollupSec + metricRollupSec
	start := sort.Search(len(archive), func(i int) bool { return archive[i].TS >= boundary })
	return archive[start:]
}

func (s *SQLStore) UpdateHost(nodeID string, host protocol.HostSummary) error {
	if err := s.mem.UpdateHost(nodeID, host); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}

func (s *SQLStore) SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error {
	if err := s.mem.SaveTopologyReport(nodeID, report); err != nil {
		return err
	}
	if err := s.persistNodeSnapshot(nodeID); err != nil {
		return err
	}

	now := time.Now()
	s.mu.Lock()
	shouldFlush := now.Sub(s.lastSensorsTS[nodeID]) >= 30*time.Second
	if shouldFlush {
		s.lastSensorsTS[nodeID] = now
	}
	s.mu.Unlock()
	if shouldFlush {
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			s.flushNodeSensorsToSQL(nodeID)
		}()
	}
	return nil
}

func (s *SQLStore) flushNodeSensorsToSQL(nodeID string) {
	life := s.nodeLifecycle(nodeID)
	gen := s.tombstone(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		s.mem.mu.RUnlock()
		return
	}
	recent := append([]SensorSnapshot(nil), s.mem.sensorHistory[nodeID]...)
	archive := append([]SensorSnapshot(nil), s.mem.sensorArchive[nodeID]...)
	s.mem.mu.RUnlock()
	if len(recent) > 5 {
		recent = recent[len(recent)-5:]
	}
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}

	if sqlTestFlushGate != nil {
		sqlTestFlushGate(nodeID)
	}

	life.Lock()
	defer life.Unlock()
	if s.tombstone(nodeID) > gen {
		// Node deleted after this flush started; reject the late writes.
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = s.repo.upsertSensorSamples(ctx, s.repo.db, nodeID, "recent", recent)
	_ = s.repo.upsertSensorSamples(ctx, s.repo.db, nodeID, "archive", archive)

	cutoff := time.Now().UTC().Add(-time.Duration(max(s.retention.SensorHours, 24)) * time.Hour).Unix()
	_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("sensor_samples"))+" WHERE node_id = ? AND ts < ?"), nodeID, cutoff)
}

func (s *SQLStore) GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool) {
	return s.mem.GetTopologyReport(nodeID)
}

func (s *SQLStore) UpdateNodeMeta(nodeID string, meta NodeMeta) (*NodeRecord, error) {
	rec, err := s.mem.UpdateNodeMeta(nodeID, meta)
	if err != nil {
		return nil, err
	}
	if pErr := s.persistNodeSnapshot(nodeID); pErr != nil {
		return nil, pErr
	}
	return rec, nil
}

func (s *SQLStore) DeleteNode(nodeID string) error {
	life := s.nodeLifecycle(nodeID)
	life.Lock()
	defer life.Unlock()

	rec, ok := s.mem.GetNode(nodeID)
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	if rec.Status == graph.StatusOnline {
		return ErrNodeOnlineDeleteForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, spec := range []struct{ table, col string }{
		{"nodes", "id"},
		{"metrics_samples", "node_id"},
		{"sensor_samples", "node_id"},
		{"kernel_logs", "node_id"},
		{"ai_endpoints", "node_id"},
	} {
		q := s.repo.rebind(fmt.Sprintf("DELETE FROM %s WHERE %s = ?", s.repo.qid(s.repo.tbl(spec.table)), s.repo.qid(spec.col)))
		if _, err := tx.ExecContext(ctx, q, nodeID); err != nil {
			return fmt.Errorf("删除节点 %s 的 %s 失败: %w", nodeID, spec.table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交节点 %s 删除失败: %w", nodeID, err)
	}
	// Durable cascade succeeded; now drop the in-memory state.
	if err := s.mem.DeleteNode(nodeID); err != nil {
		return err
	}
	// Absorb every snapshot sequence assigned before this deletion so late
	// async commits for the deleted generation are rejected. Keep the state
	// entry (do not delete it) so the watermark survives and a re-registered
	// node gets a higher sequence and can commit again.
	s.nodeCommitMu.Lock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	if st.nextSeq > st.tombstone {
		st.tombstone = st.nextSeq
	}
	s.nodeCommitMu.Unlock()
	return nil
}

func (s *SQLStore) GetSensorHistory(nodeID string) []SensorSnapshot {
	return s.mem.GetSensorHistory(nodeID)
}
func (s *SQLStore) GetSensorHistory24h(nodeID string) []SensorSnapshot {
	return s.mem.GetSensorHistory24h(nodeID)
}
func (s *SQLStore) GetNodeMetricsHistory(nodeID string, sinceTS int64) []HostMetricSample {
	return s.mem.GetNodeMetricsHistory(nodeID, sinceTS)
}
func (s *SQLStore) GetNodeKernelLogs(nodeID string) []protocol.DmesgEntry {
	return s.mem.GetNodeKernelLogs(nodeID)
}

func (s *SQLStore) MergeNodeKernelLogs(nodeID string, incoming []protocol.DmesgEntry) ([]protocol.DmesgEntry, error) {
	merged, err := s.mem.MergeNodeKernelLogs(nodeID, incoming)
	if err != nil {
		return nil, err
	}
	if len(incoming) > 0 {
		life := s.nodeLifecycle(nodeID)
		gen := s.tombstone(nodeID)
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			if sqlTestFlushGate != nil {
				sqlTestFlushGate(nodeID)
			}
			life.Lock()
			defer life.Unlock()
			if s.tombstone(nodeID) > gen {
				// Node deleted after this merge spawned; drop the late writes.
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.repo.appendKernelLogs(ctx, s.repo.db, nodeID, incoming, s.retention.KernelLines)
		}()
	}
	return merged, nil
}

func (s *SQLStore) SaveNodeLayout(nodeID string, layout map[string]NodeLayoutOverride) error {
	if err := s.mem.SaveNodeLayout(nodeID, layout); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}
func (s *SQLStore) GetNodeLayout(nodeID string) map[string]NodeLayoutOverride {
	return s.mem.GetNodeLayout(nodeID)
}

func (s *SQLStore) SetNodeStatus(nodeID string, status graph.NodeStatus) error {
	if err := s.mem.SetNodeStatus(nodeID, status); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}

func (s *SQLStore) MarkOfflineIfExpired(cutoff time.Time) []string {
	ids := s.mem.MarkOfflineIfExpired(cutoff)
	for _, id := range ids {
		_ = s.persistNodeSnapshot(id)
	}
	return ids
}

func (s *SQLStore) ListManualAIEndpoints(nodeID string) []protocol.ManualAIEndpoint {
	return s.mem.ListManualAIEndpoints(nodeID)
}
func (s *SQLStore) GetManualAIEndpoint(id string) (protocol.ManualAIEndpoint, bool) {
	return s.mem.GetManualAIEndpoint(id)
}

func (s *SQLStore) UpsertManualAIEndpoint(ep protocol.ManualAIEndpoint) (protocol.ManualAIEndpoint, error) {
	saved, err := s.mem.UpsertManualAIEndpoint(ep)
	if err != nil {
		return saved, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := s.repo.upsertAIEndpoint(ctx, s.repo.db, saved); err != nil {
		return saved, err
	}
	return saved, nil
}

func (s *SQLStore) DeleteManualAIEndpoint(id string) error {
	if err := s.mem.DeleteManualAIEndpoint(id); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_, err := s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("ai_endpoints"))+" WHERE id = ?"), id)
	return err
}

func (s *SQLStore) Close() error {
	// Wait for outstanding async flushes so the final synchronous flush below
	// observes a quiesced store and no goroutine races the DB shutdown.
	s.flushWg.Wait()
	s.nodeCommitMu.Lock()
	s.nodeCommit = make(map[string]*nodeCommitState)
	s.nodeCommitMu.Unlock()
	s.nodeLifeMu.Lock()
	s.nodeLife = make(map[string]*sync.Mutex)
	s.nodeLifeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var errs []error
	for _, n := range s.mem.ListNodes() {
		s.mem.mu.RLock()
		rec := s.mem.state.Nodes[n.ID]
		if rec == nil {
			s.mem.mu.RUnlock()
			continue
		}
		snap := rec.deepCopy()
		var topo *protocol.NodeTopologyReport
		if t := s.mem.state.Topologies[n.ID]; t != nil {
			cp := *t
			topo = &cp
		}
		var layout map[string]NodeLayoutOverride
		if l := s.mem.state.Layouts[n.ID]; len(l) > 0 {
			layout = make(map[string]NodeLayoutOverride, len(l))
			for k, v := range l {
				layout[k] = v
			}
		}
		mRecent := append([]HostMetricSample(nil), s.mem.metricHistory[n.ID]...)
		mArchive := append([]HostMetricSample(nil), s.mem.metricArchive[n.ID]...)
		sRecent := append([]SensorSnapshot(nil), s.mem.sensorHistory[n.ID]...)
		sArchive := append([]SensorSnapshot(nil), s.mem.sensorArchive[n.ID]...)
		s.mem.mu.RUnlock()

		if err := s.repo.upsertNodeState(ctx, s.repo.db, &snap, topo, layout); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert node %s: %w", n.ID, err))
		}
		if err := s.repo.upsertMetricsSamples(ctx, s.repo.db, n.ID, "recent", mRecent); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert metrics recent %s: %w", n.ID, err))
		}
		if err := s.repo.upsertMetricsSamples(ctx, s.repo.db, n.ID, "archive", sqlMinuteMetrics(mArchive, time.Now().Unix())); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert metrics archive %s: %w", n.ID, err))
		}
		if err := s.repo.upsertSensorSamples(ctx, s.repo.db, n.ID, "recent", sRecent); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert sensors recent %s: %w", n.ID, err))
		}
		if err := s.repo.upsertSensorSamples(ctx, s.repo.db, n.ID, "archive", sArchive); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert sensors archive %s: %w", n.ID, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		_ = s.repo.db.Close()
		return err
	}
	return s.repo.db.Close()
}
