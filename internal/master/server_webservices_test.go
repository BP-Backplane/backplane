package master_test

// Web 服务目标持久化路由与 perf-analysis 聚合路由的集成测试：
// 通过 NewServerWithExecutor 注入假 executor，验证 CRUD/持久化/凭据脱敏/
// 指标采集降级与真实规则引擎诊断输出，全程断言绝不泄露明文凭据。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// wsFakeExecutor 按 action 返回可编程响应，并记录每次下发的 action/params 供断言。
type wsFakeExecutor struct {
	mu       sync.Mutex
	calls    []wsFakeCall
	respond  map[string]*protocol.CommandResponse // action -> 响应
	execErrs map[string]error                     // action -> 传输层错误
}

type wsFakeCall struct {
	NodeID string
	Action string
	Params map[string]any
}

func newWSFakeExecutor() *wsFakeExecutor {
	return &wsFakeExecutor{
		respond:  make(map[string]*protocol.CommandResponse),
		execErrs: make(map[string]error),
	}
}

func (f *wsFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, wsFakeCall{NodeID: nodeID, Action: req.Action, Params: req.Params})
	if err, ok := f.execErrs[req.Action]; ok && err != nil {
		return nil, err
	}
	if resp, ok := f.respond[req.Action]; ok && resp != nil {
		cp := *resp
		return &cp, nil
	}
	return &protocol.CommandResponse{OK: false, Error: "节点不支持该动作"}, nil
}

func (f *wsFakeExecutor) HasSession(nodeID string) bool { return true }
func (f *wsFakeExecutor) ActiveCount() int              { return 1 }

func (f *wsFakeExecutor) callsFor(action string) []wsFakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []wsFakeCall
	for _, c := range f.calls {
		if c.Action == action {
			out = append(out, c)
		}
	}
	return out
}

// wsTestEnv 组装带数据目录（验证持久化）与在线节点 n1 的测试 Master。
type wsTestEnv struct {
	ts   *httptest.Server
	store *master.FileStore
	exec *wsFakeExecutor
}

func newWSTestEnv(t *testing.T, dataDir string) *wsTestEnv {
	t.Helper()
	store, err := master.NewFileStore(dataDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	fake := newWSFakeExecutor()
	srv := master.NewServerWithExecutor(master.Config{DataDir: dataDir}, store, hub, fake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &wsTestEnv{ts: ts, store: store, exec: fake}
}

func (e *wsTestEnv) doJSON(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func wsDecodeError(t *testing.T, raw []byte) string {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode error body %q: %v", string(raw), err)
	}
	msg, _ := out["error"].(string)
	return msg
}

const (
	testSecretPassword = "s3cr3t-pass-never-echo"
	testSecretAPIKey   = "sk-secret-apikey-never-echo"
)

// TestWebSvcTargetCRUDAndRedaction 覆盖增删改查、留空不覆盖凭据、
// 持久化文件存在且重启（新建 Server）后目标保留，以及响应绝不泄露明文凭据。
func TestWebSvcTargetCRUDAndRedaction(t *testing.T) {
	dir := t.TempDir()
	env := newWSTestEnv(t, dir)

	// PUT 新建：nginx 目标 + 密码 + APIKey。
	putBody := protocol.WebSvcTargetConfig{
		Kind:        protocol.WebSvcKindNginx,
		Name:        "生产 nginx",
		StatusURL:   "http://127.0.0.1:8081/stub_status",
		Username:    "monitor",
		Password:    testSecretPassword,
		APIKey:     testSecretAPIKey,
		Host:        "10.0.0.11",
		Port:        80,
		Enabled:     true,
	}
	resp, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", putBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, string(raw))
	}
	var upsertOut struct {
		OK     bool                    `json:"ok"`
		Target protocol.WebSvcTargetView `json:"target"`
	}
	if err := json.Unmarshal(raw, &upsertOut); err != nil {
		t.Fatalf("decode upsert response: %v", err)
	}
	if !upsertOut.OK || upsertOut.Target.ID == "" {
		t.Fatalf("expected ok=true and generated id, got %+v", upsertOut)
	}
	if !upsertOut.Target.HasPassword {
		t.Fatalf("expected has_password=true when password/api_key provided")
	}
	// 红线：任何响应 JSON 中不得出现明文密码或 APIKey。
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) {
		t.Fatalf("credential leaked in response: %s", string(raw))
	}
	targetID := upsertOut.Target.ID

	// 校验失败路径：非法 Kind / 空 Name → 400。
	resp, raw = env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets",
		protocol.WebSvcTargetConfig{Kind: "haproxy", Name: "x"})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(wsDecodeError(t, raw), "目标类型无效") {
		t.Fatalf("expected 400 on invalid kind, got %d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets",
		protocol.WebSvcTargetConfig{Kind: protocol.WebSvcKindNginx, Name: "  "})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty name, got %d body=%s", resp.StatusCode, string(raw))
	}
	// 未知节点 → 404。
	resp, _ = env.doJSON(t, http.MethodPut, "/api/v1/nodes/n404/webservices-targets", putBody)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown node, got %d", resp.StatusCode)
	}

	// PUT 更新：Password/APIKey 留空必须保留已存值（has_password 仍为 true）。
	updateBody := putBody
	updateBody.ID = targetID
	updateBody.Password = ""
	updateBody.APIKey = ""
	updateBody.Name = "生产 nginx（已更新）"
	resp, raw = env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", updateBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on update, got %d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) {
		t.Fatalf("credential leaked in update response: %s", string(raw))
	}
	var updOut struct {
		Target protocol.WebSvcTargetView `json:"target"`
	}
	if err := json.Unmarshal(raw, &updOut); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	if !updOut.Target.HasPassword || updOut.Target.Name != "生产 nginx（已更新）" || updOut.Target.ID != targetID {
		t.Fatalf("expected credentials kept and name updated, got %+v", updOut.Target)
	}

	// GET 列表：含目标、脱敏（has_password=true 且 api_key 为空）且绝不泄露明文。
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-targets", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on list, got %d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) ||
		strings.Contains(string(raw), `"password"`) {
		t.Fatalf("credential leaked in list response: %s", string(raw))
	}
	var listOut struct {
		Targets []protocol.WebSvcTargetView `json:"targets"`
	}
	if err := json.Unmarshal(raw, &listOut); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listOut.Targets) != 1 || listOut.Targets[0].ID != targetID ||
		!listOut.Targets[0].HasPassword || listOut.Targets[0].APIKey != "" {
		t.Fatalf("unexpected list output: %+v", listOut.Targets)
	}

	// 持久化文件存在且权限 0600；新建 Server（模拟重启）后目标仍在（凭据也保留）。
	persistPath := dir + "/webservices_targets.json"
	info, err := os.Stat(persistPath)
	if err != nil {
		t.Fatalf("persisted file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 persisted file, got %o", perm)
	}

	store2 := mustReloadStore(t, dir)
	hub2 := master.NewHub(store2, log.New(io.Discard, "", 0))
	t.Cleanup(hub2.CloseAll)
	srv2 := master.NewServerWithExecutor(master.Config{DataDir: dir}, store2, hub2, newWSFakeExecutor(), log.New(io.Discard, "", 0))
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	resp2, err2 := http.Get(ts2.URL + "/api/v1/nodes/n1/webservices-targets")
	if err2 != nil {
		t.Fatalf("GET after restart: %v", err2)
	}
	defer resp2.Body.Close()
	raw2, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after restart, got %d body=%s", resp2.StatusCode, string(raw2))
	}
	if strings.Contains(string(raw2), testSecretPassword) || strings.Contains(string(raw2), testSecretAPIKey) {
		t.Fatalf("credential leaked after restart: %s", string(raw2))
	}
	var restartedOut struct {
		Targets []protocol.WebSvcTargetView `json:"targets"`
	}
	if err := json.Unmarshal(raw2, &restartedOut); err != nil {
		t.Fatalf("decode restarted list: %v", err)
	}
	if len(restartedOut.Targets) != 1 || restartedOut.Targets[0].ID != targetID || !restartedOut.Targets[0].HasPassword {
		t.Fatalf("targets did not survive restart: %+v", restartedOut.Targets)
	}

	// DELETE：成功 200 后列表为空，重复删除 404。
	resp, raw = env.doJSON(t, http.MethodDelete, "/api/v1/nodes/n1/webservices-targets/"+targetID, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"ok":true`) && !strings.Contains(string(raw), `"ok": true`) {
		t.Fatalf("expected ok delete, got %d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = env.doJSON(t, http.MethodDelete, "/api/v1/nodes/n1/webservices-targets/"+targetID, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on duplicate delete, got %d body=%s", resp.StatusCode, string(raw))
	}
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-targets", nil)
	if err := json.Unmarshal(raw, &listOut); err != nil || len(listOut.Targets) != 0 {
		t.Fatalf("expected empty list after delete: err=%v out=%+v", err, listOut)
	}

	// 未知节点的 GET/DELETE 404。
	resp, _ = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n404/webservices-targets", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown node list, got %d", resp.StatusCode)
	}
	resp, _ = env.doJSON(t, http.MethodDelete, "/api/v1/nodes/n404/webservices-targets/xyz", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown node delete, got %d", resp.StatusCode)
	}
}

// TestWebSvcMetricsCredentialInjectionAndRedaction 验证 webservices-metrics：
// 凭据注入到 ActionWebSvcMetrics 的 targets 参数、HasCredentials 回填、
// 响应脱敏、节点离线 503、单侧失败降级。
func TestWebSvcMetricsCredentialInjectionAndRedaction(t *testing.T) {
	dir := t.TempDir()
	env := newWSTestEnv(t, dir)

	// 配置一个已启用 mysql 目标（含真实凭据）。
	_, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", protocol.WebSvcTargetConfig{
		Kind:     protocol.WebSvcKindMySQL,
		Name:     "主库",
		Host:     "127.0.0.1",
		Port:     3306,
		Username: "readonly",
		Password: testSecretPassword,
		APIKey:   testSecretAPIKey,
		Enabled:  true,
	})
	if !strings.Contains(string(raw), `"ok":true`) && !strings.Contains(string(raw), `"ok": true`) {
		t.Fatalf("expected target saved, got %s", string(raw))
	}

	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionWebSvcDiscover] = &protocol.CommandResponse{
		OK: true,
		Data: map[string]any{"discoveries": []protocol.WebSvcDiscovery{
			{ID: "d1", Kind: protocol.WebSvcKindMySQL, Name: "mysql", ListenPorts: []int{3306}},
			{ID: "d2", Kind: protocol.WebSvcKindNginx, Name: "nginx"},
		}},
	}
	env.exec.respond[protocol.ActionWebSvcMetrics] = &protocol.CommandResponse{
		OK: true,
		Data: map[string]any{"metrics": []protocol.WebSvcMetric{
			{ID: "d1", Kind: protocol.WebSvcKindMySQL, Name: "mysql", Status: "healthy", StatusSource: "mysqladmin"},
		}},
	}
	env.exec.mu.Unlock()

	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-metrics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, string(raw))
	}
	// 红线：响应与日志中不得出现明文凭据。
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) {
		t.Fatalf("credential leaked in metrics response: %s", string(raw))
	}
	var payload webSvcMetricsResp
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode metrics payload: %v", err)
	}
	if len(payload.Discoveries) != 2 || len(payload.Metrics) != 1 || payload.CollectedAtUnix <= 0 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	// HasCredentials 按目标配置回填：mysql 目标命中 → d1=true；nginx 无配置 → d2=false。
	byID := map[string]protocol.WebSvcDiscovery{}
	for _, d := range payload.Discoveries {
		byID[d.ID] = d
	}
	if !byID["d1"].HasCredentials || byID["d2"].HasCredentials {
		t.Fatalf("expected HasCredentials only for mysql discovery: %+v", payload.Discoveries)
	}

	// 凭据注入断言：ActionWebSvcMetrics 的 targets 参数必须携带真实 Password/APIKey。
	metricCalls := env.exec.callsFor(protocol.ActionWebSvcMetrics)
	if len(metricCalls) == 0 {
		t.Fatal("expected ActionWebSvcMetrics to be dispatched")
	}
	lastCall := metricCalls[len(metricCalls)-1]
	targetsRaw, ok := lastCall.Params["targets"]
	if !ok {
		t.Fatalf("expected targets param, got %+v", lastCall.Params)
	}
	tb, _ := json.Marshal(targetsRaw)
	var targets []protocol.WebSvcTargetConfig
	if err := json.Unmarshal(tb, &targets); err != nil || len(targets) != 1 {
		t.Fatalf("expected 1 enabled target injected, got %s (err=%v)", string(tb), err)
	}
	if targets[0].Password != testSecretPassword || targets[0].APIKey != testSecretAPIKey {
		t.Fatalf("expected real credentials injected into targets param")
	}
	// discover 动作不应携带凭据。
	discCalls := env.exec.callsFor(protocol.ActionWebSvcDiscover)
	if len(discCalls) > 0 && discCalls[0].Params != nil {
		if len(discCalls[0].Params) > 0 {
			t.Fatalf("discover action should not carry params: %+v", discCalls[0].Params)
		}
	}

	// 指标侧失败、发现侧成功 → 200 降级（metrics 为空数组，绝不捏造）。
	env.exec.mu.Lock()
	delete(env.exec.respond, protocol.ActionWebSvcMetrics)
	env.exec.mu.Unlock()
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-metrics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with degraded metrics, got %d body=%s", resp.StatusCode, string(raw))
	}
	var degraded webSvcMetricsResp
	if err := json.Unmarshal(raw, &degraded); err != nil || len(degraded.Metrics) != 0 || len(degraded.Discoveries) != 2 {
		t.Fatalf("expected 2 discoveries and empty metrics on degraded collection: err=%v out=%+v", err, degraded)
	}

	// 双侧失败 → 502 清晰中文错误。
	env.exec.mu.Lock()
	delete(env.exec.respond, protocol.ActionWebSvcDiscover)
	env.exec.mu.Unlock()
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-metrics", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when both actions fail, got %d body=%s", resp.StatusCode, string(raw))
	}

	// 离线节点 → 503。
	offlineEnv := newWSTestEnv(t, "")
	if err := offlineEnv.store.SaveNode(&master.NodeRecord{
		ID:     "n2",
		Status: graph.StatusOffline,
	}); err != nil {
		t.Fatalf("SaveNode n2: %v", err)
	}
	resp, raw = offlineEnv.doJSON(t, http.MethodGet, "/api/v1/nodes/n2/webservices-metrics", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on offline node, got %d body=%s", resp.StatusCode, string(raw))
	}
	resp, _ = offlineEnv.doJSON(t, http.MethodGet, "/api/v1/nodes/n404/webservices-metrics", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown node, got %d", resp.StatusCode)
	}
}

// webSvcMetricsResp 镜像 GET /webservices-metrics 响应结构。
type webSvcMetricsResp struct {
	Discoveries     []protocol.WebSvcDiscovery `json:"discoveries"`
	Metrics         []protocol.WebSvcMetric    `json:"metrics"`
	CollectedAtUnix int64                     `json:"collected_at_unix"`
}

// perfSnapshotFixture 构造一个平台支持且「高 iowait + 磁盘吃满」的真实结构快照。
func perfSnapshotFixture(collectedAt int64) protocol.PerfSnapshot {
	return protocol.PerfSnapshot{
		PlatformSupported: true,
		CollectedAtUnix:   collectedAt,
		AggregateCPU: &protocol.CoreCPUStat{
			CoreID: "cpu", UserPct: 5.0, SystemPct: 10.0, IdlePct: 60.0, IowaitPct: 25.0, BusyPct: 15.0,
			Anomalies: []string{"high_iowait"},
		},
		PSI: protocol.PSIStats{
			Available: true,
			IOFull:    &protocol.PSIMetric{Avg10: 15.0},
		},
		Disks: []protocol.DiskPerfStat{
			{
				Name: "sda", Kind: "disk", SizeBytes: 100 << 30,
				ReadBps: 20 << 20, WriteBps: 10 << 20,
				InFlight: 40, UtilPct: 98.0, AwaitMs: 60.0,
				SaturationLevel: "critical",
			},
		},
	}
}

// TestPerfAnalysisCollectCacheAndRefresh 覆盖首次采集、缓存命中、?refresh=1 强刷、
// 真实 DiagnosePerformance findings 输出、Web 服务指标失败降级 Warning，以及离线 503。
func TestPerfAnalysisCollectCacheAndRefresh(t *testing.T) {
	env := newWSTestEnv(t, "")
	snapshot := perfSnapshotFixture(time.Now().Unix())
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot fixture: %v", err)
	}
	var snapshotAny any
	if err := json.Unmarshal(snapshotJSON, &snapshotAny); err != nil {
		t.Fatalf("roundtrip snapshot: %v", err)
	}

	env.exec.mu.Lock()
	// Agent 返回 Data 直接为快照结构（无 snapshot 包装 key）。
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	// Web 服务指标失败 → 应记 Warning 且不阻断。
	env.exec.execErrs[protocol.ActionWebSvcMetrics] = io.ErrClosedPipe
	env.exec.mu.Unlock()

	// 首次采集：200 + 真实 findings（磁盘 critical）+ 降级 Warning。
	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on first collect, got %d body=%s", resp.StatusCode, string(raw))
	}
	var report protocol.PerfAnalysisReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.NodeID != "n1" || report.Snapshot == nil || !report.PlatformSupported {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.OverallSeverity != "critical" {
		t.Fatalf("expected critical overall severity (disk critical), got %q findings=%+v", report.OverallSeverity, report.Findings)
	}
	foundDisk := false
	for _, f := range report.Findings {
		if strings.HasPrefix(f.ID, "io_disk_critical") {
			foundDisk = true
			if len(f.Evidence) == 0 || len(f.Suggestions) == 0 {
				t.Fatalf("disk finding must carry evidence and suggestions: %+v", f)
			}
		}
	}
	if !foundDisk {
		t.Fatalf("expected io_disk_critical* finding, got %+v", report.Findings)
	}
	hasWsWarning := false
	for _, wn := range report.Warnings {
		if strings.Contains(wn, "Web 服务指标采集失败") && strings.Contains(wn, "降级") {
			hasWsWarning = true
		}
	}
	if !hasWsWarning {
		t.Fatalf("expected graceful-degradation warning for webservices failure, got %+v", report.Warnings)
	}

	// 缓存命中：refresh=1 之前再请求，executor 不应新增 perf_deep_snapshot 调用。
	snapshotCallsBefore := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot))
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on cached hit, got %d", resp.StatusCode)
	}
	if len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)) != snapshotCallsBefore {
		t.Fatal("cached hit must not re-dispatch perf_deep_snapshot")
	}

	// ?refresh=1 强刷：executor 再次收到调用（新 AnalyzedAtUnix 或至少新增调用）。
	time.Sleep(1100 * time.Millisecond)
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis?refresh=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on refresh, got %d body=%s", resp.StatusCode, string(raw))
	}
	if len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)) != snapshotCallsBefore+1 {
		t.Fatalf("refresh=1 must re-dispatch snapshot, calls=%d", len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)))
	}

	// 快照动作失败 + 无缓存 → 502 清晰错误；成功后缓存又生效。
	env2 := newWSTestEnv(t, "")
	env2.exec.execErrs[protocol.ActionPerfDeepSnapshot] = io.ErrClosedPipe
	resp, raw = env2.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 when snapshot fails, got %d body=%s", resp.StatusCode, string(raw))
	}

	// 离线节点且无缓存 → 503；未知节点 → 404。
	resp, raw = env2.doJSON(t, http.MethodGet, "/api/v1/nodes/n404/perf-analysis", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown node, got %d", resp.StatusCode)
	}
}

// TestPerfAnalysisOfflineNoCache 单独覆盖离线节点无缓存的 503 路径。
func TestPerfAnalysisOfflineNoCache(t *testing.T) {
	env := newWSTestEnv(t, "")
	if err := env.store.SaveNode(&master.NodeRecord{
		ID:     "n3",
		Status: graph.StatusOffline,
	}); err != nil {
		t.Fatalf("SaveNode n3: %v", err)
	}
	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n3/perf-analysis", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on offline node without cache, got %d body=%s", resp.StatusCode, string(raw))
	}
}

func mustReloadStore(t *testing.T, dir string) *master.FileStore {
	t.Helper()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	return store
}