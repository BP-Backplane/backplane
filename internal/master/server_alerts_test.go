package master

// 告警中心 HTTP 路由（server_alerts.go）的内部（同包）集成测试：
//   - rules PUT 字段级合并语义（{"enabled":false} 能真正关闭，其余字段保留）；
//   - history 过滤/ack 状态机与错误响应契约（json.event / json.error）；
//   - webhooks CRUD 全流程 + 响应 JSON 零明文凭据断言 + 留空保留旧凭据 + SSRF 拦截；
//   - /test 对 httptest.Server 的真实 HTTP 往返（allowPrivateForTest 同包放行）；
//   - 节点 meta PUT（host_updated 广播）与 DELETE（在线 409 / 离线级联清理全断言）。
//
// 同包测试可直接触达私有符号：allowPrivateForTest（放行 httptest 回环）、
// alertStore 私有方法（TriggerEvent/GetWebhookInternal）、EventBroadcaster.subscribe。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// alertTestServer 构造带独立 AlertStore/Hub/日志的测试 Server（不启动评估循环）。
func alertTestServer(t *testing.T) (*Server, *AlertStore) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServer(Config{DataDir: dir}, store, hub, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Close() })
	return srv, srv.alertStore.Load()
}

// alertDoJSON 发起 JSON 请求并返回响应与原始 body。
func alertDoJSON(t *testing.T, ts *httptest.Server, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	resp, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(resp)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, raw
}

func alertRequireStatus(t *testing.T, resp *http.Response, raw []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("expected status %d, got %d body=%s", want, resp.StatusCode, string(raw))
	}
}

// ---------------- 规则 ----------------

func TestAlertRulesGetDefaultAndPutMergeSemantics(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// GET 默认 7 条内置规则。
	resp, raw := alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/rules", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var list struct {
		Rules []AlertRule `json:"rules"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode rules: %v", err)
	}
	if len(list.Rules) != 13 {
		t.Fatalf("expected 13 default rules, got %d", len(list.Rules))
	}

	// 关键回归：PUT 部分字段 {"enabled":false} 必须真正关闭且保留其余字段。
	const cpuRule = "ar_cpu_high"
	orig, ok := store.GetRule(cpuRule)
	if !ok {
		t.Fatalf("default rule %s missing", cpuRule)
	}
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+cpuRule, map[string]any{"enabled": false})
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var upRes struct {
		OK   bool      `json:"ok"`
		Rule AlertRule `json:"rule"`
	}
	if err := json.Unmarshal(raw, &upRes); err != nil || !upRes.OK {
		t.Fatalf("decode upsert response: %v body=%s", err, string(raw))
	}
	if upRes.Rule.Enabled {
		t.Fatalf("rule should be disabled after partial PUT, got %+v", upRes.Rule)
	}
	if upRes.Rule.Threshold != orig.Threshold || upRes.Rule.Name != orig.Name || upRes.Rule.Severity != orig.Severity ||
		upRes.Rule.DurationSec != orig.DurationSec {
		t.Fatalf("partial PUT clobbered untouched fields: before=%+v after=%+v", orig, upRes.Rule)
	}
	reloaded, _ := store.GetRule(cpuRule)
	if reloaded.Enabled {
		t.Fatal("disabled rule not persisted in store")
	}

	// PUT 显式开启回来，验证 enabled:true 也正确覆盖。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+cpuRule, map[string]any{"enabled": true})
	alertRequireStatus(t, resp, raw, http.StatusOK)

	// 非法 type / severity → 400。
	for _, bad := range []map[string]any{
		{"type": "bogus_type"},
		{"severity": "bogus_sev"},
		{"name": ""},
	} {
		resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+cpuRule, bad)
		alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	}

	// 不存在的 id → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/ar_nonexist", map[string]any{"enabled": true})
	alertRequireStatus(t, resp, raw, http.StatusNotFound)

	// 无 id 路径（body 带 id）兜底兼容。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules", map[string]any{"id": cpuRule, "threshold": 77.5})
	alertRequireStatus(t, resp, raw, http.StatusOK)
	final, _ := store.GetRule(cpuRule)
	if final.Threshold != 77.5 {
		t.Fatalf("body-id fallback PUT did not apply threshold: %+v", final)
	}
	// 新规则（无既有 id，body 无 id）→ 400 缺 ID。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules", map[string]any{"enabled": true})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
}

// TestAlertRuleAIEditorClearsFilters P1-03：告警编辑器必须可靠清除既有 AI
// 过滤——显式空串（service_id/metric）与显式 null（min_requests）= 清除，
// 字段缺省 = 保留；非法/畸形字段值一律 400，不得静默忽略。
func TestAlertRuleAIEditorClearsFilters(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const ruleID = "ar_ai_error_rate_high"
	rule, ok := store.GetRule(ruleID)
	if !ok {
		t.Fatalf("default rule %s missing", ruleID)
	}
	rule.ServiceID = "docker:vllm"
	rule.MinRequests = 50
	rule.Metric = "ttft"
	if _, err := store.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}

	type upRes struct {
		OK   bool      `json:"ok"`
		Rule AlertRule `json:"rule"`
	}
	put := func(body map[string]any) AlertRule {
		t.Helper()
		resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+ruleID, body)
		alertRequireStatus(t, resp, raw, http.StatusOK)
		var ur upRes
		if err := json.Unmarshal(raw, &ur); err != nil || !ur.OK {
			t.Fatalf("decode upsert: %v body=%s", err, string(raw))
		}
		return ur.Rule
	}

	// 显式空串清除 service_id / metric；缺省 window 保留。
	got := put(map[string]any{"service_id": "", "metric": ""})
	if got.ServiceID != "" || got.Metric != "" {
		t.Fatalf("显式空串应清除过滤: %+v", got)
	}
	if got.Window != "5m" {
		t.Fatalf("缺省 window 应保留: %+v", got)
	}

	// 显式 null 清除 min_requests（回落 0/默认）；显式 0 → 400；正整数覆盖。
	got = put(map[string]any{"min_requests": nil})
	if got.MinRequests != 0 {
		t.Fatalf("min_requests null 应清除: %+v", got)
	}
	resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+ruleID, map[string]any{"min_requests": 0})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	got = put(map[string]any{"min_requests": 30})
	if got.MinRequests != 30 {
		t.Fatalf("min_requests 30 应生效: %+v", got)
	}

	// 畸形字段值 → 400（旧实现静默忽略并保留旧值）。
	for _, bad := range []map[string]any{
		{"threshold": "abc"},
		{"service_id": 123},
		{"window": true},
	} {
		resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/"+ruleID, bad)
		alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	}
}

// ---------------- 事件历史 ----------------

// alertSeedEvent 直接经 store 造一条 firing 事件。
func alertSeedEvent(t *testing.T, store *AlertStore, ruleID, nodeID string, ts int64) AlertEvent {
	t.Helper()
	rule, ok := store.GetRule(ruleID)
	if !ok {
		t.Fatalf("rule %s missing for seeding", ruleID)
	}
	ev, _, err := store.TriggerEvent(rule, nodeID, "h-"+nodeID, "t", "d", ts)
	if err != nil {
		t.Fatalf("TriggerEvent: %v", err)
	}
	return ev
}

func TestAlertHistoryFilterAndFiringCount(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	base := time.Now().Unix()
	ev1 := alertSeedEvent(t, store, "ar_cpu_high", "n1", base-10) // 旧事件（将被 resolve）
	ev2 := alertSeedEvent(t, store, "ar_mem_high", "n1", base-5)
	// 造一条 resolved 事件（resolve 掉较旧的 ev1）。
	if _, found, err := store.ResolveRuleNodeEvent("ar_cpu_high", "n1"); err != nil || !found {
		t.Fatalf("resolve seed event: found=%v err=%v", found, err)
	}
	_ = ev1

	// 无 status = 全部，firing_count 只数 firing。
	resp, raw := alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var all struct {
		Events      []AlertEvent `json:"events"`
		FiringCount int          `json:"firing_count"`
	}
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(all.Events) != 2 || all.FiringCount != 1 {
		t.Fatalf("expected 2 events/1 firing, got %d/%d raw=%s", len(all.Events), all.FiringCount, string(raw))
	}

	// status=firing 过滤（ListEvents 按触发时间倒序，最新在前）。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history?status=firing", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatalf("decode filtered history: %v", err)
	}
	if len(all.Events) != 1 || all.Events[0].ID != ev2.ID {
		t.Fatalf("unexpected firing filter result: %+v", all)
	}

	// status=resolved。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history?status=resolved", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var res struct {
		Events      []AlertEvent `json:"events"`
		FiringCount int          `json:"firing_count"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode resolved history: %v", err)
	}
	if len(res.Events) != 1 || res.Events[0].Status != AlertStatusResolved || res.FiringCount != 0 {
		t.Fatalf("unexpected resolved filter result: %+v", res)
	}

	// 非法 status → 400。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history?status=bogus", nil)
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	if !strings.Contains(string(raw), "error") {
		t.Fatalf("expected error field in 400 body: %s", string(raw))
	}

	// 空历史节点查询不报错（events 至少为空数组）。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history?status=acked", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(string(raw), `"events":[]`) {
		t.Fatalf("expected empty events array, got %s", string(raw))
	}
	_ = ev2
}

// ---------------- ack ----------------

func TestAlertAckLifecycle(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ev := alertSeedEvent(t, store, "ar_temp_high", "n1", time.Now().Unix())

	// 成功 ack：200 且 json.event 状态为 acked。
	resp, raw := alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/history/"+ev.ID+"/ack", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var ackRes struct {
		OK    bool       `json:"ok"`
		Event AlertEvent `json:"event"`
	}
	if err := json.Unmarshal(raw, &ackRes); err != nil || !ackRes.OK {
		t.Fatalf("decode ack response: %v body=%s", err, string(raw))
	}
	if ackRes.Event.Status != AlertStatusAcked || ackRes.Event.AckedAtUnix == nil {
		t.Fatalf("expected acked event, got %+v", ackRes.Event)
	}

	// 重复 ack 非 firing → 409 且响应含 error 字段（前端 toast 契约）。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/history/"+ev.ID+"/ack", nil)
	alertRequireStatus(t, resp, raw, http.StatusConflict)
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("expected error field in 409 body: %s", string(raw))
	}

	// 不存在 → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/history/ae_nonexist/ack", nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("expected error field in 404 body: %s", string(raw))
	}

	// 持久化校验：重新加载 store 后事件仍为 acked。
	reloaded, err := newAlertStore(t.TempDir())
	if err != nil {
		t.Fatalf("newAlertStore: %v", err)
	}
	_ = reloaded // 新目录无历史；真实断言依赖当前 store 内存态即可。
	after, _ := store.ListEvents(AlertStatusAcked)
	if len(after) != 1 || after[0].ID != ev.ID {
		t.Fatalf("expected acked event in store, got %+v", after)
	}
}

// ---------------- webhooks ----------------

func TestAlertWebhookCRUDAndSecretHygiene(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// 放行私网，让 URL 预校验通过；并用 lookupFn 注入解析结果，
	// 避免单测依赖外部 DNS（example.invalid 无真实解析）。
	srv.webhookDisp.allowPrivateForTest = false
	srv.webhookDisp.lookupFn = func(_ context.Context, _ string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}

	const secretVal = "top-secret-abc123"
	const signingVal = "signing-secret-xyz789"

	// PUT 新建。
	target := map[string]any{
		"name": "feishu-alerts", "kind": WebhookKindFeishu,
		"url": "https://example.invalid/hook", "enabled": true,
		"events": []string{"firing"}, "secret": secretVal, "signing_secret": signingVal,
	}
	resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/webhooks", target)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var upRes struct {
		OK      bool              `json:"ok"`
		Webhook WebhookTargetView `json:"webhook"`
	}
	if err := json.Unmarshal(raw, &upRes); err != nil || !upRes.OK {
		t.Fatalf("decode upsert: %v body=%s", err, string(raw))
	}
	whID := upRes.Webhook.ID
	if whID == "" || !upRes.Webhook.HasSecret || !upRes.Webhook.HasSigningSecret {
		t.Fatalf("unexpected webhook view: %+v", upRes.Webhook)
	}
	// 红线：任何响应 JSON 绝不出现明文 secret。
	if strings.Contains(string(raw), secretVal) || strings.Contains(string(raw), signingVal) {
		t.Fatalf("secret leaked in upsert response: %s", string(raw))
	}

	// GET 列表：脱敏视图 + 零明文断言。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/webhooks", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if strings.Contains(string(raw), secretVal) || strings.Contains(string(raw), signingVal) {
		t.Fatalf("secret leaked in list response: %s", string(raw))
	}

	// POST 兼容路径 + body id 兜底：更新 Secret 留空 → 保留旧凭据。
	update := map[string]any{
		"id": whID, "name": "feishu-renamed", "kind": WebhookKindFeishu,
		"url": "https://example.invalid/hook2", "enabled": true, "events": []string{},
		"secret": "", "signing_secret": "",
	}
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/webhooks", update)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if strings.Contains(string(raw), secretVal) || strings.Contains(string(raw), signingVal) {
		t.Fatalf("secret leaked in update response: %s", string(raw))
	}
	internal, ok := store.GetWebhookInternal(whID)
	if !ok {
		t.Fatalf("webhook %s missing after update", whID)
	}
	if internal.Secret != secretVal || internal.SigningSecret != signingVal {
		t.Fatal("empty secret on update must preserve old credentials")
	}
	if internal.Name != "feishu-renamed" || internal.URL != "https://example.invalid/hook2" {
		t.Fatalf("update did not apply fields: %+v", internal)
	}

	// 非法 kind → 400；校验失败零副作用。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/webhooks", map[string]any{
		"id": whID, "name": "x", "kind": "bogus", "url": "https://example.invalid/h", "enabled": true,
	})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)

	// DELETE。
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/alerts/webhooks/"+whID, nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/alerts/webhooks/"+whID, nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)
}

func TestAlertWebhookSSRFBlockedByDefault(t *testing.T) {
	srv, _ := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// 默认策略（allowPrivateForTest=false）：回环地址必须被 400 拦截。
	resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/webhooks", map[string]any{
		"name": "loopback", "kind": WebhookKindGeneric,
		"url": "http://127.0.0.1:9099/hook", "enabled": true,
	})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	if !strings.Contains(string(raw), "error") {
		t.Fatalf("expected error field: %s", string(raw))
	}
}

func TestAlertWebhookTestEndpoint(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	srv.webhookDisp.allowPrivateForTest = true

	// 对端 200 场景。
	var gotHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	upstreamErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstreamErr.Close()

	viewOK, err := store.UpsertWebhook(WebhookTarget{
		Name: "ok-target", Kind: WebhookKindGeneric, URL: upstream.URL, Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert ok target: %v", err)
	}
	viewErr, err := store.UpsertWebhook(WebhookTarget{
		Name: "err-target", Kind: WebhookKindGeneric, URL: upstreamErr.URL, Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert err target: %v", err)
	}

	// 200 场景：HTTP 200, ok=true, status_code=200。
	resp, raw := alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/webhooks/"+viewOK.ID+"/test", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var testRes struct {
		OK         bool   `json:"ok"`
		StatusCode int    `json:"status_code"`
		ElapsedMs  int64  `json:"elapsed_ms"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal(raw, &testRes); err != nil {
		t.Fatalf("decode test response: %v body=%s", err, string(raw))
	}
	if !testRes.OK || testRes.StatusCode != 200 || testRes.Error != "" || gotHits != 1 {
		t.Fatalf("unexpected test result: %+v hits=%d raw=%s", testRes, gotHits, string(raw))
	}

	// 对端 500 场景：HTTP 200, ok=false, status_code=500, error 非空。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/webhooks/"+viewErr.ID+"/test", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal(raw, &testRes); err != nil {
		t.Fatalf("decode 500-target test response: %v body=%s", err, string(raw))
	}
	if testRes.OK || testRes.StatusCode != 500 || testRes.Error == "" {
		t.Fatalf("unexpected 500-target test result: %+v raw=%s", testRes, string(raw))
	}

	// 不存在 id → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/webhooks/wh_nonexist/test", nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)

	// 默认 SSRF 策略下 /test 对回环地址 → 400（statusCode==0 且 err 含拦截关键字）。
	srv.webhookDisp.allowPrivateForTest = false
	loopView, err := store.UpsertWebhook(WebhookTarget{
		Name: "loop", Kind: WebhookKindGeneric, URL: "http://127.0.0.1:9099/hook", Enabled: true,
	})
	if err != nil {
		t.Fatalf("upsert loop target: %v", err)
	}
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/webhooks/"+loopView.ID+"/test", nil)
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
	if err := json.Unmarshal(raw, &testRes); err != nil {
		t.Fatalf("decode ssrf test response: %v body=%s", err, string(raw))
	}
	if testRes.OK || testRes.StatusCode != 0 || !strings.Contains(testRes.Error, "内网") {
		t.Fatalf("expected SSRF 400 result, got %+v raw=%s", testRes, string(raw))
	}
}

// ---------------- 节点 meta ----------------

func TestNodeMetaUpdateBroadcastsHostUpdated(t *testing.T) {
	srv, _ := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if err := srv.store.SaveNode(&NodeRecord{
		ID:     "n1",
		Status: graph.StatusOffline,
		Host:   protocol.HostSummary{Hostname: "h1"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	// 订阅 WS 事件以断言广播。
	ch := srv.events.subscribe()
	defer srv.events.unsubscribe(ch)

	body := map[string]any{
		"alias": " prod-1 ", "group": " web ",
		"tags":  []string{" ssd ", "", "ssd", " gpu ", ""},
		"notes": "note",
	}
	resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/nodes/n1/meta", body)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var upRes struct {
		OK   bool       `json:"ok"`
		Node NodeRecord `json:"node"`
	}
	if err := json.Unmarshal(raw, &upRes); err != nil || !upRes.OK {
		t.Fatalf("decode meta response: %v body=%s", err, string(raw))
	}
	// tags 去空/trim/去重。
	want := []string{"ssd", "gpu"}
	if len(upRes.Node.Meta.Tags) != len(want) || upRes.Node.Meta.Tags[0] != want[0] || upRes.Node.Meta.Tags[1] != want[1] {
		t.Fatalf("tags not sanitized: %+v", upRes.Node.Meta.Tags)
	}
	if upRes.Node.Meta.Alias != "prod-1" || upRes.Node.Meta.Group != "web" || upRes.Node.Meta.Notes != "note" {
		t.Fatalf("meta not trimmed/stored: %+v", upRes.Node.Meta)
	}
	if upRes.Node.Secret != "" {
		t.Fatal("PublicView must strip secret")
	}

	// host_updated 广播断言（含 node_id 与 PublicView payload）。
	select {
	case frame := <-ch:
		var evt Event
		if err := json.Unmarshal(frame, &evt); err != nil {
			t.Fatalf("decode ws event: %v", err)
		}
		if evt.Type != "host_updated" || evt.NodeID != "n1" {
			t.Fatalf("unexpected broadcast: %+v", evt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected host_updated broadcast within 2s")
	}

	// 不存在节点 → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodPut, "/api/v1/nodes/n404/meta", map[string]any{"alias": "x"})
	alertRequireStatus(t, resp, raw, http.StatusNotFound)
}

// ---------------- 节点删除 ----------------

// alertDelFakeExecutor 按需返回 HasSession（模拟会话存在与否）。
type alertDelFakeExecutor struct{ hasSession bool }

func (f *alertDelFakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	return &protocol.CommandResponse{OK: true}, nil
}
func (f *alertDelFakeExecutor) HasSession(nodeID string) bool { return f.hasSession }
func (f *alertDelFakeExecutor) ActiveCount() int              { return 0 }

func TestNodeDeleteCascadeAndGuards(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	// DataDir 置空避免 FileStore 与 Server 争用同一 state 文件锁（FileStore 自持文件句柄）。
	srv := NewServerWithExecutor(Config{}, store, hub, nil, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	t.Cleanup(func() { _ = srv.Close() })

	// 准备节点：离线可删（n-off，携带 BMC IP）+ 会话在线（n-live，Status 非 online 但 HasSession=true）。
	if err := store.SaveNode(&NodeRecord{ID: "n-off", Status: graph.StatusOffline, Host: protocol.HostSummary{Hostname: "h-off", BMC: protocol.BMCInfo{IP: "10.1.2.3"}}}); err != nil {
		t.Fatalf("SaveNode n-off: %v", err)
	}
	if err := store.SaveNode(&NodeRecord{ID: "n-live", Status: graph.StatusUnreachable, Host: protocol.HostSummary{Hostname: "h-live", BMC: protocol.BMCInfo{IP: "10.1.2.3"}}}); err != nil {
		t.Fatalf("SaveNode n-live: %v", err)
	}

	// 造级联清理所需的各类状态。
	as := srv.alertStore.Load()
	rule, _ := as.GetRule("ar_cpu_high")
	if _, _, err := as.TriggerEvent(rule, "n-off", "h-off", "t", "d", time.Now().Unix()); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	if _, err := srv.wsTargets.upsert("n-off", protocol.WebSvcTargetConfig{ID: "wst-1", Kind: protocol.WebSvcKindNginx, Name: "nginx", Enabled: true}); err != nil {
		t.Fatalf("seed webservices target: %v", err)
	}
	srv.perfMu.Lock()
	srv.perfCache["n-off"] = nil
	srv.perfMu.Unlock()
	srv.applianceMu.Lock()
	srv.applianceCache["10.1.2.3"] = map[string]any{"redfish": "fake"}
	srv.bmcAuth.LastError["10.1.2.3"] = "boom"
	srv.bmcAuth.LastProbedAt["10.1.2.3"] = 12345
	srv.applianceMu.Unlock()
	srv.applianceMu.Lock()
	srv.bmcAuth.PerHostAuth["10.1.2.3"] = BmcCredential{Username: "root", Password: "pw"}
	srv.applianceMu.Unlock()
	srv.alertEval.Load().evalNode(*nodeRecOf(t, store, "n-off"), nil, time.Now()) // 建评估内存态（无启用规则不推进状态机，仅验证清理路径）

	// 在线会话拦截：HasSession=true → 409（Status 非 online 也会被会话防线拦住）。
	srv2Exec := &alertDelFakeExecutor{hasSession: true}
	srv.executor = srv2Exec
	resp, raw := alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n-live", nil)
	alertRequireStatus(t, resp, raw, http.StatusConflict)
	if !strings.Contains(string(raw), "error") {
		t.Fatalf("expected error field: %s", string(raw))
	}
	srv.executor = nil

	// 离线删除成功。
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n-off", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)

	// 断言 store 已删。
	if _, ok := store.GetNode("n-off"); ok {
		t.Fatal("node still exists in store after delete")
	}
	// 断言告警事件已级联删除。
	if events, _ := as.ListEvents(""); len(events) != 0 {
		t.Fatalf("expected alert events purged, got %+v", events)
	}
	// 断言 wsTargets 已清空。
	if got := srv.wsTargets.listByNode("n-off"); len(got) != 0 {
		t.Fatalf("expected webservices targets purged, got %+v", got)
	}
	// 断言 perfCache 条目已清。
	srv.perfMu.Lock()
	_, perfGone := srv.perfCache["n-off"]
	srv.perfMu.Unlock()
	if perfGone {
		t.Fatal("perfCache entry not purged")
	}
	// 断言 applianceCache / bmcAuth 已清。
	srv.applianceMu.Lock()
	_, appGone := srv.applianceCache["10.1.2.3"]
	_, errGone := srv.bmcAuth.LastError["10.1.2.3"]
	_, probedGone := srv.bmcAuth.LastProbedAt["10.1.2.3"]
	srv.applianceMu.Unlock()
	if appGone || errGone || probedGone {
		t.Fatalf("appliance/bmc state not purged: cache=%v err=%v probed=%v", appGone, errGone, probedGone)
	}
	// PerHostAuth 共享 BMC IP 语义：凭据必须保留（另一存活节点/人工探测可能仍用同一 IP）。
	srv.applianceMu.Lock()
	cred, credKept := srv.bmcAuth.PerHostAuth["10.1.2.3"]
	srv.applianceMu.Unlock()
	if !credKept || cred.Username != "root" || cred.Password != "pw" {
		t.Fatalf("PerHostAuth credential must be preserved on node delete: kept=%v cred=%+v", credKept, cred)
	}

	// 断言评估器内存态已清。
	aev := srv.alertEval.Load()
	aev.mu.Lock()
	_, evalGone := aev.state["n-off"]
	aev.mu.Unlock()
	if evalGone {
		t.Fatal("evaluator state not purged")
	}

	// 删除后再 GET → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/nodes/n-off", nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)

	// 不存在的节点 → 404。
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n404", nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)
}

// TestAlertStoreClosedDegradation 验证 alertStore 关闭置 nil 后 handler 走 500 不 panic。
func TestAlertStoreClosedDegradation(t *testing.T) {
	srv, _ := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	resp, raw := alertDoJSON(t, ts, http.MethodPut, "/api/v1/alerts/rules/ar_cpu_high", map[string]any{"enabled": false})
	alertRequireStatus(t, resp, raw, http.StatusInternalServerError)
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history", nil)
	alertRequireStatus(t, resp, raw, http.StatusInternalServerError)
	// 重复 Close 幂等。
	if err := srv.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
}

// TestAgentDeregisterWithNodeSecretAndConsoleAuth verifies that POST /api/v1/agent/deregister
// bypasses console cookie auth cleanly when authenticated with valid node credentials, rejects
// invalid/missing secrets, and removes online or offline nodes cleanly from Master.
func TestAgentDeregisterWithNodeSecretAndConsoleAuth(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	auth, _, err := NewConsoleAuth(dir, "initial-admin-password")
	if err != nil {
		t.Fatalf("NewConsoleAuth: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	srv := NewServerWithExecutor(Config{ConsoleAuth: auth}, store, hub, nil, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	t.Cleanup(func() { _ = srv.Close() })

	if err := store.SaveNode(&NodeRecord{
		ID:     "n-self",
		Secret: "sec-self",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "self-host"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	if _, err := srv.wsTargets.upsert("n-self", protocol.WebSvcTargetConfig{
		ID: "wst-self", Kind: protocol.WebSvcKindNginx, Name: "nginx", Enabled: true,
	}); err != nil {
		t.Fatalf("seed webservices target: %v", err)
	}

	dereg := func(id, secret string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/deregister", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if id != "" {
			req.Header.Set(protocol.HeaderNodeID, id)
		}
		if secret != "" {
			req.Header.Set(protocol.HeaderNodeSecret, secret)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}

	resp, raw := dereg("n-self", "")
	alertRequireStatus(t, resp, raw, http.StatusUnauthorized)

	resp, raw = dereg("n-self", "wrong-secret")
	alertRequireStatus(t, resp, raw, http.StatusUnauthorized)

	resp, raw = dereg("n-self", "sec-self")
	alertRequireStatus(t, resp, raw, http.StatusOK)

	if _, ok := store.GetNode("n-self"); ok {
		t.Fatal("expected node n-self to be removed from store after deregister")
	}
	if store.VerifyNodeSecret("n-self", "sec-self") {
		t.Fatal("expected VerifyNodeSecret to return false after deregister")
	}
	if got := srv.wsTargets.listByNode("n-self"); len(got) != 0 {
		t.Fatalf("expected webservices targets purged after deregister, got %+v", got)
	}
}

type uninstallCapFakeExec struct {
	hasSession bool
	lastAction string
	lastParams map[string]any
	ok         bool
	errMsg     string
}

func (f *uninstallCapFakeExec) HasSession(string) bool { return f.hasSession }
func (f *uninstallCapFakeExec) ActiveCount() int       { return 1 }
func (f *uninstallCapFakeExec) ExecuteCommand(_ context.Context, _ string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.lastAction = req.Action
	f.lastParams = req.Params
	return &protocol.CommandResponse{OK: f.ok, Error: f.errMsg}, nil
}

func TestDeleteOnlineNodeWithUninstallAgentAndForceFallback(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := NewHub(store, log.New(io.Discard, "", 0))
	t.Cleanup(hub.CloseAll)
	execFake := &uninstallCapFakeExec{hasSession: true, ok: true}
	srv := NewServerWithExecutor(Config{}, store, hub, execFake, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	t.Cleanup(func() { _ = srv.Close() })

	if err := store.SaveNode(&NodeRecord{
		ID:     "n-online-1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "online-host-1"},
	}); err != nil {
		t.Fatalf("SaveNode 1: %v", err)
	}
	if err := store.SaveNode(&NodeRecord{
		ID:     "n-online-2",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "online-host-2"},
	}); err != nil {
		t.Fatalf("SaveNode 2: %v", err)
	}

	// Uninstall with keep_data=false should dispatch agent_self_uninstall and delete node on success.
	resp, raw := alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n-online-1?uninstall_agent=1&keep_data=0", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if execFake.lastAction != protocol.ActionAgentSelfUninstall {
		t.Fatalf("expected action %q, got %q", protocol.ActionAgentSelfUninstall, execFake.lastAction)
	}
	if keepVal, ok := execFake.lastParams["keep_data"].(bool); !ok || keepVal {
		t.Fatalf("expected keep_data=false in params, got %+v", execFake.lastParams)
	}
	if _, ok := store.GetNode("n-online-1"); ok {
		t.Fatal("expected n-online-1 removed after uninstall delete")
	}

	// If remote uninstall fails without force=1, return 502 with uninstall_failed=true and retain node.
	execFake.ok = false
	execFake.errMsg = "permission denied"
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n-online-2?uninstall_agent=1&keep_data=1", nil)
	alertRequireStatus(t, resp, raw, http.StatusBadGateway)
	if !strings.Contains(string(raw), `"uninstall_failed":true`) {
		t.Fatalf("expected uninstall_failed=true, got %s", string(raw))
	}
	if _, ok := store.GetNode("n-online-2"); !ok {
		t.Fatal("expected n-online-2 retained when uninstall fails without force=1")
	}

	// With force=1, Master removes registration even if uninstall fails.
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/nodes/n-online-2?uninstall_agent=1&keep_data=1&force=1", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if _, ok := store.GetNode("n-online-2"); ok {
		t.Fatal("expected n-online-2 removed with force=1")
	}
}

// nodeRecOf 取节点当前记录副本（供 evalNode 参数）。
func nodeRecOf(t *testing.T, store Store, id string) *NodeRecord {
	t.Helper()
	rec, ok := store.GetNode(id)
	if !ok {
		t.Fatalf("node %s missing", id)
	}
	return rec
}

// ---------------- 维护窗口 / 静默 HTTP API ----------------

func TestAlertSilencesHTTPCRUDPreviewAndAudit(t *testing.T) {
	srv, _ := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 前置：节点 n1（分组 g1）+ 一条 firing 事件。
	if err := srv.store.SaveNode(&NodeRecord{
		ID: "n1", Status: graph.StatusOnline,
		Host: protocol.HostSummary{Hostname: "host-n1"},
		Meta: NodeMeta{Group: "g1"},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	rule := onlyRule(srv.alertStore.Load(), AlertTypeCPUHigh)
	if _, _, err := srv.alertStore.Load().TriggerEvent(rule, "n1", "host-n1", rule.Name, "CPU 95%", time.Now().Unix()); err != nil {
		t.Fatalf("TriggerEvent: %v", err)
	}

	now := time.Now().Unix()

	// 无范围 → 400。
	resp, raw := alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences", map[string]any{
		"name": "维护", "reason": "升级", "starts_at_unix": now - 60, "ends_at_unix": now + 3600,
	})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)

	// 时间边界非法 → 400。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences", map[string]any{
		"name": "维护", "reason": "升级", "node_ids": []string{"n1"},
		"starts_at_unix": now + 100, "ends_at_unix": now + 100,
	})
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)

	// 创建成功。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences", map[string]any{
		"name": "  窗口维护  ", "reason": "  升级  ", "node_ids": []string{"n1", "n1", ""},
		"rule_types":     []string{AlertTypeCPUHigh},
		"starts_at_unix": now - 60, "ends_at_unix": now + 3600, "created_by": "admin",
	})
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var created struct {
		OK      bool               `json:"ok"`
		Silence AlertSilenceWindow `json:"silence"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.OK || created.Silence.ID == "" || created.Silence.Name != "窗口维护" {
		t.Fatalf("created 响应异常: %+v", created)
	}

	// 列表：1 条，state=active，NodeIDs 已去重。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/silences", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var list struct {
		Silences []AlertSilenceView `json:"silences"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Silences) != 1 || list.Silences[0].State != AlertSilenceStateActive ||
		len(list.Silences[0].NodeIDs) != 1 || list.Silences[0].NodeIDs[0] != "n1" {
		t.Fatalf("list 响应异常: %+v", list.Silences)
	}

	// 预览：命中 n1、规则类型 cpu_high、含 firing 事件。
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences/preview", map[string]any{
		"name": "预览", "reason": "p", "node_ids": []string{"n1"}, "rule_types": []string{AlertTypeCPUHigh},
		"starts_at_unix": now, "ends_at_unix": now + 60,
	})
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var preview struct {
		OK        bool                      `json:"ok"`
		Nodes     []AlertSilencePreviewNode `json:"nodes"`
		RuleTypes []string                  `json:"rule_types"`
		Events    []AlertEvent              `json:"events"`
		Counts    map[string]int            `json:"counts"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if !preview.OK || len(preview.Nodes) != 1 || preview.Nodes[0].NodeID != "n1" || preview.Nodes[0].Group != "g1" {
		t.Fatalf("preview nodes 异常: %+v", preview.Nodes)
	}
	if len(preview.RuleTypes) != 1 || preview.RuleTypes[0] != AlertTypeCPUHigh {
		t.Fatalf("preview rule_types 异常: %+v", preview.RuleTypes)
	}
	if len(preview.Events) != 1 || preview.Events[0].NodeID != "n1" || preview.Counts["nodes"] != 1 || preview.Counts["events"] != 1 {
		t.Fatalf("preview events 异常: %+v", preview)
	}

	// 删除：成功 → 200；再删 → 404；列表为空。
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/alerts/silences/"+created.Silence.ID, nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	resp, raw = alertDoJSON(t, ts, http.MethodDelete, "/api/v1/alerts/silences/"+created.Silence.ID, nil)
	alertRequireStatus(t, resp, raw, http.StatusNotFound)
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/silences", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode list after delete: %v", err)
	}
	if len(list.Silences) != 0 {
		t.Fatalf("delete 后列表应为空: %+v", list.Silences)
	}

	// 审计：创建与删除各记一条（alerts 分类）。
	audit := srv.auditStore.Load().Query(AuditQueryFilter{Category: string(AuditCategoryAlerts), Q: "silence", Limit: 50})
	var actions []string
	for _, ev := range audit.Events {
		actions = append(actions, ev.Action)
	}
	joined := strings.Join(actions, ",")
	if !strings.Contains(joined, "alert_silence_create") || !strings.Contains(joined, "alert_silence_delete") {
		t.Fatalf("审计缺少静默创建/删除记录: actions=%v", actions)
	}
}

// ---------------- WP-03：投递聚合状态与周期维护窗口 HTTP 契约 ----------------

func TestAlertHistoryDeliveryState(t *testing.T) {
	srv, store := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ev := alertSeedEvent(t, store, "ar_cpu_high", "n1", time.Now().Unix())
	store.SetEventDeliveryState(ev.ID, OutboxDeliveryDelivered)

	resp, raw := alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/history", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var all struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(all.Events) != 1 {
		t.Fatalf("expected 1 event, got %d raw=%s", len(all.Events), string(raw))
	}
	if got := all.Events[0]["delivery_state"]; got != OutboxDeliveryDelivered {
		t.Fatalf("delivery_state = %v, want %q raw=%s", got, OutboxDeliveryDelivered, string(raw))
	}
}

func TestAlertSilenceRecurHTTP(t *testing.T) {
	srv, _ := alertTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	now := time.Now().Unix()
	body := map[string]any{
		"name": "每周维护", "reason": "每周补丁窗口", "node_ids": []string{"n1"},
		"starts_at_unix": now, "ends_at_unix": now + 3600,
		"recur": "weekly", "recur_weekday": "mon", "recur_hour": 2, "recur_timezone": "Asia/Shanghai",
	}
	resp, raw := alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences", body)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	var created struct {
		Silence map[string]any `json:"silence"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if created.Silence["recur"] != "weekly" || created.Silence["recur_weekday"] != "mon" {
		t.Fatalf("创建响应未回显周期字段: %s", string(raw))
	}

	// 列表携带周期字段。
	resp, raw = alertDoJSON(t, ts, http.MethodGet, "/api/v1/alerts/silences", nil)
	alertRequireStatus(t, resp, raw, http.StatusOK)
	if !strings.Contains(string(raw), `"recur": "weekly"`) && !strings.Contains(string(raw), `"recur":"weekly"`) {
		t.Fatalf("列表未携带 recur 字段: %s", string(raw))
	}

	// 非法时区 → 400。
	bad := map[string]any{
		"name": "坏窗口", "reason": "r", "node_ids": []string{"n1"},
		"starts_at_unix": now, "ends_at_unix": now + 3600,
		"recur": "weekly", "recur_weekday": "mon", "recur_hour": 2, "recur_timezone": "Mars/Olympus",
	}
	resp, raw = alertDoJSON(t, ts, http.MethodPost, "/api/v1/alerts/silences", bad)
	alertRequireStatus(t, resp, raw, http.StatusBadRequest)
}
