package master_test

// Web 服务目标持久化路由与 perf-analysis 聚合路由的集成测试：
// 通过 NewServerWithExecutor 注入假 executor，验证 CRUD/持久化/凭据脱敏/
// 指标采集降级与真实规则引擎诊断输出，全程断言绝不泄露明文凭据。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	// snapEntered 非 nil 时，每次 perf_deep_snapshot 调用进入后先向该通道发送信号
	//（不阻塞、不持锁），供并发防重入测试确定性确认调用已发生。
	snapEntered chan<- struct{}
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
	if req.Action == protocol.ActionPerfDeepSnapshot && f.snapEntered != nil {
		ch := f.snapEntered
		f.mu.Unlock()
		ch <- struct{}{}
		f.mu.Lock()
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
	ts    *httptest.Server
	store *master.FileStore
	exec  *wsFakeExecutor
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
	resp, raw, err := e.do(method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, raw
}

// do 是 doJSON 的无 *testing.T 版本：供并发测试在 goroutine 中安全调用
// （goroutine 内调用 t.Cleanup/t.Fatalf 会引发竞态或死锁）。
func (e *wsTestEnv) do(method, path string, body any) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, reader)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw, nil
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
		Kind:      protocol.WebSvcKindNginx,
		Name:      "生产 nginx",
		StatusURL: "http://127.0.0.1:8081/stub_status",
		Username:  "monitor",
		Password:  testSecretPassword,
		APIKey:    testSecretAPIKey,
		Host:      "10.0.0.11",
		Port:      80,
		Enabled:   true,
	}
	resp, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", putBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, string(raw))
	}
	var upsertOut struct {
		OK     bool                      `json:"ok"`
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
	defer func() { _ = resp2.Body.Close() }()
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
	_, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-targets", nil)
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
	CollectedAtUnix int64                      `json:"collected_at_unix"`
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
	resp, _ = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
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
	resp, _ = env2.doJSON(t, http.MethodGet, "/api/v1/nodes/n404/perf-analysis", nil)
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

// ─────────────────────────── 评审返工新增测试 ───────────────────────────

// wsOfflineCapableExecutor 用于离线缓存保留测试：支持按节点切换 HasSession，
// 并直接以代码方式操作 Server 缓存（通过注入的回调），无需等待真实 TTL。
type wsOfflineCapableExecutor struct {
	wsFakeExecutor
	mu       sync.Mutex
	sessions map[string]bool
}

func newWSOfflineCapableExecutor() *wsOfflineCapableExecutor {
	return &wsOfflineCapableExecutor{
		wsFakeExecutor: *newWSFakeExecutor(),
		sessions:       map[string]bool{"n1": true},
	}
}

func (f *wsOfflineCapableExecutor) HasSession(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[nodeID]
}

// TestPerfAnalysisOfflineKeepsStaleCache 验证离线且旧缓存过期时：返回离线降级报告
// 但绝不覆盖已有缓存。通过 stub executor 可控会话开关 + 1ms 注入 TTL 使旧缓存
// 确定性过期。外部可观察断言：
//   - 离线请求返回 200，Warnings 含离线提示与「未覆盖已有诊断缓存」，且快照动作不重下发；
//   - 恢复在线（快照动作仍失败）后请求 → 502 而非任何离线降级报告——若离线降级
//     报告（Snapshot==nil）曾覆写 perfCache，TTL 内的该请求会命中脏缓存并返回 200。
func TestPerfAnalysisOfflineKeepsStaleCache(t *testing.T) {
	exec := newWSOfflineCapableExecutor()
	store, err := master.NewFileStore("")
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
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, exec, log.New(io.Discard, "", 0))
	srv.SetPerfCacheTTLForTest(time.Hour) // 先注入长 TTL 保证在线采集缓存不过期
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 重置 n1 心跳时间：SaveNode 不刷新 LastSeen，否则后台 reaper 可能提前把 n1 判为离线。
	if err := store.SetNodeStatus("n1", graph.StatusOnline); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}

	// 在线时完成一次成功采集 → 建立含真实快照的缓存（长 TTL 内不会过期）。
	snapshot := perfSnapshotFixture(time.Now().Unix())
	snapshotJSON, _ := json.Marshal(snapshot)
	var snapshotAny any
	_ = json.Unmarshal(snapshotJSON, &snapshotAny)
	exec.mu.Lock()
	exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	exec.mu.Unlock()
	resp, raw := httpGet(t, ts.URL+"/api/v1/nodes/n1/perf-analysis")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on initial collect, got %d body=%s", resp.StatusCode, string(raw))
	}

	// 注入极短 TTL 使旧缓存确定性过期，再切为离线（快照动作保持成功以备对照）。
	srv.SetPerfCacheTTLForTest(1 * time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	exec.mu.Lock()
	exec.sessions["n1"] = false
	exec.mu.Unlock()
	snapCallsBefore := len(exec.callsFor(protocol.ActionPerfDeepSnapshot))
	resp, raw = httpGet(t, ts.URL+"/api/v1/nodes/n1/perf-analysis")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 serving offline degraded report, got %d body=%s", resp.StatusCode, string(raw))
	}
	var rep protocol.PerfAnalysisReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("decode offline report: %v raw=%s", err, string(raw))
	}
	if rep.Snapshot != nil {
		t.Fatalf("offline degraded report must not carry a fresh snapshot: %+v", rep.Snapshot)
	}
	hasOfflineWarn := false
	for _, wn := range rep.Warnings {
		if strings.Contains(wn, "离线") && strings.Contains(wn, "未覆盖已有诊断缓存") {
			hasOfflineWarn = true
		}
	}
	if !hasOfflineWarn {
		t.Fatalf("expected offline no-overwrite warning, got %+v", rep.Warnings)
	}
	if n := len(exec.callsFor(protocol.ActionPerfDeepSnapshot)); n != snapCallsBefore {
		t.Fatalf("offline must not re-dispatch snapshot: before=%d after=%d", snapCallsBefore, n)
	}

	// 红线断言：恢复在线（快照动作仍失败、TTL 仍为 1ms）后请求 → 必须 502：
	// 旧缓存已过期不可命中，离线降级报告又绝不覆写缓存，故只能走重采失败路径。
	// 若离线降级报告曾写入 perfCache 且被当作有效缓存，或覆写逻辑误放行离线报告，
	// 此处将返回 200 —— 断言失败。
	exec.mu.Lock()
	exec.sessions["n1"] = true
	delete(exec.respond, protocol.ActionPerfDeepSnapshot) // 快照动作失败
	exec.mu.Unlock()
	resp, raw = httpGet(t, ts.URL+"/api/v1/nodes/n1/perf-analysis")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 proving perfCache was not polluted by offline degraded report, got %d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), "未覆盖已有诊断缓存") || strings.Contains(string(raw), "离线降级输出") {
		t.Fatalf("offline degraded report leaked into response path: %s", string(raw))
	}

	// 补充断言：恢复长 TTL + 快照动作成功后，请求直接命中旧缓存（不重下发）且
	// 返回含真实快照的旧报告、无任何离线提示——双重证明缓存内容从未被离线报告污染。
	exec.mu.Lock()
	exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	exec.mu.Unlock()
	srv.SetPerfCacheTTLForTest(time.Hour)
	snapCallsFinal := len(exec.callsFor(protocol.ActionPerfDeepSnapshot))
	resp, raw = httpGet(t, ts.URL+"/api/v1/nodes/n1/perf-analysis")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on final cached-hit check, got %d body=%s", resp.StatusCode, string(raw))
	}
	if err := json.Unmarshal(raw, &rep); err != nil || rep.Snapshot == nil || !rep.PlatformSupported {
		t.Fatalf("perfCache corrupted by offline degraded report: err=%v raw=%s", err, string(raw))
	}
	for _, wn := range rep.Warnings {
		if strings.Contains(wn, "未覆盖已有诊断缓存") || strings.Contains(wn, "离线降级输出") {
			t.Fatalf("offline degraded report polluted perfCache: %+v", rep.Warnings)
		}
	}
	if n := len(exec.callsFor(protocol.ActionPerfDeepSnapshot)); n != snapCallsFinal {
		t.Fatalf("final cached hit must not re-dispatch: before=%d after=%d", snapCallsFinal, n)
	}
}

// TestPerfAnalysisConcurrentDedup 验证并发防重入（handlePerfAnalysis 的 perfFlight 分支）：
// 首个请求进入 executor 快照采集（经 snapEntered 信号确认）后，并发发起后续同节点
// /perf-analysis 请求 → 断言 ActionPerfDeepSnapshot 累计派发恰好 1 次，
// 且全部请求返回 200 并拿到同一份报告（后到请求经 perfFlight.done 复用首个采集结果）。
func TestPerfAnalysisConcurrentDedup(t *testing.T) {
	env := newWSTestEnv(t, "")
	snapshot := perfSnapshotFixture(time.Now().Unix())
	snapshotJSON, _ := json.Marshal(snapshot)
	var snapshotAny any
	if err := json.Unmarshal(snapshotJSON, &snapshotAny); err != nil {
		t.Fatalf("roundtrip snapshot: %v", err)
	}

	// snapEntered 容量 1 且非阻塞发送：即使后续意外出现第 2 次快照调用也不会卡死，
	// 而是被下方的「恰好 1 次」断言捕获。
	entered := make(chan struct{}, 4)
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	env.exec.snapEntered = entered
	env.exec.mu.Unlock()

	const n = 3
	type reqResult struct {
		status int
		raw    []byte
	}
	results := make(chan reqResult, n)

	// 请求 1：独占首个采集（进入 executor 后向 entered 发信号并继续正常完成）。
	go func() {
		resp, raw, err := env.do(http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
		if err != nil {
			results <- reqResult{status: -1, raw: []byte(err.Error())}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		results <- reqResult{status: resp.StatusCode, raw: raw}
	}()

	// 确定性等待：首个快照调用已发生（perfFlight 已登记且采集进行中）。
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first perf-analysis request did not reach executor snapshot action")
	}

	// 请求 2..n：此刻首个采集仍在进行（快照动作未完成），后到请求必然走 in-flight 等待分支。
	for i := 1; i < n; i++ {
		go func() {
			resp, raw, err := env.do(http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
			if err != nil {
				results <- reqResult{status: -1, raw: []byte(err.Error())}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			results <- reqResult{status: resp.StatusCode, raw: raw}
		}()
		time.Sleep(120 * time.Millisecond) // 给每个后到请求进入 handler 并登记等待的时间
	}

	var reports []protocol.PerfAnalysisReport
	for i := 0; i < n; i++ {
		select {
		case res := <-results:
			if res.status != http.StatusOK {
				t.Fatalf("request %d: expected 200, got %d body=%s", i, res.status, string(res.raw))
			}
			var rep protocol.PerfAnalysisReport
			if err := json.Unmarshal(res.raw, &rep); err != nil || rep.Snapshot == nil || rep.NodeID != "n1" {
				t.Fatalf("request %d: decode report: err=%v rep=%+v", i, err, rep)
			}
			reports = append(reports, rep)
		case <-time.After(15 * time.Second):
			t.Fatalf("request %d timed out waiting for response", i)
		}
	}

	// 防重入核心断言：全部请求共享同一次采集，快照/指标动作累计派发恰好 1 次。
	if got := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)); got != 1 {
		t.Fatalf("expected exactly 1 perf_deep_snapshot dispatch under %d concurrent requests, got %d", n, got)
	}
	if got := len(env.exec.callsFor(protocol.ActionWebSvcMetrics)); got != 1 {
		t.Fatalf("expected exactly 1 webservices-metrics dispatch under concurrency, got %d", got)
	}
	// 所有请求拿到同一份报告（AnalyzedAtUnix 与诊断结果一致，即同一采集产物）。
	for i := 1; i < n; i++ {
		if reports[i].AnalyzedAtUnix != reports[0].AnalyzedAtUnix {
			t.Fatalf("request %d got a different report: analyzed_at %d vs %d", i, reports[i].AnalyzedAtUnix, reports[0].AnalyzedAtUnix)
		}
		if reports[i].OverallSeverity != reports[0].OverallSeverity || len(reports[i].Findings) != len(reports[0].Findings) {
			t.Fatalf("request %d got a different diagnosis result: %+v vs %+v", i, reports[i].Findings, reports[0].Findings)
		}
	}
}

// httpGet 发起 GET 并读取完整响应体（供直接使用 httptest.Server URL 的测试使用）。
func httpGet(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// TestPerfAnalysisTTLRecollectAfterInjection 验证 TTL 可注入：注入 1ms TTL 后
// 缓存过期不带 refresh 也自动触发重采；TTL 内缓存命中不重采。
func TestPerfAnalysisTTLRecollectAfterInjection(t *testing.T) {
	env := newWSTestEnv(t, "")
	snapshot := perfSnapshotFixture(time.Now().Unix())
	snapshotJSON, _ := json.Marshal(snapshot)
	var snapshotAny any
	_ = json.Unmarshal(snapshotJSON, &snapshotAny)
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	env.exec.mu.Unlock()

	// 通过 httptest + SetPerfCacheTTLForTest 注入极短 TTL（默认 60s 无法在测试中等待）。
	store, err := master.NewFileStore("")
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
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, env.exec, log.New(io.Discard, "", 0))
	srv.SetPerfCacheTTLForTest(1 * time.Millisecond)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	doReq := func(path string) (*http.Response, []byte) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	if resp, raw := doReq("/api/v1/nodes/n1/perf-analysis"); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on first collect, got %d body=%s", resp.StatusCode, string(raw))
	}
	time.Sleep(20 * time.Millisecond) // 注入的 1ms TTL 必然过期

	// TTL 过期后不带 refresh 也应自动重采。
	before := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot))
	if resp, raw := doReq("/api/v1/nodes/n1/perf-analysis"); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after TTL expiry, got %d body=%s", resp.StatusCode, string(raw))
	}
	if after := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)); after != before+1 {
		t.Fatalf("expected re-dispatch after TTL expiry: before=%d after=%d", before, after)
	}

	// TTL 内缓存命中不重采：先注入长 TTL 覆盖旧值，再强制重采写入新鲜缓存，
	// 随后在同一 TTL 内请求应直接命中缓存（不重下发）。
	srv.SetPerfCacheTTLForTest(time.Hour)
	before2 := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot))
	if resp, raw := doReq("/api/v1/nodes/n1/perf-analysis?refresh=1"); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on refresh to seed fresh cache, got %d body=%s", resp.StatusCode, string(raw))
	}
	seedCalls := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot))
	if seedCalls != before2+1 {
		t.Fatalf("refresh must re-dispatch to seed fresh cache: before=%d after=%d", before2, seedCalls)
	}
	if resp, raw := doReq("/api/v1/nodes/n1/perf-analysis"); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on cached hit, got %d body=%s", resp.StatusCode, string(raw))
	}
	if after2 := len(env.exec.callsFor(protocol.ActionPerfDeepSnapshot)); after2 != seedCalls {
		t.Fatalf("fresh cache must not re-dispatch: seeded=%d after=%d", seedCalls, after2)
	}
}

// TestWebSvcTargetBadInput 验证端口越界、非法 JSON body 与超大 body 的行为。
func TestWebSvcTargetBadInput(t *testing.T) {
	env := newWSTestEnv(t, "")

	// 端口越界 → 400。
	resp, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets",
		protocol.WebSvcTargetConfig{Kind: protocol.WebSvcKindNginx, Name: "x", Port: 70000})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on port 70000, got %d body=%s", resp.StatusCode, string(raw))
	}
	// 负端口用原始 JSON 直发（绕过 struct 的 omitempty 编码，确保 -1 真实到达服务端）。
	negReq, _ := http.NewRequest(http.MethodPut, env.ts.URL+"/api/v1/nodes/n1/webservices-targets",
		strings.NewReader(`{"kind":"nginx","name":"x","port":-1}`))
	negReq.Header.Set("Content-Type", "application/json")
	negResp, err := http.DefaultClient.Do(negReq)
	if err != nil {
		t.Fatalf("post negative port: %v", err)
	}
	defer func() { _ = negResp.Body.Close() }()
	if negResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on port -1, got %d", negResp.StatusCode)
	}

	// 非法 JSON body → 400。
	req, _ := http.NewRequest(http.MethodPut, env.ts.URL+"/api/v1/nodes/n1/webservices-targets", strings.NewReader("{not-json"))
	req.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post invalid json: %v", err)
	}
	defer func() { _ = badResp.Body.Close() }()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid json, got %d", badResp.StatusCode)
	}

	// 超大 body（>32KB 上限）：http.MaxBytesReader 产生 "request body too large" 错误，
	// 当前实现统一回 400（非 413），按实现实际行为断言。
	huge := `{"name":"` + strings.Repeat("x", 33*1024) + `"}`
	hugeReq, _ := http.NewRequest(http.MethodPut, env.ts.URL+"/api/v1/nodes/n1/webservices-targets", strings.NewReader(huge))
	hugeReq.Header.Set("Content-Type", "application/json")
	hugeResp, err := http.DefaultClient.Do(hugeReq)
	if err != nil {
		t.Fatalf("post huge body: %v", err)
	}
	defer func() { _ = hugeResp.Body.Close() }()
	hugeRaw, _ := io.ReadAll(hugeResp.Body)
	if hugeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on oversized body (MaxBytesReader semantics), got %d body=%s", hugeResp.StatusCode, string(hugeRaw))
	}
}

// TestWebSvcMetrics502CredentialRedaction 验证 502 错误体不含明文凭据：
// Agent 错误消息中嵌入已存假凭据，断言响应文本只有 ***。
func TestWebSvcMetrics502CredentialRedaction(t *testing.T) {
	env := newWSTestEnv(t, "")

	// 先配置含真实凭据的目标（password 与 apikey 均非空）。
	_, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", protocol.WebSvcTargetConfig{
		Kind:     protocol.WebSvcKindNginx,
		Name:     "红线目标",
		Username: "monitor",
		Password: testSecretPassword,
		APIKey:   testSecretAPIKey,
		Enabled:  true,
	})
	if !strings.Contains(string(raw), `"ok":true`) && !strings.Contains(string(raw), `"ok": true`) {
		t.Fatalf("expected target saved, got %s", string(raw))
	}

	// Agent 错误消息中嵌入明文凭据：双侧失败进入 502 回显路径。
	env.exec.mu.Lock()
	env.exec.execErrs[protocol.ActionWebSvcDiscover] = fmt.Errorf("agent dial failed: user=monitor password=%s key=%s", testSecretPassword, testSecretAPIKey)
	env.exec.execErrs[protocol.ActionWebSvcMetrics] = fmt.Errorf("metrics refused: token=%s", testSecretAPIKey)
	env.exec.mu.Unlock()
	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/webservices-metrics", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on both-action failure, got %d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) {
		t.Fatalf("credential leaked in 502 body: %s", string(raw))
	}
	if !strings.Contains(string(raw), "***") {
		t.Fatalf("expected redaction marker *** in 502 body: %s", string(raw))
	}
}

// TestPerfAnalysisWarningsCredentialRedaction 验证 perf-analysis 聚合报告中
// 嵌入明文凭据的 Agent 错误被脱敏为 *** 后才进入 Warnings。
func TestPerfAnalysisWarningsCredentialRedaction(t *testing.T) {
	env := newWSTestEnv(t, "")
	_, raw := env.doJSON(t, http.MethodPut, "/api/v1/nodes/n1/webservices-targets", protocol.WebSvcTargetConfig{
		Kind:     protocol.WebSvcKindMySQL,
		Name:     "红线库",
		Password: testSecretPassword,
		APIKey:   testSecretAPIKey,
		Enabled:  true,
	})
	if !strings.Contains(string(raw), `"ok":true`) && !strings.Contains(string(raw), `"ok": true`) {
		t.Fatalf("expected target saved, got %s", string(raw))
	}

	snapshot := perfSnapshotFixture(time.Now().Unix())
	snapshotJSON, _ := json.Marshal(snapshot)
	var snapshotAny any
	_ = json.Unmarshal(snapshotJSON, &snapshotAny)
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: snapshotAny.(map[string]any)}
	// Web 服务侧失败且错误消息嵌入明文凭据 → 应进入 report.Warnings 但已脱敏。
	env.exec.execErrs[protocol.ActionWebSvcMetrics] = fmt.Errorf("mysqladmin login failed: password=%s", testSecretPassword)
	env.exec.mu.Unlock()

	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with degraded warning, got %d body=%s", resp.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), testSecretPassword) || strings.Contains(string(raw), testSecretAPIKey) {
		t.Fatalf("credential leaked in perf-analysis warnings: %s", string(raw))
	}
	var rep protocol.PerfAnalysisReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	hasRedactedWsWarning := false
	for _, wn := range rep.Warnings {
		if strings.Contains(wn, "Web 服务指标采集失败") && strings.Contains(wn, "***") {
			hasRedactedWsWarning = true
		}
	}
	if !hasRedactedWsWarning {
		t.Fatalf("expected redacted *** webservices warning, got %+v", rep.Warnings)
	}
}

// TestDecodePerfSnapshotFormsExternal 通过可观察行为验证 decodePerfSnapshot 的两种解析形态：
// {"snapshot": {...} 包装} 与直接快照结构均正确解析（200 + 快照字段），无效数据按解析失败处理（502）。
func TestDecodePerfSnapshotFormsExternal(t *testing.T) {
	env := newWSTestEnv(t, "")
	snapshot := perfSnapshotFixture(1234567890)

	// 形态 1：{"snapshot": {...} 包装}。
	wrapped, err := json.Marshal(map[string]any{"snapshot": snapshot})
	if err != nil {
		t.Fatalf("marshal wrapped: %v", err)
	}
	var wrappedData map[string]any
	if err := json.Unmarshal(wrapped, &wrappedData); err != nil {
		t.Fatalf("unmarshal wrapped: %v", err)
	}
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: wrappedData}
	env.exec.mu.Unlock()
	resp, raw := env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on wrapped snapshot, got %d body=%s", resp.StatusCode, string(raw))
	}
	var rep protocol.PerfAnalysisReport
	if err := json.Unmarshal(raw, &rep); err != nil || rep.Snapshot == nil || rep.Snapshot.CollectedAtUnix != 1234567890 {
		t.Fatalf("wrapped snapshot not decoded: err=%v rep=%+v", err, rep)
	}

	// 形态 2：直接快照结构（无包装 key）→ ?refresh=1 强刷验证。
	directJSON, _ := json.Marshal(snapshot)
	var directData map[string]any
	_ = json.Unmarshal(directJSON, &directData)
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: directData}
	env.exec.mu.Unlock()
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis?refresh=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on direct snapshot, got %d body=%s", resp.StatusCode, string(raw))
	}
	if err := json.Unmarshal(raw, &rep); err != nil || rep.Snapshot == nil || rep.Snapshot.CollectedAtUnix != 1234567890 {
		t.Fatalf("direct snapshot not decoded: err=%v rep=%+v", err, rep)
	}

	// 无效数据 → decodePerfSnapshot 解析为 nil → 外部可观察行为为 502（绝不返回伪报告）。
	env.exec.mu.Lock()
	env.exec.respond[protocol.ActionPerfDeepSnapshot] = &protocol.CommandResponse{OK: true, Data: map[string]any{"garbage": "nonsense"}}
	env.exec.mu.Unlock()
	resp, raw = env.doJSON(t, http.MethodGet, "/api/v1/nodes/n1/perf-analysis?refresh=1", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on invalid snapshot data, got %d body=%s", resp.StatusCode, string(raw))
	}
}
