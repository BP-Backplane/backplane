package master

// S2 滚动窗口与持久化验收测试（ai_ipstats_window_test.go）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func newBareIPStatsServer(t *testing.T, dataDir string) *Server {
	t.Helper()
	store, err := NewFileStore(dataDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := NewServerWithExecutor(Config{DataDir: dataDir}, store, NewHub(store, nil), nil, nil)
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func ipStatsGET(t *testing.T, srv *Server, url string) protocol.AIIPStatsResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", url, rec.Code, rec.Body.String())
	}
	var out protocol.AIIPStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	return out
}

// TestAIIPStatsRollingWindows 验证 30m/1h/24h/7d/all 窗口按桶聚合、lifetime 保留。
func TestAIIPStatsRollingWindows(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)                       // 现在
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now.Add(-2*time.Hour))     // 2h 前
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now.Add(-3*24*time.Hour))  // 3d 前
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now.Add(-10*24*time.Hour)) // 10d 前（仅 lifetime）

	all := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1")
	if all.TotalReqs != 4 || len(all.Stats) != 1 || all.Stats[0].Requests != 4 {
		t.Fatalf("all window: %+v", all)
	}
	h1 := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&window=1h")
	if h1.TotalReqs != 1 || h1.Stats[0].Requests != 1 {
		t.Fatalf("1h window: %+v", h1)
	}
	h24 := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&window=24h")
	if h24.TotalReqs != 2 {
		t.Fatalf("24h window: %+v", h24)
	}
	d7 := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&window=7d")
	if d7.TotalReqs != 3 {
		t.Fatalf("7d window: %+v", d7)
	}
	m30 := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&window=30m")
	if m30.TotalReqs != 1 {
		t.Fatalf("30m window: %+v", m30)
	}
}

// TestAIIPStatsLegacyFileImport 验证旧版持久化文件导入：lifetime 保留、不伪造
// 分钟桶、窗口结果标记 partial。
func TestAIIPStatsLegacyFileImport(t *testing.T) {
	dir := t.TempDir()
	legacy := fmt.Sprintf(`{"services":{"n1|docker:vllm":{"10.0.0.1":{"requests":100,"last_seen_unix":%d}}}}`, time.Now().Unix())
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()

	res := st.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 100 || len(res.Rows) != 1 || res.Rows[0].Source != protocol.AIIPSourceProxy {
		t.Fatalf("legacy import lifetime: %+v", res)
	}
	win := st.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if win.TotalReqs != 0 || !win.Partial {
		t.Fatalf("legacy import window must be empty + partial: %+v", win)
	}
}

// TestAIIPStatsQueryValidation400 验证非法 window/source/group_by/limit/ip 返回 400。
func TestAIIPStatsQueryValidation400(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	for _, q := range []string{
		"window=5m", "source=foo", "group_by=foo", "limit=0", "limit=-1", "limit=10001", "limit=abc", "ip=999.1.1.1", "ip=not-an-ip",
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/ai/ip-stats?"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d body=%s", q, rec.Code, rec.Body.String())
		}
	}
	// 合法边界：limit=10000、ip=::1、window=all。
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/ai/ip-stats?limit=10000&ip=::1&window=all&group_by=ip_source&source=gateway", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid params: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAIIPStatsRestartPreservesCountsAndDedup 验证重启后累计量与去重状态均保留。
func TestAIIPStatsRestartPreservesCountsAndDedup(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	obs := []protocol.AIGatewayIPObservation{
		{RequestID: "r1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix()), Status: 200, PromptTokens: 10},
		{RequestID: "r2", ClientIP: "10.0.0.2", FinishedAtUnix: float64(now.Unix() - 1), Status: 500},
	}
	st1 := newAIIPStatsStore(dir)
	st1.record("n1|svc", "10.0.0.9", now)
	st1.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now)
	if err := st1.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	// 重复同一批观察：去重指纹从盘恢复，不得重计。
	st2.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{IPObservations: obs}, now.Add(time.Minute))
	res := st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	var gwReqs, proxyReqs uint64
	for _, row := range res.Rows {
		if row.Source == protocol.AIIPSourceGateway {
			gwReqs += row.Requests
		} else {
			proxyReqs += row.Requests
		}
	}
	if gwReqs != 2 || proxyReqs != 1 {
		t.Fatalf("after restart: gateway=%d proxy=%d rows=%+v", gwReqs, proxyReqs, res.Rows)
	}
}

// TestAIIPStatsFailedWriteRetried 验证原子写失败后 dirty 保留、下次落盘成功。
func TestAIIPStatsFailedWriteRetried(t *testing.T) {
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	// 在目标路径放置目录使 rename 失败（EISDIR）；必须在 record 触发异步落盘前创建。
	if err := os.MkdirAll(filepath.Join(dir, "ai-ip-stats.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	st.record("n1|svc", "10.0.0.1", time.Now())
	if err := st.Flush(); err == nil {
		t.Fatal("expected flush failure while path is a directory")
	}
	st.mu.Lock()
	dirty := st.dirty
	st.mu.Unlock()
	if !dirty {
		t.Fatal("failed write must keep dirty state")
	}
	if err := os.RemoveAll(filepath.Join(dir, "ai-ip-stats.json")); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ai-ip-stats.json")); err != nil {
		t.Fatalf("file missing after retry: %v", err)
	}
}

// TestAIIPStatsStartupReadFailurePreservesHistory 验收 R12-P1-01：启动加载既有
// ai-ip-stats.json 失败（读取错误 / JSON 解码错误；首次运行文件缺席不算）时，
// 周期 flush 与 Close 拒绝覆盖既有文件：内存中的空/部分状态不得原子替换历史
// 文档，原始盘上字节逐字节保留（诊断与恢复证据）。
func TestAIIPStatsStartupReadFailurePreservesHistory(t *testing.T) {
	// 情形 1：损坏 JSON 文档。
	dir1 := t.TempDir()
	path1 := filepath.Join(dir1, "ai-ip-stats.json")
	corrupt := []byte(`{"version":2,"series":[{"node_id":"n1","service_id":"svc"`)
	if err := os.WriteFile(path1, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	st1 := newAIIPStatsStore(dir1)
	st1.record("n1|svc", "10.0.0.1", time.Now())
	st1.persistLocked(true) // 周期 ticker flush 同款路径（强制异步落盘）。
	if err := st1.Flush(); err == nil {
		_ = st1.Close()
		t.Fatal("expected flush failure on corrupt startup document")
	}
	got1, err := os.ReadFile(path1)
	if err != nil {
		_ = st1.Close()
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(got1, corrupt) {
		_ = st1.Close()
		t.Fatalf("corrupt document must be preserved byte-for-byte: %q", got1)
	}
	_ = st1.Close() // Close 同样拒绝覆盖；报错属预期。
	got1, err = os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read back after close: %v", err)
	}
	if !bytes.Equal(got1, corrupt) {
		t.Fatalf("close must preserve corrupt document: %q", got1)
	}

	// 情形 2：确定性读取失败（文件路径为目录：ReadFile 返回 EISDIR，不依赖
	// 文件系统权限与 runner 特权；旧 chmod 000 方案在 root/特权 runner 下读取
	// 仍可能成功，失败不可确定复现）。原始字节置于目录内，验证加载失败后
	// flush 拒绝覆盖且字节逐字节保留。
	dir2 := t.TempDir()
	path2 := filepath.Join(dir2, "ai-ip-stats.json")
	orig := []byte(`{"version":2,"services":{"n1|svc":{"10.0.0.9":{"requests":7,"last_seen_unix":1}}}}`)
	if err := os.Mkdir(path2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path2, "payload.json"), orig, 0o600); err != nil {
		t.Fatal(err)
	}
	st2 := newAIIPStatsStore(dir2)
	st2.mu.Lock()
	lf := st2.loadFailed
	st2.mu.Unlock()
	if !lf {
		_ = st2.Close()
		t.Fatal("directory at file path must deterministically fail startup read")
	}
	st2.record("n1|svc", "10.0.0.8", time.Now())
	if err := st2.Flush(); err == nil {
		_ = st2.Close()
		t.Fatal("expected flush failure on unreadable startup document")
	}
	got2, err := os.ReadFile(filepath.Join(path2, "payload.json"))
	if err != nil {
		_ = st2.Close()
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(got2, orig) {
		_ = st2.Close()
		t.Fatalf("unreadable document must be preserved byte-for-byte: %q", got2)
	}
	_ = st2.Close()

	// 情形 3：首次运行文件缺席不是加载失败：空库正常落盘。
	dir3 := t.TempDir()
	st3 := newAIIPStatsStore(dir3)
	st3.record("n1|svc", "10.0.0.1", time.Now())
	if err := st3.Close(); err != nil {
		t.Fatalf("close first-run store: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir3, "ai-ip-stats.json")); err != nil {
		t.Fatalf("first-run store must persist: %v", err)
	}
}

// TestAIIPStatsStartupFailureCloseWithoutTraffic 验收 R13-P2-01：启动加载失败后
// 无任何流量（dirty 从未置位）时 Close/Flush 仍必须报告持久化拒绝（不能仅以
// dirty 判定成功），原始盘上字节逐字节保留；降级运行的查询完整性必须标 partial。
func TestAIIPStatsStartupFailureCloseWithoutTraffic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ai-ip-stats.json")
	corrupt := []byte(`{"version":2,"series":[{"node_id":"n1","service_id":"svc"`)
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	res := st.query(nil, aiIPQueryFilter{Window: "1h"}, 0)
	if !res.Partial {
		_ = st.Close()
		t.Fatal("degraded store (load failed) must report partial query completeness")
	}
	if err := st.Close(); err == nil {
		t.Fatal("Close without traffic must report persistence refusal on startup load failure")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Fatalf("corrupt document must be preserved byte-for-byte: %q", got)
	}
}

// TestAIIPStatsGracefulShutdownLowVolume 验证低流量单条记录在 Close 后落盘存活。
func TestAIIPStatsGracefulShutdownLowVolume(t *testing.T) {
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	st.record("n1|svc", "10.0.0.1", time.Now())
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	res := st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs != 1 {
		t.Fatalf("low-volume record lost across shutdown: %+v", res)
	}
}

// TestAIIPStatsConcurrentRecordQueryFlushClose 竞态验收：并发记录/查询/落盘/关闭。
func TestAIIPStatsConcurrentRecordQueryFlushClose(t *testing.T) {
	dir := t.TempDir()
	st := newAIIPStatsStore(dir)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				st.record(fmt.Sprintf("n%d|svc", i%3), fmt.Sprintf("10.0.%d.%d", i, j%251), time.Now())
				st.query(nil, aiIPQueryFilter{Window: "1h"}, 100)
				st.query(nil, aiIPQueryFilter{Window: "all", GroupBy: "ip_source"}, 0)
				if j%10 == 0 {
					st.persistLocked(true)
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = st.Flush()
		}
	}()
	wg.Wait()
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2 := newAIIPStatsStore(dir)
	defer func() { _ = st2.Close() }()
	res := st2.query(nil, aiIPQueryFilter{Window: "all"}, 0)
	if res.TotalReqs == 0 {
		t.Fatal("expected persisted counts after concurrent close")
	}
}

// TestAIIPStatsProxyDisabledGatewayStillAccessible 验证关闭代理后网关统计仍可查询。
func TestAIIPStatsProxyDisabledGatewayStillAccessible(t *testing.T) {
	dir := t.TempDir()
	srv := newBareIPStatsServer(t, dir)
	cur := srv.settingsStore.Get()
	cur.AI.ProxyEnabled = false
	saved, err := srv.settingsStore.Update(cur)
	if err != nil {
		t.Fatal(err)
	}
	srv.applySettingsToRuntime(saved)

	now := time.Now()
	srv.aiIPStats.ingestGatewayService("n1", "manual:gw1", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{
			{RequestID: "r1", ClientIP: "10.0.0.8", FinishedAtUnix: float64(now.Unix()), Status: 200},
		},
	}, now)

	res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=manual:gw1&source=gateway")
	if res.ProxyEnabled || res.ProxyBase != "" {
		t.Fatalf("proxy must stay disabled: %+v", res)
	}
	if res.TotalReqs != 1 || len(res.Stats) != 1 || res.Stats[0].Source != protocol.AIIPSourceGateway {
		t.Fatalf("gateway stats must remain accessible: %+v", res)
	}
}

// TestAIIPStatsNodeIDOnlyFilters 验证 node_id 缺省 service_id 时代理与网关序列
// 都按节点前缀过滤（S2 修复点）。
func TestAIIPStatsNodeIDOnlyFilters(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)
	srv.aiIPStats.record("n2|svc", "10.0.0.2", now)
	srv.aiIPStats.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{{RequestID: "g1", ClientIP: "10.0.0.3", FinishedAtUnix: float64(now.Unix())}},
	}, now)

	res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?node_id=n1")
	if res.TotalReqs != 2 { // 10.0.0.1 proxy + 10.0.0.3 gateway
		t.Fatalf("node_id=n1 must filter both sources: %+v", res)
	}
	for _, row := range res.Stats {
		if row.IP == "10.0.0.2" {
			t.Fatalf("node-b proxy row leaked: %+v", res)
		}
	}
}

// TestAIIPStatsExactIPBeyondTop20 验证精确 IP 查询能返回 Top 20 之外的地址。
func TestAIIPStatsExactIPBeyondTop20(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	for i := 0; i < 25; i++ {
		srv.aiIPStats.record("n1|svc", fmt.Sprintf("10.1.%d.1", i), now.Add(time.Duration(i)*time.Second))
	}
	// 10.1.24.1 请求量最高（最后记录），10.1.0.1 最低但仍在返回内；构造第 25 名：
	// 请求量均为 1，按 IP 排序 10.1.0.1 最前。精确查询最低量地址。
	res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&ip=10.1.13.7")
	if res.TotalIPs != 0 {
		t.Fatalf("unknown exact ip must return empty: %+v", res)
	}
	res = ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&limit=5")
	if len(res.Stats) != 5 || !res.Truncated {
		t.Fatalf("limit truncation: %+v", res)
	}
	res = ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&ip=10.1.13.1")
	if res.TotalIPs != 1 || res.Stats[0].IP != "10.1.13.1" {
		t.Fatalf("exact ip beyond displayed top: %+v", res)
	}
}

// TestAIIPStatsSourceIsolationAndDualRows 验证同址双来源分行（group_by=ip_source）
// 与合并行（group_by=ip，source 置空）。
func TestAIIPStatsSourceIsolationAndDualRows(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)
	srv.aiIPStats.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{
			{RequestID: "g1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix())},
			{RequestID: "g2", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix() - 1)},
		},
	}, now)

	combined := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1")
	if len(combined.Stats) != 1 || combined.Stats[0].Requests != 4 || combined.Stats[0].Source != "" {
		t.Fatalf("combined row: %+v", combined.Stats)
	}
	split := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&group_by=ip_source")
	if len(split.Stats) != 2 {
		t.Fatalf("expected 2 source rows: %+v", split.Stats)
	}
	bySource := map[string]uint64{}
	for _, row := range split.Stats {
		bySource[row.Source] = row.Requests
	}
	if bySource[protocol.AIIPSourceProxy] != 2 || bySource[protocol.AIIPSourceGateway] != 2 {
		t.Fatalf("source split: %+v", bySource)
	}
	gwOnly := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1&source=gateway")
	if gwOnly.TotalReqs != 2 || gwOnly.Stats[0].Source != protocol.AIIPSourceGateway {
		t.Fatalf("gateway filter: %+v", gwOnly)
	}
}

// TestAIIPStatsGroupByIPSourceMergesAcrossNodes 验证 P1-07：group_by=ip_source
// 的输出维度即 (ip, source)——跨节点/服务同 IP 同来源合并为一行，集群视图不再
// 出现不可区分的重复行（React 复合键 source:ip 唯一）。
func TestAIIPStatsGroupByIPSourceMergesAcrossNodes(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)
	srv.aiIPStats.record("n2|svc", "10.0.0.1", now)
	srv.aiIPStats.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{{RequestID: "g1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix())}},
	}, now)
	res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?group_by=ip_source")
	if len(res.Stats) != 2 {
		t.Fatalf("expected exactly one row per (ip, source): %+v", res.Stats)
	}
	bySource := map[string]uint64{}
	for _, row := range res.Stats {
		bySource[row.Source] = row.Requests
	}
	if bySource[protocol.AIIPSourceProxy] != 2 || bySource[protocol.AIIPSourceGateway] != 1 {
		t.Fatalf("merged totals: %+v", bySource)
	}
	if res.TotalIPs != 1 {
		t.Fatalf("total IPs: %+v", res)
	}
}

// TestAIIPStatsMixedSourceStable 验证 P1-07：合并行（group_by=ip）的混合来源
// 状态显式维护——含 proxy+gateway 的 IP 行来源恒为空，重复查询稳定（不受
// map 迭代顺序影响，后续序列不会重新指定来源）。
func TestAIIPStatsMixedSourceStable(t *testing.T) {
	srv := newBareIPStatsServer(t, t.TempDir())
	now := time.Now()
	srv.aiIPStats.record("n1|svc", "10.0.0.1", now)
	srv.aiIPStats.ingestGatewayService("n1", "svc", &protocol.AIGatewayMonitor{
		IPObservations: []protocol.AIGatewayIPObservation{{RequestID: "g1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix())}},
	}, now)
	for i := 0; i < 20; i++ {
		res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=svc&node_id=n1")
		if len(res.Stats) != 1 || res.Stats[0].Source != "" || res.Stats[0].Requests != 2 {
			t.Fatalf("mixed row must stay source-less (iteration %d): %+v", i, res.Stats)
		}
	}
}

// TestAIGatewayMonitorIngestionWiring 验证 AIMonitor.pollSingleNode 成功采集后
// 自动摄取网关归因（ai_monitor.go 接线）。
func TestAIGatewayMonitorIngestionWiring(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	exec := &proxyIPStatsExecutor{handlers: map[string]func(protocol.CommandRequest) (*protocol.CommandResponse, error){
		"n1": func(req protocol.CommandRequest) (*protocol.CommandResponse, error) {
			return &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
				CollectedAtUnix: now.Unix(),
				Services: []protocol.AIServiceRecord{{
					ID: "docker:vllm", Name: "vllm", Engine: "vllm-pjh", Role: "router",
					Source: "docker", Status: "healthy",
					Gateway: &protocol.AIGatewayMonitor{
						IPObservations: []protocol.AIGatewayIPObservation{
							{RequestID: "r1", ClientIP: "10.0.0.1", FinishedAtUnix: float64(now.Unix()), Status: 200},
						},
					},
				}},
			}}}, nil
		},
	}}
	srv := NewServerWithExecutor(Config{DataDir: dir}, store, NewHub(store, nil), exec, nil)
	t.Cleanup(func() { _ = srv.Close() })
	srv.AIMonitor().PollAll(context.Background())

	res := ipStatsGET(t, srv, "/api/v1/ai/ip-stats?service_id=docker:vllm&node_id=n1&source=gateway")
	if res.TotalReqs != 1 || res.Stats[0].IP != "10.0.0.1" {
		t.Fatalf("monitor ingestion wiring: %+v", res)
	}
}

// TestAIIPStatsLegacyServicesCanonicalIPMerge 验收 R22-P1-10：旧版 services
// 导入路径的规范化 IP 碰撞（展开/压缩 IPv6 同键）经合并累加保留双方 lifetime
// （7 + 11 = 18），不得直接赋值互相覆盖（Go map 迭代序不定，保留结果随机的
// 7 或 11）。
func TestAIIPStatsLegacyServicesCanonicalIPMerge(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Unix()
	legacy := fmt.Sprintf(`{"services":{"n1|svc":{"2001:0db8:0000:0000:0000:0000:0000:0001":{"requests":7,"last_seen_unix":%d},"2001:db8::1":{"requests":11,"last_seen_unix":%d}}}}`, now-100, now-90)
	if err := os.WriteFile(filepath.Join(dir, "ai-ip-stats.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st := newAIIPStatsStore(dir)
	defer func() { _ = st.Close() }()
	res := st.query(nil, aiIPQueryFilter{IP: "2001:db8::1", Window: "all"}, 0)
	if res.TotalReqs != 18 || len(res.Rows) != 1 {
		_ = st.Close()
		t.Fatalf("colliding legacy canonical IP forms must merge (18, not 7/11): %+v", res)
	}
	if res.Rows[0].Requests != 18 || res.Rows[0].Source != protocol.AIIPSourceProxy {
		_ = st.Close()
		t.Fatalf("merged legacy proxy row: %+v", res.Rows)
	}
}
