// store_sensors_metrics.go — 心跳/主机指标与传感器历史持久化（自 store.go 拆分）。
package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
