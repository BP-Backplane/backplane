package master

// H-05: 辅助 store 加载失败保护 + FileStore sensor persist 时间戳竞态测试。
// 覆盖：audit_log.json / sensor_history.json / metrics_history.json /
// webservices_targets.json 损坏或不可读时，Close()/persistSensorSnapshot()/
// persistMetrics()/persistLocked() 不静默销毁原始字节：
//   - JSON 解析失败：原始字节保存到 <path>.corrupt.<unix>，目标文件可被覆盖；
//   - 读取失败（如目录占位）：loadFailed=true，后续写入拒绝覆盖目标文件。

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// corruptBackupExists 断言 dir 下存在 <base>.corrupt.* 备份且内容等于 orig。
func corruptBackupExists(t *testing.T, dir, base, orig string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, base+".corrupt.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatalf("缺少 .corrupt.* 备份: %s", base)
	}
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) == orig {
			return
		}
	}
	t.Fatalf(".corrupt.* 备份内容不匹配 %q", orig)
}

// ---------- 1. audit：损坏文件 Close 后原样保留在 .corrupt.*，Record 后才覆盖目标 ----------

func TestAuditCorruptFileNotWiped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit_log.json")
	orig := "{corrupt-content"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatalf("损坏文件应仅告警不阻断: %v", err)
	}
	if r := st.Query(AuditQueryFilter{}); r.Total != 0 {
		t.Fatalf("损坏文件应视为空历史: %+v", r)
	}
	// 解析失败：原始字节已保存到 .corrupt.*（目标文件可被后续写入覆盖）。
	corruptBackupExists(t, dir, "audit_log.json", orig)
	// Close() 后目标文件被覆盖（不再等于 orig），原始字节仍在 .corrupt.*。
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) == orig {
		t.Fatalf("Close 后损坏文件未被覆盖: %q", string(raw))
	}
	// 重新打开后第一次 Record 才把事件写入目标文件。
	st2, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.Record(newTestAuditEvent(1234, AuditCategoryService, AuditStatusSuccess)); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if string(raw) == orig {
		t.Fatal("Record 后损坏文件未被覆盖")
	}
	if r := st2.Query(AuditQueryFilter{}); r.Total != 1 {
		t.Fatalf("Record 后应有一条事件: %+v", r)
	}
}

// ---------- 2. audit：不可读（目录占位）文件仅告警，Close 不覆盖 ----------

func TestAuditUnreadableFileWarns(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "audit_log.json")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	st, err := newAuditStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.SetLogger(log.New(&buf, "", 0))
	t.Cleanup(func() { st.SetLogger(nil) })
	st.mu.Lock()
	st.loadEvents()
	st.mu.Unlock()
	if !strings.Contains(buf.String(), "failed to read") {
		t.Fatalf("目录占位应告警 failed to read: %q", buf.String())
	}
	// Close 对目录占位 best-effort：rename 到已有目录会失败，但目录本身不被破坏。
	_ = st.Close()
	if fi, err := os.Stat(blocker); err != nil || !fi.IsDir() {
		t.Fatalf("Close 后目录占位被破坏: %v %v", fi, err)
	}
}

// ---------- 3. webservices：损坏文件 persistLocked 后覆盖，原始字节在 .corrupt.* ----------

func TestWebSvcCorruptFileNotWiped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webservices_targets.json")
	orig := "{bad-json"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newWebservicesTargetStore(dir)
	if got := st.listByNode("n1"); len(got) != 0 {
		t.Fatalf("损坏文件应视为空列表: %+v", got)
	}
	corruptBackupExists(t, dir, "webservices_targets.json", orig)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != orig {
		t.Fatalf("损坏文件被静默改写: %q", string(raw))
	}
	// persistLocked 在 loadFailed=false（备份成功）时覆盖损坏文件。
	if err := st.persistLocked(); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if string(raw) == orig {
		t.Fatal("persistLocked 后损坏文件未被覆盖")
	}
}

// ---------- 4. webservices：不可读（目录占位）文件 loadFailed，persistLocked 不覆盖 ----------

func TestWebSvcUnreadableFileWarns(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "webservices_targets.json")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	st := newWebservicesTargetStore(dir)
	if got := st.listByNode("n1"); len(got) != 0 {
		t.Fatalf("目录占位应视为空列表: %+v", got)
	}
	if err := st.persistLocked(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(blocker); err != nil || !fi.IsDir() {
		t.Fatalf("persistLocked 后目录占位被破坏: %v %v", fi, err)
	}
}

// ---------- 5. FileStore sensor：损坏文件 Close 后原始字节保留在 .corrupt.* ----------

func TestSensorCorruptFilePreservedAfterClose(t *testing.T) {
	dir := t.TempDir()
	sensorPath := filepath.Join(dir, "sensor_history.json")
	orig := "{corrupt-sensor"
	if err := os.WriteFile(sensorPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	// 解析失败：原始字节在 .corrupt.*；目标文件被覆盖为空 archive。
	corruptBackupExists(t, dir, "sensor_history.json", orig)
}

// ---------- 6. FileStore sensor：不可读（目录占位）Close 不覆盖 ----------

func TestSensorUnreadableFileNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "sensor_history.json")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(blocker); err != nil || !fi.IsDir() {
		t.Fatalf("Close 后目录占位被破坏: %v %v", fi, err)
	}
}

// ---------- 7. FileStore metrics：损坏文件 Close 后原始字节保留在 .corrupt.* ----------

func TestMetricsCorruptFilePreservedAfterClose(t *testing.T) {
	dir := t.TempDir()
	metricsPath := filepath.Join(dir, "metrics_history.json")
	orig := "{corrupt-metrics"
	if err := os.WriteFile(metricsPath, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	if err := fs.UpdateHeartbeat("n1", protocol.HeartbeatPayload{TimestampUnix: time.Now().Unix(), MemUsedBytes: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	corruptBackupExists(t, dir, "metrics_history.json", orig)
}

// ---------- 8. sensor persist 与状态变更 -race 并发 ----------

func TestSensorPersistContendedWithStateMutations(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				rep := protocol.NodeTopologyReport{NodeID: "n1", CollectedAt: time.Now().Unix()}
				rep.Sensors = append(rep.Sensors, protocol.SensorReading{
					Name: "cpu", Kind: "temp", Value: 40 + float64(w),
				})
				if err := fs.SaveTopologyReport("n1", rep); err != nil {
					t.Errorf("SaveTopologyReport: %v", err)
				}
				_ = fs.persistSensorSnapshot()
				_ = fs.persistLocked()
			}
		}(w)
	}
	wg.Wait()
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
}

// ---------- 9. sensor persist 在 throttle 窗口内首屏可见 ----------

func TestSensorPersistRespectsThrottleWindow(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline}); err != nil {
		t.Fatal(err)
	}
	rep := protocol.NodeTopologyReport{NodeID: "n1", CollectedAt: time.Now().Unix()}
	rep.Sensors = append(rep.Sensors, protocol.SensorReading{Name: "cpu", Kind: "temp", Value: 42})
	if err := fs.SaveTopologyReport("n1", rep); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.GetSensorHistory24h("n1"); len(got) == 0 {
		t.Fatal("首屏 sensor 历史缺失")
	}
}
