// store_topology_persist.go — 拓扑/节点元数据/内核日志持久化与节点生命周期辅助（自 store.go 拆分）。
package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
