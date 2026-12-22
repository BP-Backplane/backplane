package master

// webservicesTargetStore 的内部（同包）单元测试：直接验证持久化失败回滚红线
// 与 decodePerfSnapshot 的两种解析形态。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// hasTarget 判断 nodeID 下是否已存在指定 targetID。仅测试使用。
func (st *webservicesTargetStore) hasTarget(nodeID, targetID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, t := range st.targets[nodeID] {
		if t.ID == targetID {
			return true
		}
	}
	return false
}

// TestStorePersistFailureRollback 红线：persist() 失败必须回滚内存，
// 绝不允许「落盘失败但内存留存新数据」。通过目录占位与文件路径阻断制造 uid 无关的确定性落盘失败。
func TestStorePersistFailureRollback(t *testing.T) {
	base := t.TempDir()
	roDir := filepath.Join(base, "ro-data")
	if err := os.MkdirAll(roDir, 0o750); err != nil {
		t.Fatalf("mkdir ro-data: %v", err)
	}
	targetFile := filepath.Join(roDir, "webservices_targets.json")
	st := newWebservicesTargetStore(roDir)

	// 阶段 1：同名目录阻断 rename → 即使在 root 容器内也必然落盘失败，且内存不留新数据。
	if err := os.MkdirAll(targetFile, 0o700); err != nil {
		t.Fatalf("mkdir blocker: %v", err)
	}
	if _, err := st.upsert("n1", protocol.WebSvcTargetConfig{
		Kind: protocol.WebSvcKindNginx, Name: "目标A", Password: "pw-a", Enabled: true,
	}); err == nil {
		t.Fatal("expected upsert error when persist fails")
	}
	if list := st.listByNode("n1"); len(list) != 0 {
		t.Fatalf("memory polluted after failed upsert: %+v", list)
	}

	// 恢复可写 → 成功新建目标B。
	if err := os.Remove(targetFile); err != nil {
		t.Fatalf("remove blocker: %v", err)
	}
	cfgB, err := st.upsert("n1", protocol.WebSvcTargetConfig{Kind: protocol.WebSvcKindNginx, Name: "目标B"})
	if err != nil {
		t.Fatalf("upsert B after restore: %v", err)
	}

	// 阶段 2：用普通文件作为父路径阻断 MkdirAll（ENOTDIR，uid 无关）→ update B 与 insert C 均应失败并回滚。
	blockedParent := filepath.Join(base, "regular-blocker")
	if err := os.WriteFile(blockedParent, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regular blocker: %v", err)
	}
	origFilePath := st.filePath
	st.filePath = filepath.Join(blockedParent, "webservices_targets.json")

	if _, err := st.upsert("n1", protocol.WebSvcTargetConfig{
		ID: cfgB.ID, Kind: protocol.WebSvcKindNginx, Name: "目标B-改",
	}); err == nil {
		t.Fatal("expected update error when persist fails")
	}
	if _, err := st.upsert("n1", protocol.WebSvcTargetConfig{
		Kind: protocol.WebSvcKindMySQL, Name: "目标C", Enabled: true,
	}); err == nil {
		t.Fatal("expected insert error when persist fails")
	}

	// 恢复可写，断言内存未被污染：仅目标B 且名称未变。
	st.filePath = origFilePath
	list := st.listByNode("n1")
	if len(list) != 1 || list[0].ID != cfgB.ID || list[0].Name != "目标B" {
		t.Fatalf("memory polluted after persist failure: %+v", list)
	}

	// 阻断期间 delete：应失败且删除回滚（目标仍可见）。
	st.filePath = filepath.Join(blockedParent, "webservices_targets.json")
	if _, err := st.deleteTarget("n1", cfgB.ID); err == nil {
		t.Fatal("expected delete error when persist fails")
	}
	st.filePath = origFilePath
	if !st.hasTarget("n1", cfgB.ID) {
		t.Fatal("delete not rolled back: target disappeared from memory")
	}

	// 可写后删除成功，且落盘文件与内存一致（空状态）。
	if _, err := st.deleteTarget("n1", cfgB.ID); err != nil {
		t.Fatalf("delete after restore: %v", err)
	}
	if st.hasTarget("n1", cfgB.ID) {
		t.Fatal("target still in memory after successful delete")
	}
	rawDisk, err := os.ReadFile(filepath.Join(roDir, "webservices_targets.json"))
	if err != nil {
		t.Fatalf("read persisted file: %v", err)
	}
	var diskMap map[string][]protocol.WebSvcTargetConfig
	if err := json.Unmarshal(rawDisk, &diskMap); err != nil || len(diskMap) != 0 {
		t.Fatalf("expected empty persisted state after delete, got %s (err=%v)", string(rawDisk), err)
	}
}

// TestStoreUpsertRollbackKeepsCredentials 验证失败回滚不会破坏「留空不覆盖」的凭据保留：
// 更新失败后旧凭据完好（下一次成功更新仍保留旧 Password）。
func TestStoreUpsertRollbackKeepsCredentials(t *testing.T) {
	dir := t.TempDir()
	st := newWebservicesTargetStore(dir)
	cfg, err := st.upsert("n1", protocol.WebSvcTargetConfig{
		Kind: protocol.WebSvcKindMySQL, Name: "主库", Password: "pw-secret",
	})
	if err != nil {
		t.Fatalf("initial upsert: %v", err)
	}

	// 制造落盘失败：把持久化文件替换为不可覆盖的同名目录（uid 无关，root 容器下也必然 rename 失败）。
	targetPath := filepath.Join(dir, "webservices_targets.json")
	if err := os.Remove(targetPath); err != nil {
		t.Fatalf("remove persisted file: %v", err)
	}
	if err := os.MkdirAll(targetPath, 0o700); err != nil {
		t.Fatalf("mkdir target blocker: %v", err)
	}
	if _, err := st.upsert("n1", protocol.WebSvcTargetConfig{
		ID: cfg.ID, Kind: protocol.WebSvcKindMySQL, Name: "主库-改",
	}); err == nil {
		t.Fatal("expected persist failure when rename target path is a directory")
	}

	// 回滚后内存仍为旧数据（名称未变），且旧密码完好。
	list := st.listByNode("n1")
	if len(list) != 1 || list[0].Name != "主库" || list[0].Password != "pw-secret" {
		t.Fatalf("rollback lost prior state: %+v", list)
	}
}

// TestDecodePerfSnapshotFormsInternal 直接验证 decodePerfSnapshot：
// {"snapshot": {...} 包装} 与直接快照两种形态均正确解析；无效数据返回 nil。
func TestDecodePerfSnapshotFormsInternal(t *testing.T) {
	snapshot := protocol.PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   1234567890,
		AggregateCPU:      &protocol.CoreCPUStat{CoreID: "cpu", IdlePct: 90.0},
	}
	b, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	// 形态 1：{"snapshot": {...} 包装}。
	var wrapped map[string]any
	if err := json.Unmarshal(b, &wrapped); err != nil {
		t.Fatalf("marshal wrapper: %v", err)
	}
	wrappedWithKey := map[string]any{"snapshot": wrapped}
	got := decodePerfSnapshot(wrappedWithKey)
	if got == nil || got.CollectedAtUnix != 1234567890 || !got.PlatformSupported {
		t.Fatalf("wrapped form not decoded: %+v", got)
	}

	// 形态 2：直接快照结构。
	var direct map[string]any
	if err := json.Unmarshal(b, &direct); err != nil {
		t.Fatalf("marshal direct: %v", err)
	}
	got = decodePerfSnapshot(direct)
	if got == nil || got.CollectedAtUnix != 1234567890 || !got.PlatformSupported {
		t.Fatalf("direct form not decoded: %+v", got)
	}

	// 无效数据：nil、无关字段、零值快照均返回 nil。
	if decodePerfSnapshot(nil) != nil {
		t.Fatal("nil data must yield nil")
	}
	if decodePerfSnapshot(map[string]any{"garbage": "nonsense"}) != nil {
		t.Fatal("garbage data must yield nil")
	}
	if decodePerfSnapshot(map[string]any{"snapshot": "not-an-object"}) != nil {
		t.Fatal("non-object snapshot must yield nil")
	}
}

// TestPerfAnalysisRefreshTTLIsInjectable 验证 TTL 注入机制：Server.perfCacheTTL
// 初始化为 perfAnalysisRefreshTTL，且可通过 SetPerfCacheTTLForTest 缩短。
func TestPerfAnalysisRefreshTTLIsInjectable(t *testing.T) {
	store, err := NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, nil)
	defer hub.CloseAll()
	srv := NewServerWithExecutor(Config{}, store, hub, nil, nil)
	srv.perfMu.Lock()
	if srv.perfCacheTTL != perfAnalysisRefreshTTL {
		t.Fatalf("expected default TTL %v, got %v", perfAnalysisRefreshTTL, srv.perfCacheTTL)
	}
	srv.perfMu.Unlock()
	srv.SetPerfCacheTTLForTest(5 * time.Millisecond)
	srv.perfMu.Lock()
	got := srv.perfCacheTTL
	srv.perfMu.Unlock()
	if got != 5*time.Millisecond {
		t.Fatalf("expected injected TTL 5ms, got %v", got)
	}
}
