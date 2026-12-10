package master_test

// Web 服务全集群总览（GET /api/v1/webservices/overview）集成测试：
// 自建 4 节点环境（n1/n2 在线且有会话、n3 离线、n4 在线但采集失败且错误串
// 内嵌 n1 已配置目标的明文假凭据），覆盖 summary 计数、离线/出错节点互不阻塞、
// 凭据脱敏负断言（redactErr 验证）、并发扇出归属正确性、TTL 缓存与 refresh
// 穿透、并发 race 安全，以及空集群 Nodes/Services 非 null（绝不为 JSON null）。
//
// 本文件自建测试环境，不复用（也不修改）server_webservices_test.go。
// 注：总览路由 GET /api/v1/webservices/overview 现已由 Server.registerRoutes
// 默认挂载到主 mux（server.go），故本文件全部用例统一直接经 srv.Handler()
// 验证默认注册端到端生效；RegisterWebOverviewRoutes 导出方法保留仅为兼容
// 外部测试包自建专用 mux 的场景。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// wovFakeExecutor 按 (action,nodeID) 维护可编程响应/错误表；
// HasSession 按节点表返回。mu 保护全部读写，并发安全。
type wovFakeExecutor struct {
	mu      sync.Mutex
	byNode  map[string]*protocol.CommandResponse // "action:nodeID" -> 响应
	execErr map[string]error                     // "action:nodeID" -> 传输层错误
	sess    map[string]bool                      // nodeID -> 是否有会话
	calls   []wovFakeCall
}

type wovFakeCall struct {
	NodeID string
	Action string
	Params map[string]any
}

func newWOVExecutor() *wovFakeExecutor {
	return &wovFakeExecutor{
		byNode:  make(map[string]*protocol.CommandResponse),
		execErr: make(map[string]error),
		sess:    map[string]bool{},
	}
}

func wovKey(nodeID, action string) string { return nodeID + "|" + action }

func (f *wovFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, wovFakeCall{NodeID: nodeID, Action: req.Action, Params: req.Params})
	if err, ok := f.execErr[wovKey(nodeID, req.Action)]; ok && err != nil {
		return nil, err
	}
	if resp, ok := f.byNode[wovKey(nodeID, req.Action)]; ok && resp != nil {
		cp := *resp
		return &cp, nil
	}
	return &protocol.CommandResponse{OK: false, Error: "节点不支持该动作"}, nil
}

func (f *wovFakeExecutor) HasSession(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 仅登记了指标动作会话的节点视为在线（n3 离线/n4 无指标会话 → false）。
	return f.sess[wovKey(nodeID, protocol.ActionWebSvcMetrics)]
}

func (f *wovFakeExecutor) ActiveCount() int { return 1 }

// call action 的累计派发次数。
func (f *wovFakeExecutor) CallCount(action string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Action == action {
			n++
		}
	}
	return n
}

// CallsFor 返回指定 action 的全部派发记录副本。
func (f *wovFakeExecutor) CallsFor(action string) []wovFakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []wovFakeCall
	for _, c := range f.calls {
		if c.Action == action {
			out = append(out, c)
		}
	}
	return out
}

// 仅存在于本测试的假凭据哨兵值，
// 同时充当「响应负断言」与「redactErr 脱敏验证」的可观测标记。
const (
	wovSecretUsername = "wov-mon-user-never-echo"
	wovSecretPassword = "wov-pass-never-echo-9f3"
	wovSecretAPIKey   = "wov-apikey-never-echo-7c1"
)

// wovEnv 组装 4 节点测试环境。
type wovEnv struct {
	srv   *master.Server
	ts    *httptest.Server
	store *master.FileStore
	exec  *wovFakeExecutor
}

// newWOVEnv 构造环境：n1/n2 在线（fake executor 有会话且指标采集成功）、
// n3 离线、n4 在线有会话但指标动作注入错误。withSecretTarget 为 true
// 时通过 PUT /api/v1/nodes/n1|n4/webservices-targets 配置含 Password/APIKey/Username
// 的启用目标（n1/n4 凭据值相同），n4 错误串内嵌这些明文值使 redactErr 脱敏可被验证。
func newWOVEnv(t *testing.T, withSecretTarget bool) *wovEnv {
	t.Helper()
	store, err := master.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	nodes := []struct {
		id     string
		status graph.NodeStatus
		host   string
		sess   bool
	}{
		{"n1", graph.StatusOnline, "h1", true},
		{"n2", graph.StatusOnline, "h2", true},
		{"n3", graph.StatusOffline, "h3", false},
		// n4 在线且有会话，但指标动作被 execErr 表注入传输层错误（见 seedMetrics）：
		// 节点行应为 online + 非空（已脱敏）Error，且不阻塞其他节点。
		{"n4", graph.StatusOnline, "h4", true},
	}
	for _, n := range nodes {
		if err := store.SaveNode(&master.NodeRecord{
			ID:     n.id,
			Status: n.status,
			Host:   protocol.HostSummary{Hostname: n.host},
		}); err != nil {
			t.Fatalf("SaveNode %s: %v", n.id, err)
		}
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	fake := newWOVExecutor()
	// 会话按 (nodeID, action) 登记：n1/n2/n4 的指标动作有会话；
	// n3 离线（status 非 online）→ 总览不派发采集。n4 虽有会话但采集必然失败（execErr）。
	for _, n := range nodes {
		if !n.sess {
			continue
		}
		fake.mu.Lock()
		fake.sess[wovKey(n.id, protocol.ActionWebSvcMetrics)] = true
		fake.mu.Unlock()
	}
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
	// 不手动调用 RegisterWebOverviewRoutes、不建专用 mux：
	// 直接挂主 mux（srv.Handler()），验证默认注册端到端生效。
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	env := &wovEnv{srv: srv, ts: ts, store: store, exec: fake}
	env.seedMetrics(t, withSecretTarget)
	return env
}

// seedMetrics 按需给 n1/n2 注入各自不同的指标（归属断言），为 n4 注入错误。
func (e *wovEnv) seedMetrics(t *testing.T, withSecretTarget bool) {
	if withSecretTarget {
		// 给 n1 配置含 Password/APIKey 的启用目标：凭据值同时嵌入 n4 的错误串，
		// n1 的 targets 下发参数携带真实凭据（仅注入用），错误串中的明文凭据被 redactErr 替换。
		body, _ := json.Marshal(protocol.WebSvcTargetConfig{
			Kind:     protocol.WebSvcKindNginx,
			Name:     "总览红线目标",
			Username: wovSecretUsername,
			Password: wovSecretPassword,
			APIKey:   wovSecretAPIKey,
			Enabled:  true,
		})
		putReq, err := http.NewRequest(http.MethodPut, e.ts.URL+"/api/v1/nodes/n1/webservices-targets", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("build PUT n1 targets: %v", err)
		}
		putReq.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(putReq)
		if err != nil {
			t.Fatalf("PUT n1 targets: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT n1 targets: status=%d body=%s", resp.StatusCode, string(raw))
		}
		if strings.Contains(string(raw), wovSecretPassword) || strings.Contains(string(raw), wovSecretAPIKey) {
			t.Fatalf("credential leaked in PUT n1 response: %s", string(raw))
		}
		// n4 同样配置相同凭据值的启用目标：使 n4 错误串中的明文凭据可被
		// redactErr（按 n4 已存凭据）替换为 ***，脱敏行为可被直接验证。
		body4, _ := json.Marshal(protocol.WebSvcTargetConfig{
			Kind:     protocol.WebSvcKindMySQL,
			Name:     "n4 脱敏依据目标",
			Username: wovSecretUsername,
			Password: wovSecretPassword,
			APIKey:   wovSecretAPIKey,
			Enabled:  true,
		})
		putReq4, err := http.NewRequest(http.MethodPut, e.ts.URL+"/api/v1/nodes/n4/webservices-targets", bytes.NewReader(body4))
		if err != nil {
			t.Fatalf("build PUT n4 targets: %v", err)
		}
		putReq4.Header.Set("Content-Type", "application/json")
		resp4, err := http.DefaultClient.Do(putReq4)
		if err != nil {
			t.Fatalf("PUT n4 targets: %v", err)
		}
		raw4, _ := io.ReadAll(resp4.Body)
		_ = resp4.Body.Close()
		if resp4.StatusCode != http.StatusOK {
			t.Fatalf("PUT n4 targets: status=%d body=%s", resp4.StatusCode, string(raw4))
		}
	}
	e.exec.mu.Lock()
	defer e.exec.mu.Unlock()
	e.exec.byNode[wovKey("n1", protocol.ActionWebSvcMetrics)] = &protocol.CommandResponse{OK: true, Data: map[string]any{"metrics": []protocol.WebSvcMetric{
		{ID: "m1", Kind: protocol.WebSvcKindNginx, Name: "n1-nginx", Status: "healthy", StatusSource: "stub_status",
			CollectedAtUnix: 111, RequestsPerSec: 10.5, ActiveConns: 3, RSSBytes: 1024, Threads: 4, OpenFds: 12,
			RawDetails: map[string]string{"leak": wovSecretPassword}}, // 红线：RawDetails 即使含哨兵也绝不进响应
	}}}
	e.exec.byNode[wovKey("n2", protocol.ActionWebSvcMetrics)] = &protocol.CommandResponse{OK: true, Data: map[string]any{"metrics": []protocol.WebSvcMetric{
		{ID: "m2", Kind: protocol.WebSvcKindMySQL, Name: "n2-mysql", Status: "degraded", StatusSource: "mysqladmin",
			CollectedAtUnix: 222, RequestsPerSec: 7.0, ActiveConns: 5},
	}}}
	// n4 在线但采集失败：错误串内嵌 n1 已配置目标的明文凭据（redactErr 按 n4 已存
	// 凭据脱敏——n4 无目标时不替换；因此本环境断言聚焦「响应不泄露」而非 "***" 出现）。
	e.exec.execErr[wovKey("n4", protocol.ActionWebSvcMetrics)] = fmt.Errorf(
		"agent metrics refused: user=%s password=%s apikey=%s", wovSecretUsername, wovSecretPassword, wovSecretAPIKey)
}

// overviewGet 发起 GET /api/v1/webservices/overview 并断言 200、返回解码后的响应。
func (e *wovEnv) overviewGet(t *testing.T, path string) *master.WebOverviewResponse {
	t.Helper()
	resp, err := http.Get(e.ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on %s, got %d body=%s", path, resp.StatusCode, string(body))
	}
	var out master.WebOverviewResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode overview from %s: err=%v raw=%s", path, err, string(body))
	}
	return &out
}

// overviewRawGet 发起 GET 断言 200，返回原始 body（负断言用）。
func (e *wovEnv) overviewRawGet(t *testing.T, path string) []byte {
	t.Helper()
	resp, err := http.Get(e.ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on %s, got %d body=%s", path, resp.StatusCode, string(body))
	}
	return body
}

// ─────────────────────────── 测试用例 ───────────────────────────

// TestWebOverviewSummaryCounters 覆盖 summary 全量计数、离线/出错节点互不阻塞、
// 节点错误脱敏与逐字段服务映射。
func TestWebOverviewSummaryCounters(t *testing.T) {
	env := newWOVEnv(t, true)
	resp := env.overviewGet(t, "/api/v1/webservices/overview")

	sum := resp.Summary
	// 4 节点：n1/n2/n4 在线有会话（HasSession 口径）→ online=3；n3 离线；
	// n4 采集失败不影响 online 计数（online 仅看 status+HasSession）。
	if sum.TotalNodes != 4 || sum.OnlineNodes != 3 {
		t.Fatalf("expected total_nodes=4 online_nodes=3, got %+v", sum)
	}
	// configured_targets 仅计数：n1 的 1 条 + n4 的 1 条（n2/n3 未配置）。
	if sum.ConfiguredTargets != 2 {
		t.Fatalf("expected configured_targets=2, got %+v", sum)
	}
	if sum.TotalServices != 2 || sum.HealthyServices != 1 || sum.UnhealthyServices != 1 {
		t.Fatalf("expected services=2 healthy=1 unhealthy=1, got %+v", sum)
	}
	// TotalQPS 口径：仅健康服务（10.5），不含 degraded 的 7.0。
	if sum.TotalQPS != 10.5 {
		t.Fatalf("expected total_qps=10.5 (healthy only), got %+v", sum)
	}
	// TotalActiveConns：全部服务累加（3 + 5）。
	if sum.TotalActiveConns != 8 {
		t.Fatalf("expected total_active_conns=8, got %+v", sum)
	}

	// 节点行：n3 离线且 Error 空（未采集）；n4 出错且 Error 非空、已脱敏。
	byID := map[string]master.WebOverviewNode{}
	for _, n := range resp.Nodes {
		byID[n.NodeID] = n
	}
	if len(byID) != 4 {
		t.Fatalf("expected 4 node rows, got %d", len(byID))
	}
	if byID["n3"].Status != "offline" || byID["n3"].Error != "" {
		t.Fatalf("unexpected offline n3 row: %+v", byID["n3"])
	}
	n4 := byID["n4"]
	if n4.Status != "online" || n4.Error == "" {
		t.Fatalf("expected online with non-empty error, got %+v", n4)
	}
	// 脱敏口径：redactErr 按「该节点（n4）已存目标凭据」做字面替换——n4 已配置
	// 与 n1 相同的凭据值（seedMetrics 中 PUT），故 n4 错误串中的明文哨兵应被
	// 替换为 ***；错误上下文（agent metrics refused）保留。
	if !strings.Contains(n4.Error, "agent metrics refused") {
		t.Fatalf("expected error context preserved on n4: %s", n4.Error)
	}
	// redactErr 的替换键仅为 Password/APIKey（redactCredentials 既定口径，
	// Username 非凭据敏感项不参与替换）：断言两者被 *** 替换。
	if strings.Contains(n4.Error, wovSecretPassword) || strings.Contains(n4.Error, wovSecretAPIKey) {
		t.Fatalf("password/api_key leaked in n4 error after redactErr: %s", n4.Error)
	}
	if !strings.Contains(n4.Error, "***") {
		t.Fatalf("expected redaction marker *** in n4 error: %s", n4.Error)
	}

	// n4 的失败未阻塞 n1/n2：两者服务完整返回。
	svcByID := map[string]master.WebOverviewService{}
	for _, sv := range resp.Services {
		svcByID[sv.ID+"@"+sv.NodeID] = sv
	}
	m1 := svcByID["m1@n1"]
	if m1.NodeID != "n1" || m1.Hostname != "h1" || m1.NodeStatus != "online" ||
		m1.Kind != protocol.WebSvcKindNginx || m1.Name != "n1-nginx" || m1.Status != "healthy" ||
		m1.StatusSource != "stub_status" || m1.CollectedAtUnix != 111 ||
		m1.RequestsPerSec != 10.5 || m1.ActiveConns != 3 || m1.RSSBytes != 1024 ||
		m1.Threads != 4 || m1.OpenFds != 12 {
		t.Fatalf("unexpected m1 mapping: %+v", m1)
	}
	m2 := svcByID["m2@n2"]
	if m2.NodeID != "n2" || m2.Hostname != "h2" || m2.Status != "degraded" {
		t.Fatalf("unexpected m2 mapping: %+v", m2)
	}
	if byID["n1"].ServiceCount != 1 || byID["n1"].HealthyCount != 1 || byID["n1"].Error != "" {
		t.Fatalf("unexpected n1 row: %+v", byID["n1"])
	}
	if byID["n2"].ServiceCount != 1 || byID["n2"].HealthyCount != 0 || byID["n2"].Error != "" {
		t.Fatalf("unexpected n2 row: %+v", byID["n2"])
	}

	// 红线负断言：响应 JSON 绝不含明文 password/api_key 值（redactErr 的
	// 替换键口径），也不含 RawDetails / WebSvcTargetConfig 字段序列化痕迹。
	// 注：Username 哨兵允许出现在 n4 的 Error 中——它来自 Agent 错误文本而非
	// 目标配置序列化，且 redactCredentials 有意不替换 Username（非敏感项）。
	raw := env.overviewRawGet(t, "/api/v1/webservices/overview?refresh=1")
	rawStr := string(raw)
	for _, secret := range []string{wovSecretPassword, wovSecretAPIKey} {
		if strings.Contains(rawStr, secret) {
			t.Fatalf("credential leaked in overview response: %s", rawStr)
		}
	}
	if strings.Contains(rawStr, wovSecretUsername) && strings.Contains(rawStr, `"username"`) {
		t.Fatalf("username serialized as target field: %s", rawStr)
	}
	if strings.Contains(rawStr, "raw_details") || strings.Contains(rawStr, `"password"`) ||
		strings.Contains(rawStr, `"api_key"`) || strings.Contains(rawStr, `"status_url"`) {
		t.Fatalf("forbidden field serialized into response: %s", rawStr)
	}
}

// TestWebOverviewFanoutOwnership 验证并发扇出不串台：n1/n2 各自返回不同服务，
// 断言服务归属节点正确，且 n1 下发 targets 参数确实携带已启用目标（含真实凭据）。
func TestWebOverviewFanoutOwnership(t *testing.T) {
	env := newWOVEnv(t, true)
	resp := env.overviewGet(t, "/api/v1/webservices/overview")

	if len(resp.Services) != 2 {
		t.Fatalf("expected 2 service rows, got %+v", resp.Services)
	}
	for _, sv := range resp.Services {
		switch sv.ID {
		case "m1":
			if sv.NodeID != "n1" || sv.Hostname != "h1" {
				t.Fatalf("m1 belongs to wrong node: %+v", sv)
			}
		case "m2":
			if sv.NodeID != "n2" || sv.Hostname != "h2" {
				t.Fatalf("m2 belongs to wrong node: %+v", sv)
			}
		default:
			t.Fatalf("unexpected service row: %+v", sv)
		}
	}

	// 下发口径：在线且有会话的 n1/n2/n4 各派发一次 ActionWebSvcMetrics（n3 离线跳过发）。
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("expected 3 metrics dispatches (n1+n2+n4), got %d", n)
	}
	foundN1 := false
	for _, c := range env.exec.CallsFor(protocol.ActionWebSvcMetrics) {
		if c.NodeID != "n1" {
			continue
		}
		foundN1 = true
		tb, _ := json.Marshal(c.Params["targets"])
		var targets []protocol.WebSvcTargetConfig
		if err := json.Unmarshal(tb, &targets); err != nil || len(targets) != 1 {
			t.Fatalf("expected 1 enabled target for n1, got %s (err=%v)", string(tb), err)
		}
		if targets[0].Password != wovSecretPassword || targets[0].APIKey != wovSecretAPIKey || targets[0].Username != wovSecretUsername {
			t.Fatal("expected real credentials injected into n1 targets param")
		}
	}
	if !foundN1 {
		t.Fatal("expected an n1 metrics dispatch")
	}
}

// TestWebOverviewCacheAndRefresh 覆盖 TTL 命中（executor 不重派发）、
// ?refresh=1 与 ?refresh=true 强制穿透。
func TestWebOverviewCacheAndRefresh(t *testing.T) {
	env := newWOVEnv(t, true)

	// 首次采集：n1/n2/n4 各派发一次。
	resp := env.overviewGet(t, "/api/v1/webservices/overview")
	if resp.Summary.TotalServices != 2 {
		t.Fatalf("unexpected first collect: %+v", resp.Summary)
	}
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("expected 3 dispatches after first collect, got %d", n)
	}

	// 默认 10s TTL 内缓存命中：executor 不再被调用。
	env.overviewGet(t, "/api/v1/webservices/overview")
	env.overviewGet(t, "/api/v1/webservices/overview")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("cached hit must not re-dispatch, got %d total dispatches", n)
	}

	// ?refresh=1 强制穿透。
	env.overviewGet(t, "/api/v1/webservices/overview?refresh=1")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 6 {
		t.Fatalf("refresh=1 must re-dispatch, got %d total dispatches", n)
	}

	// ?refresh=true 强制穿透。
	env.overviewGet(t, "/api/v1/webservices/overview?refresh=true")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 9 {
		t.Fatalf("refresh=true must re-dispatch, got %d total dispatches", n)
	}
}

// TestWebOverviewTTLInjectable 验证 TTL 可在测试中缩短（仿 SetPerfCacheTTLForTest 的
// SetWebOverviewCacheTTLForTest）：注入 1ms 后过期自动重采；TTL 内命中不重采。
func TestWebOverviewTTLInjectable(t *testing.T) {
	env := newWOVEnv(t, false)
	env.srv.SetWebOverviewCacheTTLForTest(1 * time.Millisecond)

	env.overviewGet(t, "/api/v1/webservices/overview")
	time.Sleep(20 * time.Millisecond) // 注入的 1ms TTL 必然过期
	env.overviewGet(t, "/api/v1/webservices/overview")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 6 {
		t.Fatalf("expected re-dispatch after TTL expiry, got %d total dispatches", n)
	}

	env.srv.SetWebOverviewCacheTTLForTest(time.Hour)
	env.overviewGet(t, "/api/v1/webservices/overview?refresh=1") // 重采写入新鲜缓存
	seeded := env.exec.CallCount(protocol.ActionWebSvcMetrics)
	env.overviewGet(t, "/api/v1/webservices/overview")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != seeded {
		t.Fatalf("fresh cache must not re-dispatch: seeded=%d after=%d", seeded, n)
	}
}

// TestWebOverviewConcurrentNoRace 并发多 goroutine 同 Server 请求（混合普通与
// refresh 变体 + 1ms TTL 高频穿透放大竞态窗口）：-race 下无竞态，且均 200 返回完整结果。
func TestWebOverviewConcurrentNoRace(t *testing.T) {
	env := newWOVEnv(t, false)
	env.srv.SetWebOverviewCacheTTLForTest(1 * time.Millisecond)

	const n = 12
	paths := []string{
		"/api/v1/webservices/overview",
		"/api/v1/webservices/overview?refresh=1",
		"/api/v1/webservices/overview?refresh=true",
	}
	errs := make(chan string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := http.Get(env.ts.URL + paths[i%len(paths)])
			if err != nil {
				errs <- fmt.Sprintf("goroutine %d: %v", i, err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				errs <- fmt.Sprintf("goroutine %d: status %d body=%s", i, resp.StatusCode, string(body))
				return
			}
			var out master.WebOverviewResponse
			if err := json.Unmarshal(body, &out); err != nil || len(out.Nodes) != 4 {
				errs <- fmt.Sprintf("goroutine %d: decode: %v out=%+v", i, err, out)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent overview request failed: %s", e)
	}
}

// TestWebOverviewEmptyClusterNonNull 空集群场景：Nodes/Services 必须为 [] 而非 null。
func TestWebOverviewEmptyClusterNonNull(t *testing.T) {
	store, err := master.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := master.NewServerWithExecutor(master.Config{}, store, hub, newWOVExecutor(), log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler()) // 默认注册：直接挂主 mux
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/v1/webservices/overview")
	if err != nil {
		t.Fatalf("GET overview: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on empty cluster, got %d body=%s", resp.StatusCode, string(body))
	}
	rawStr := string(body)
	if !strings.Contains(rawStr, `"nodes":[]`) || !strings.Contains(rawStr, `"services":[]`) {
		t.Fatalf("expected non-null empty arrays, got %s", rawStr)
	}
	if strings.Contains(rawStr, `"nodes":null`) || strings.Contains(rawStr, `"services":null`) {
		t.Fatalf("nodes/services must never be null: %s", rawStr)
	}
}

// TestWebOverviewDefaultRouteRegistered 回归护栏：仅经 srv.Handler()（主 mux
// 默认注册）请求总览路由，不手动调用 RegisterWebOverviewRoutes、不建专用
// overviewMux，断言默认注册生效返回 200 且响应为合法 WebOverviewResponse。
func TestWebOverviewDefaultRouteRegistered(t *testing.T) {
	env := newWOVEnv(t, false)
	resp := env.overviewGet(t, "/api/v1/webservices/overview")

	if resp.Nodes == nil || resp.Services == nil || resp.Summary.TotalNodes != 4 {
		t.Fatalf("expected valid overview via default main mux route, got %+v", resp)
	}
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("expected 3 dispatches via default route, got %d", n)
	}
	// 再请求一次：默认注册下缓存命中不重采。
	env.overviewGet(t, "/api/v1/webservices/overview")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("cached hit via default route must not re-dispatch, got %d", n)
	}
}

// TestWebOverviewMultiServerIsolation 验证多 *Server 实例状态隔离：
// 两个独立 Server（各自 t.TempDir() FileStore + 各自 fake executor +
// 各自 httptest 服务器）分别注入不同 TTL 并各请求两次，断言：短 TTL 实例
// 过期重采、长 TTL 实例命中缓存不重采；且任一实例的采集/派发绝不触及
// 另一实例的节点（两实例节点 ID 不同），缓存与 TTL 互不串扰。
func TestWebOverviewMultiServerIsolation(t *testing.T) {
	build := func(nodeIDs []string, ttl time.Duration) (*master.Server, *wovFakeExecutor, *httptest.Server) {
		store, err := master.NewFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewFileStore: %v", err)
		}
		for _, id := range nodeIDs {
			if err := store.SaveNode(&master.NodeRecord{
				ID:     id,
				Status: graph.StatusOnline,
				Host:   protocol.HostSummary{Hostname: "h-" + id},
			}); err != nil {
				t.Fatalf("SaveNode %s: %v", id, err)
			}
		}
		hub := master.NewHub(store, log.New(io.Discard, "", 0))
		t.Cleanup(hub.CloseAll)
		fake := newWOVExecutor()
		for _, id := range nodeIDs {
			fake.mu.Lock()
			fake.sess[wovKey(id, protocol.ActionWebSvcMetrics)] = true
			fake.mu.Unlock()
		}
		srv := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
		srv.SetWebOverviewCacheTTLForTest(ttl)
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return srv, fake, ts
	}

	// srvA：短 TTL（1ms，过期）；srvB：长 TTL（1h 必命中）。
	srvA, fakeA, tsA := build([]string{"a1"}, 1*time.Millisecond)
	srvB, fakeB, tsB := build([]string{"b1"}, time.Hour)
	_ = srvA
	_ = srvB

	get := func(ts *httptest.Server) *master.WebOverviewResponse {
		resp, err := http.Get(ts.URL + "/api/v1/webservices/overview")
		if err != nil {
			t.Fatalf("GET overview: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", resp.StatusCode, string(body))
		}
		var out master.WebOverviewResponse
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode: %v raw=%s", err, string(body))
		}
		return &out
	}

	// 各首次采集：A/B 只见到自己的节点（派发互不串扰）。
	respA := get(tsA)
	respB := get(tsB)
	if respA.Summary.TotalNodes != 1 || respA.Nodes[0].NodeID != "a1" {
		t.Fatalf("unexpected A first collect: %+v", respA)
	}
	if respB.Summary.TotalNodes != 1 || respB.Nodes[0].NodeID != "b1" {
		t.Fatalf("unexpected B first collect: %+v", respB)
	}

	// A：1ms TTL 过期后重采（缓存不串到 B）。
	time.Sleep(20 * time.Millisecond)
	get(tsA)
	if n := fakeA.CallCount(protocol.ActionWebSvcMetrics); n != 2 {
		t.Fatalf("srvA (1ms TTL) expected re-dispatch after expiry, got %d dispatches", n)
	}
	// B：1h TTL 必命中，不重采。
	get(tsB)
	if n := fakeB.CallCount(protocol.ActionWebSvcMetrics); n != 1 {
		t.Fatalf("srvB (1h TTL) cache must hold, got %d dispatches", n)
	}

	// 交叉验证：B 的缓存命中绝不能减少 A 的派发计数（反之亦然）。
	if n := fakeA.CallCount(protocol.ActionWebSvcMetrics); n != 2 {
		t.Fatalf("srvA dispatch count polluted by srvB cache: got %d", n)
	}
	if n := fakeB.CallCount(protocol.ActionWebSvcMetrics); n != 1 {
		t.Fatalf("srvB dispatch count polluted by srvA re-collect: got %d", n)
	}
}

// TestWebOverviewRefreshValueOther 非 1/true 的 refresh 值不穿透缓存（口径明确）。
func TestWebOverviewRefreshValueOther(t *testing.T) {
	env := newWOVEnv(t, false)

	env.overviewGet(t, "/api/v1/webservices/overview")
	env.overviewGet(t, "/api/v1/webservices/overview?refresh=0")
	env.overviewGet(t, "/api/v1/webservices/overview?refresh=yes")
	if n := env.exec.CallCount(protocol.ActionWebSvcMetrics); n != 3 {
		t.Fatalf("only refresh=1/true should bypass cache, got %d total dispatches", n)
	}
}
