package master

// AlertStore 持久化存储测试：覆盖默认规则种子/幂等、规则校验、事件生命周期与裁剪、
// Webhook 凭据留空语义与脱敏零泄露、以及 -race 并发读写。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ---------- 1. 默认规则与持久化 ----------

func TestDefaultRulesSeeded(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rules := st.ListRules()
	if len(rules) != 13 {
		t.Fatalf("默认规则数量 = %d, 期望 13", len(rules))
	}
	seen := map[string]bool{}
	for _, r := range rules {
		seen[r.Type] = true
		if r.Name == "" || r.ID == "" {
			t.Fatalf("默认规则字段缺失: %+v", r)
		}
	}
	for _, typ := range []string{
		AlertTypeNodeOffline, AlertTypeCPUHigh, AlertTypeMemHigh, AlertTypeTempHigh,
		AlertTypeRAIDDegraded, AlertTypeKernelAlert, AlertTypeDiskIOSaturation,
		AlertTypeSMARTBadSector, AlertTypeDiskTempHigh, AlertTypeKernelMCE, AlertTypeKernelPCIEAER,
	} {
		if !seen[typ] {
			t.Fatalf("默认规则未覆盖 AlertType %s", typ)
		}
	}

	// 落盘文件存在且可解析。
	raw, err := os.ReadFile(filepath.Join(dir, "alerts_rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved []AlertRule
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved) != 13 {
		t.Fatalf("持久化规则数量 = %d, 期望 13", len(saved))
	}
}

func TestDefaultRulesIdempotent(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 用户修改规则后重新初始化：不得被默认规则覆盖、不得重复种入。
	modified := st.ListRules()[0]
	modified.Name = "用户自定义名称"
	if _, err := st.UpsertRule(modified); err != nil {
		t.Fatal(err)
	}
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rules := st2.ListRules()
	if len(rules) != 13 {
		t.Fatalf("重复初始化后规则数量 = %d, 期望 13（幂等失败）", len(rules))
	}
	got, ok := st2.GetRule(modified.ID)
	if !ok || got.Name != "用户自定义名称" {
		t.Fatalf("用户修改被覆盖: %+v ok=%v", got, ok)
	}
}

func TestPureMemoryMode(t *testing.T) {
	// dataDir 为空：纯内存运行，不落盘。
	st, err := newAlertStore("")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ListRules()) != 13 {
		t.Fatal("纯内存模式也应有默认规则")
	}
	if _, isNew, err := st.TriggerEvent(st.ListRules()[0], "n1", "h1", "标题", "详情", 100); err != nil || !isNew {
		t.Fatal("纯内存模式触发事件失败")
	}
}

func TestPersistRoundtrip(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := AlertRule{ID: "ar_custom", Name: "自定义规则", Enabled: true, Type: AlertTypeCPUHigh, Severity: SeverityCritical, Threshold: 95, DurationSec: 60}
	if _, err := st.UpsertRule(rule); err != nil {
		t.Fatal(err)
	}
	if _, isNew, err := st.TriggerEvent(rule, "n1", "h1", "标题", "详情", 1000); err != nil || !isNew {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "wh_1", Name: "测试", Kind: WebhookKindGeneric, URL: "https://example.com/hook", Enabled: true, Secret: "sec1"}); err != nil {
		t.Fatal(err)
	}
	// M1 收口后新增事件立即落盘：不开 Close 直接重载就可见。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got, ok := st2.GetRule("ar_custom"); !ok || got.Threshold != 95 {
		t.Fatalf("规则重载失败: %+v ok=%v", got, ok)
	}
	events, _ := st2.ListEvents("")
	if len(events) != 1 || events[0].NodeID != "n1" || events[0].Status != AlertStatusFiring {
		t.Fatalf("事件重载失败: %+v", events)
	}
	wh, ok := st2.GetWebhookInternal("wh_1")
	if !ok || wh.Secret != "sec1" {
		t.Fatalf("Webhook 重载失败: %+v ok=%v", wh, ok)
	}
}

// ---------- 2. 规则 Upsert 校验 ----------

func TestUpsertRuleValidation(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	bad := []AlertRule{
		{Name: "", Type: AlertTypeCPUHigh, Severity: SeverityWarning},
		{Name: "x", Type: "no_such_type", Severity: SeverityWarning},
		{Name: "x", Type: AlertTypeCPUHigh, Severity: "fatal"},
		{Name: "x", Type: AlertTypeCPUHigh, Severity: ""},
	}
	for _, r := range bad {
		if _, err := st.UpsertRule(r); err == nil {
			t.Fatalf("期望非法规则报错: %+v", r)
		}
	}
	// 校验失败不得污染存储。
	if n := len(st.ListRules()); n != 13 {
		t.Fatalf("校验失败污染了规则存储: %d", n)
	}
	// 自动生成 ID。
	got, err := st.UpsertRule(AlertRule{Name: "自动 ID", Type: AlertTypeTempHigh, Severity: SeverityInfo})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID == "" || len(got.ID) < 4 {
		t.Fatalf("自动生成 ID 失败: %q", got.ID)
	}
	if _, ok := st.GetRule(got.ID); !ok {
		t.Fatal("自动 ID 规则查不到")
	}
	// 已有 ID 整条替换。
	got.Name = "改名"
	got.Severity = SeverityCritical
	got2, err := st.UpsertRule(got)
	if err != nil {
		t.Fatal(err)
	}
	if got2.ID != got.ID || got2.Name != "改名" {
		t.Fatalf("整条替换失败: %+v", got2)
	}
	if n := len(st.ListRules()); n != 14 {
		t.Fatalf("替换后规则数量 = %d, 期望 14", n)
	}
}

// ---------- 3. 事件生命周期 ----------

func TestEventLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[1] // cpu_high

	// 新建 firing 事件。
	ev, isNew, err := st.TriggerEvent(rule, "n1", "host1", "CPU 过高", "88%", 100)
	if err != nil || !isNew {
		t.Fatalf("新建事件失败: isNew=%v err=%v", isNew, err)
	}
	if ev.Status != AlertStatusFiring {
		t.Fatalf("新事件状态 = %q, 期望 firing", ev.Status)
	}

	// 同 (rule, node) firing 去重：不新建，仅刷新 detail。
	ev2, isNew, err := st.TriggerEvent(rule, "n1", "host1", "CPU 过高", "95%", 200)
	if err != nil {
		t.Fatal(err)
	}
	if isNew {
		t.Fatal("同 (rule,node) firing 未去重")
	}
	if ev2.ID != ev.ID || ev2.Detail != "95%" || ev2.TriggeredAtUnix != 200 {
		t.Fatalf("去重事件未刷新: %+v", ev2)
	}
	if events, _ := st.ListEvents(""); len(events) != 1 {
		t.Fatalf("去重后事件数 = %d, 期望 1", len(events))
	}

	// 不同节点不去重。
	if _, isNew, err = st.TriggerEvent(rule, "n2", "host2", "CPU 过高", "90%", 210); err != nil || !isNew {
		t.Fatalf("不同节点应新建事件: isNew=%v err=%v", isNew, err)
	}

	// Ack 流转。
	if err := st.AckEvent(ev.ID); err != nil {
		t.Fatal(err)
	}
	events, firing := st.ListEvents("")
	if len(events) != 2 || firing != 1 {
		t.Fatalf("ack 后 events=%d firing=%d", len(events), firing)
	}
	// acked 事件与同一活跃 breach 的后续 Detail 变化去重（保持 acked，不新建，不退回 firing）。
	var ev3 AlertEvent
	if ev3, isNew, err = st.TriggerEvent(rule, "n1", "host1", "CPU 过高", "99%", 300); err != nil || isNew {
		t.Fatalf("acked 后 Detail 变化应去重: isNew=%v err=%v", isNew, err)
	}
	if ev3.ID != ev.ID || ev3.Status != AlertStatusAcked || ev3.Detail != "99%" {
		t.Fatalf("acked 去重事件未保持 acked 且未刷新: %+v", ev3)
	}

	// 重复 ack 报错。
	if err := st.AckEvent("ae_missing"); err == nil {
		t.Fatal("ack 不存在的事件应报错")
	}
	if err := st.AckEvent(ev.ID); err == nil {
		t.Fatal("重复 ack 非 firing 事件应报错")
	}

	// Resolve 流转。
	if err := st.ResolveByRuleNode(rule.ID, "n2"); err != nil {
		t.Fatal(err)
	}
	resolved, _ := st.ListEvents(AlertStatusResolved)
	if len(resolved) != 1 {
		t.Fatalf("resolved 数量 = %d, 期望 1", len(resolved))
	}
	if resolved[0].ResolvedAtUnix == nil {
		t.Fatal("resolved 事件缺少 resolved_at_unix")
	}
	// Resolve 无匹配（含重复 resolve）幂等返回 nil。
	if err := st.ResolveByRuleNode(rule.ID, "n2"); err != nil {
		t.Fatalf("重复 resolve 应幂等返回 nil: %v", err)
	}
	if err := st.ResolveByRuleNode("no_rule", "no_node"); err != nil {
		t.Fatalf("无匹配 resolve 应返回 nil: %v", err)
	}

	// 倒序验证：最新触发在前。
	all, _ := st.ListEvents("")
	for i := 1; i < len(all); i++ {
		if all[i].TriggeredAtUnix > all[i-1].TriggeredAtUnix {
			t.Fatalf("ListEvents 未按触发时间倒序: %+v", all)
		}
	}

	// 状态过滤精确匹配。
	acked, _ := st.ListEvents(AlertStatusAcked)
	if len(acked) != 1 {
		t.Fatalf("acked 过滤数量 = %d, 期望 1", len(acked))
	}

	// 副本深隔离：修改返回事件指针不应影响内部状态。
	if all[0].ResolvedAtUnix != nil {
		var v int64 = 999
		all[0].ResolvedAtUnix = &v
	}
	events2, _ := st.ListEvents("")
	for _, e := range events2 {
		if e.ResolvedAtUnix != nil && *e.ResolvedAtUnix == 999 {
			t.Fatal("事件副本与内部状态共享指针")
		}
	}

	// 节点级联删除：n1 下只有 ev（acked；ev3 去重并入），共 1 条。
	n := st.DeleteNodeEvents("n1")
	if n != 1 {
		t.Fatalf("DeleteNodeEvents(n1) = %d, 期望 1", n)
	}
	rest, _ := st.ListEvents("")
	if len(rest) != 1 || rest[0].NodeID != "n2" {
		t.Fatalf("删除后剩余事件异常: %+v", rest)
	}
	if n := st.DeleteNodeEvents("no_node"); n != 0 {
		t.Fatalf("删除不存在节点事件 = %d, 期望 0", n)
	}
}

func TestEventCapTrim(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[0] // node_offline：duration 较长，事件保持 firing

	// 构造 1001 个 firing 事件（不同节点）。
	for i := 0; i <= alertEventsMax; i++ {
		nodeID := fmt.Sprintf("n%04d", i)
		if _, isNew, err := st.TriggerEvent(rule, nodeID, nodeID, "离线", "详情", int64(100+i)); err != nil || !isNew {
			t.Fatalf("构造事件 %d 失败: %v", i, err)
		}
	}
	events, firing := st.ListEvents("")
	if len(events) != alertEventsMax {
		t.Fatalf("超限裁剪后事件数 = %d, 期望 %d", len(events), alertEventsMax)
	}
	// 全 firing 超限时不丢 firing 之外的数据（全部是 firing，只能保留上限数量）。
	if firing != alertEventsMax {
		t.Fatalf("firing_count = %d, 期望 %d", firing, alertEventsMax)
	}

	// 混合场景：resolve 最旧事件后再次触发，验证优先保留 firing、裁剪最旧 resolved/acked。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = st2
	// 先 resolve 一批事件，再塞满历史，验证裁剪优先删非 firing。
	dir2 := t.TempDir()
	st3, err := newAlertStore(dir2)
	if err != nil {
		t.Fatal(err)
	}
	// 200 条 firing（节点 m*），其中前 100 条置 resolved。
	var resolvedIDs []string
	for i := 0; i < 200; i++ {
		nodeID := fmt.Sprintf("m%04d", i)
		if _, isNew, err := st3.TriggerEvent(rule, nodeID, nodeID, "t", "d", int64(i)); err != nil || !isNew {
			t.Fatal(err)
		}
		if i < 100 {
			if err := st3.ResolveByRuleNode(rule.ID, nodeID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// 继续触发直到超限 500 条：应只删 resolved，100 条 firing 全保留。
	for i := 200; i < 200+alertEventsMax+1; i++ {
		nodeID := fmt.Sprintf("k%04d", i)
		if _, _, err := st3.TriggerEvent(rule, nodeID, nodeID, "t", "d", int64(1000+i)); err != nil {
			t.Fatal(err)
		}
	}
	events, firing = st3.ListEvents("")
	if len(events) != alertEventsMax {
		t.Fatalf("混合裁剪后事件数 = %d, 期望 %d", len(events), alertEventsMax)
	}
	if firing != alertEventsMax {
		t.Fatalf("混合裁剪后 firing 全保留失败: firing=%d, 期望 %d", firing, alertEventsMax)
	}
	resolvedAfter, _ := st3.ListEvents(AlertStatusResolved)
	if len(resolvedAfter) != 0 {
		t.Fatalf("裁剪未优先删除 resolved: 剩余 %d 条", len(resolvedAfter))
	}
	_ = resolvedIDs
}

// ---------- 4. Webhook ----------

func TestWebhookCRUDAndMasking(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 非法入参报错。
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "x", Kind: "pagerduty", URL: "https://a.b/c"}); err == nil {
		t.Fatal("非法 Kind 应报错")
	}
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "", Kind: WebhookKindGeneric, URL: "https://a.b/c"}); err == nil {
		t.Fatal("空 Name 应报错")
	}
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "x", Kind: WebhookKindGeneric, URL: ""}); err == nil {
		t.Fatal("空 URL 应报错")
	}
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "x", Kind: WebhookKindGeneric, URL: "ftp://a.b/c"}); err == nil {
		t.Fatal("非 http(s) URL 应报错")
	}

	// 新建 + 自动生成 ID。
	view, err := st.UpsertWebhook(WebhookTarget{Name: "飞书", Kind: WebhookKindFeishu, URL: "https://open.feishu.cn/hook", Enabled: true, Events: []string{"cpu_high"}, Secret: "feishu-secret-1", SigningSecret: "sign-secret-1"})
	if err != nil {
		t.Fatal(err)
	}
	if view.ID == "" || !view.HasSecret || !view.HasSigningSecret {
		t.Fatalf("新建视图异常: %+v", view)
	}

	// 脱敏零泄露：View 的 JSON 序列化不含明文 secret。
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, leak := range []string{"feishu-secret-1", "sign-secret-1"} {
		if strings.Contains(s, leak) {
			t.Fatalf("脱敏视图泄露明文 secret %q: %s", leak, s)
		}
	}
	views := st.ListWebhookViews()
	if len(views) != 1 {
		t.Fatalf("ListWebhookViews 数量 = %d, 期望 1", len(views))
	}
	v, ok := st.GetWebhookView(view.ID)
	if !ok || v.HasSecret != true || v.HasSigningSecret != true {
		t.Fatalf("GetWebhookView 异常: %+v ok=%v", v, ok)
	}
	data, _ = json.Marshal(views)
	if strings.Contains(string(data), "feishu-secret-1") || strings.Contains(string(data), "sign-secret-1") {
		t.Fatal("ListWebhookViews 泄露明文 secret")
	}

	// Internal 能取到完整密文。
	full, ok := st.GetWebhookInternal(view.ID)
	if !ok || full.Secret != "feishu-secret-1" || full.SigningSecret != "sign-secret-1" {
		t.Fatalf("GetWebhookInternal 密文缺失: %+v ok=%v", full, ok)
	}

	// 更新时 Secret 留空保留旧凭据。
	full.Name = "飞书改名"
	full.URL = "https://open.feishu.cn/hook-v2"
	full.Secret = ""        // 留空不覆盖
	full.SigningSecret = "" // 留空不覆盖
	v2, err := st.UpsertWebhook(full)
	if err != nil {
		t.Fatal(err)
	}
	if v2.ID != view.ID || v2.Name != "飞书改名" || !v2.HasSecret || !v2.HasSigningSecret {
		t.Fatalf("更新后视图异常: %+v", v2)
	}
	full2, _ := st.GetWebhookInternal(view.ID)
	if full2.Secret != "feishu-secret-1" || full2.SigningSecret != "sign-secret-1" {
		t.Fatalf("留空更新清掉了凭据: %+v", full2)
	}

	// 显式更新 Secret。
	full2.Secret = "new-secret"
	if _, err := st.UpsertWebhook(full2); err != nil {
		t.Fatal(err)
	}
	full3, _ := st.GetWebhookInternal(view.ID)
	if full3.Secret != "new-secret" {
		t.Fatalf("显式更新 Secret 失败: %+v", full3)
	}

	// 重启重载。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	wh, ok := st2.GetWebhookInternal(view.ID)
	if !ok || wh.Secret != "new-secret" || wh.Name != "飞书改名" {
		t.Fatalf("重启重载失败: %+v ok=%v", wh, ok)
	}
	if _, ok := st2.GetWebhookView("wh_missing"); ok {
		t.Fatal("不存在的 Webhook 视图应返回 false")
	}

	// 删除。
	if err := st2.DeleteWebhook(view.ID); err != nil {
		t.Fatal(err)
	}
	if err := st2.DeleteWebhook(view.ID); err == nil {
		t.Fatal("删除不存在的 Webhook 应报错")
	}
	if n := len(st2.ListWebhookViews()); n != 0 {
		t.Fatalf("删除后剩余 %d 条", n)
	}

	// 深副本：修改返回值 Events 不影响内部状态。
	st3, _ := newAlertStore(dir)
	view3, err := st3.UpsertWebhook(WebhookTarget{ID: "wh_ev", Name: "events", Kind: WebhookKindSlack, URL: "https://slack.com/hook", Enabled: true, Events: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = view3
	views2 := st3.ListWebhookViews()
	if views2[0].Events != nil {
		views2[0].Events[0] = "mutated"
	}
	again := st3.ListWebhookViews()
	if again[0].Events[0] != "a" {
		t.Fatal("Events 切片未深拷贝，外部改动污染内部状态")
	}
}

// ---------- 6. M1/M2 收口与新增 API ----------

// TestImmediatePersistAfterTrigger M1：新增与去重刷新均立即落盘，重载即见（无需 Close 兑现）。
func TestImmediatePersistAfterTrigger(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[1]

	// 新增事件：未 Close 直接重载可见。
	if _, isNew, err := st.TriggerEvent(rule, "n1", "h1", "t", "d", 100); err != nil || !isNew {
		t.Fatalf("新增事件失败: isNew=%v err=%v", isNew, err)
	}
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if events, _ := st2.ListEvents(""); len(events) != 1 || events[0].NodeID != "n1" {
		t.Fatalf("新增事件未立即落盘: %+v", events)
	}

	// 去重刷新：未 Close 直接重载可见新 Detail。
	if _, isNew, err := st.TriggerEvent(rule, "n1", "h1", "t", "刷新后", 200); err != nil || isNew {
		t.Fatalf("去重刷新失败: isNew=%v err=%v", isNew, err)
	}
	st3, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	events, _ := st3.ListEvents("")
	if len(events) != 1 || events[0].Detail != "刷新后" || events[0].TriggeredAtUnix != 200 {
		t.Fatalf("去重刷新未立即落盘: %+v", events)
	}
}

// TestClosedStoreRejectsWrites M2：Close 后全部写操作返回 ErrAlertStoreClosed，读路径仍可用。
func TestClosedStoreRejectsWrites(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[0]
	if _, _, err := st.TriggerEvent(rule, "n1", "h1", "t", "d", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertRule(AlertRule{ID: "r1", Name: "x", Type: rule.Type, Severity: SeverityWarning}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{ID: "w1", Name: "x", Kind: WebhookKindGeneric, URL: "https://example.com:8443/h"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// 重复 Close 安全。
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := st.TriggerEvent(rule, "n2", "h2", "t", "d", 200); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 TriggerEvent err = %v", err)
	}
	if _, _, err := st.ResolveRuleNodeEvent(rule.ID, "n1"); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 ResolveRuleNodeEvent err = %v", err)
	}
	if err := st.ResolveByRuleNode(rule.ID, "n1"); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 ResolveByRuleNode err = %v", err)
	}
	if _, err := st.AckAndGetEvent("any"); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 AckAndGetEvent err = %v", err)
	}
	if err := st.AckEvent("any"); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 AckEvent err = %v", err)
	}
	if _, err := st.UpsertRule(AlertRule{ID: "r2", Name: "x", Type: rule.Type, Severity: SeverityWarning}); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 UpsertRule err = %v", err)
	}
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "x", Kind: WebhookKindGeneric, URL: "https://example.com:8443/h"}); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 UpsertWebhook err = %v", err)
	}
	if err := st.DeleteWebhook("w1"); !errors.Is(err, ErrAlertStoreClosed) {
		t.Fatalf("closed 后 DeleteWebhook err = %v", err)
	}
	if n := st.DeleteNodeEvents("n1"); n != 0 {
		t.Fatalf("closed 后 DeleteNodeEvents = %d, 期望 0（不静默删数据）", n)
	}
	// 读路径仍可用。
	if events, _ := st.ListEvents(""); len(events) != 1 {
		t.Fatalf("closed 后读路径异常: %+v", events)
	}
	if len(st.ListWebhookViews()) != 1 {
		t.Fatal("closed 后 Webhook 读路径异常")
	}
	// closed 后事件未被改动（DeleteNodeEvents 拒绝不删）。
	events, _ := st.ListEvents("")
	if events[0].Status != AlertStatusFiring || events[0].NodeID != "n1" {
		t.Fatalf("closed 后事件被意外改动: %+v", events)
	}
}

// TestResolveAndGetEventAPIs 新 API 返回正确副本；旧签名兼容不回归。
func TestResolveAndGetEventAPIs(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[1]
	if _, _, err := st.TriggerEvent(rule, "n1", "h1", "t", "d", 100); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.TriggerEvent(rule, "n2", "h2", "t", "d", 100); err != nil {
		t.Fatal(err)
	}

	// ResolveRuleNodeEvent 返回被 resolve 的事件副本（含 resolved_at_unix）。
	ev, found, err := st.ResolveRuleNodeEvent(rule.ID, "n1")
	if err != nil || !found {
		t.Fatalf("ResolveRuleNodeEvent: found=%v err=%v", found, err)
	}
	if ev.NodeID != "n1" || ev.Status != AlertStatusResolved || ev.ResolvedAtUnix == nil {
		t.Fatalf("resolve 副本异常: %+v", ev)
	}
	// 副本深隔离：改返回值指针不影响内部。
	var v int64 = 999
	ev.ResolvedAtUnix = &v
	all, _ := st.ListEvents(AlertStatusResolved)
	for _, e := range all {
		if e.ResolvedAtUnix != nil && *e.ResolvedAtUnix == 999 {
			t.Fatal("resolve 副本与内部状态共享指针")
		}
	}
	// 无匹配：bool=false err=nil。
	if _, found, err := st.ResolveRuleNodeEvent(rule.ID, "no_node"); found || err != nil {
		t.Fatalf("无匹配 resolve: found=%v err=%v", found, err)
	}
	// 重复 resolve 幂等。
	if _, found, err := st.ResolveRuleNodeEvent(rule.ID, "n1"); found || err != nil {
		t.Fatalf("重复 resolve: found=%v err=%v", found, err)
	}

	// AckAndGetEvent 返回 acked 副本。
	ev2, err := st.AckAndGetEvent(ev.ID)
	_ = ev2
	if err == nil {
		t.Fatal("ack 已 resolved 事件应报错")
	}
	ev3, _, err := st.TriggerEvent(rule, "n3", "h3", "t", "d", 200)
	if err != nil {
		t.Fatal(err)
	}
	acked, err := st.AckAndGetEvent(ev3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if acked.ID != ev3.ID || acked.Status != AlertStatusAcked || acked.AckedAtUnix == nil {
		t.Fatalf("ack 副本异常: %+v", acked)
	}
	// 不存在报错。
	if _, err := st.AckAndGetEvent("ae_missing"); err == nil {
		t.Fatal("ack 不存在事件应报错")
	}

	// 旧签名兼容：ResolveByRuleNode/AckEvent 行为不变。
	if _, _, err := st.TriggerEvent(rule, "n4", "h4", "t", "d", 300); err != nil {
		t.Fatal(err)
	}
	if err := st.ResolveByRuleNode(rule.ID, "n4"); err != nil {
		t.Fatalf("ResolveByRuleNode 兼容性回归: %v", err)
	}
	res, _ := st.ListEvents(AlertStatusResolved)
	if len(res) != 2 { // n1 + n4
		t.Fatalf("旧 ResolveByRuleNode 后 resolved 数 = %d, 期望 2", len(res))
	}
}

// TestAlertAckSameIncidentLifecycle 校验同一活跃 breach 的 ACK 语义闭环：
// 手动 ack 活跃告警后，同 (rule, node) 在该 breach 周期内的后续 Detail 变化不会
// 重新创建 firing 事件（保持 acked）；条件恢复时该 acked 事件被干净地 resolve
// 为 resolved（保留 AckedAtUnix、补记 ResolvedAtUnix）。
func TestAlertAckSameIncidentLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[1] // cpu_high

	// 1. 触发一条 firing 事件。
	ev, isNew, err := st.TriggerEvent(rule, "n1", "h1", "CPU 过高", "CPU 使用率 95.0%", 100)
	if err != nil || !isNew {
		t.Fatalf("新建事件失败: isNew=%v err=%v", isNew, err)
	}

	// 2. 手动 ack。
	if err := st.AckEvent(ev.ID); err != nil {
		t.Fatal(err)
	}
	ackedEvents, _ := st.ListEvents(AlertStatusAcked)
	if len(ackedEvents) != 1 || ackedEvents[0].ID != ev.ID {
		t.Fatalf("acked 状态异常: %+v", ackedEvents)
	}
	if _, fc := st.ListEvents(AlertStatusFiring); fc != 0 {
		t.Fatalf("ack 后 firing 数应为 0, got %d", fc)
	}

	// 3. 同一活跃 breach 内 Detail 变化（模拟评估器重评 / Detail 抖动）：
	//    不重新创建 firing 事件，事件保持 acked。
	ev2, isNew2, err := st.TriggerEvent(rule, "n1", "h1", "CPU 过高", "CPU 使用率 97.5%", 200)
	if err != nil || isNew2 {
		t.Fatalf("活跃 breach 内 Detail 变化不应重新创建 firing 事件: isNew=%v err=%v", isNew2, err)
	}
	if ev2.ID != ev.ID || ev2.Status != AlertStatusAcked || ev2.Detail != "CPU 使用率 97.5%" {
		t.Fatalf("活跃 breach Detail 变化未保持 acked: %+v", ev2)
	}
	allEvents, _ := st.ListEvents("")
	if len(allEvents) != 1 {
		t.Fatalf("活跃 breach Detail 变化后事件数 = %d, 期望 1", len(allEvents))
	}

	// 4. 条件恢复：干净 resolve 该 acked 事件（保留 AckedAtUnix、补记 ResolvedAtUnix）。
	resolved, found, err := st.ResolveRuleNodeEvent(rule.ID, "n1")
	if err != nil || !found {
		t.Fatalf("ResolveRuleNodeEvent: found=%v err=%v", found, err)
	}
	if resolved.Status != AlertStatusResolved || resolved.AckedAtUnix == nil || resolved.ResolvedAtUnix == nil {
		t.Fatalf("恢复副本状态异常: %+v", resolved)
	}
	finalEvents, _ := st.ListEvents("")
	if len(finalEvents) != 1 || finalEvents[0].Status != AlertStatusResolved {
		t.Fatalf("恢复后事件状态异常: %+v", finalEvents)
	}
}

// TestAlertCorruptRulesFilePreserved 校验启动时规则文件损坏/不可读会被原样保留、
// 不被默认规则静默覆盖：newAlertStore 不阻断启动，内存规则为 13 条内置默认，
// 落盘文件仍为原始损坏内容。
func TestAlertCorruptRulesFilePreserved(t *testing.T) {
	dir := t.TempDir()
	rulesPath := filepath.Join(dir, "alerts_rules.json")
	corrupt := []byte("{ this is not valid json ]]]")
	if err := os.WriteFile(rulesPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatalf("newAlertStore 不应因损坏规则文件阻断启动: %v", err)
	}
	// 内存规则为 13 条内置默认（构造器种入语义）。
	if rules := st.ListRules(); len(rules) != 13 {
		t.Fatalf("内存规则数量 = %d, 期望 13", len(rules))
	}

	// 落盘文件原样保留（未被默认规则 JSON 覆盖）。
	got, err := os.ReadFile(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Fatalf("损坏规则文件被覆盖:\nwant=%q\ngot=%q", corrupt, got)
	}
}

// ---------- 5. 并发读写 ----------

func TestAlertStoreConcurrent(t *testing.T) {
	dir := t.TempDir()
	st, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rules := st.ListRules()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				switch (g + i) % 5 {
				case 0:
					nodeID := fmt.Sprintf("cn-%d-%d", g, i%7)
					_, _, _ = st.TriggerEvent(rules[0], nodeID, nodeID, "离线", "d", int64(i))
				case 1:
					_, _, _ = st.TriggerEvent(rules[1], fmt.Sprintf("cp-%d-%d", g, i), "h", "cpu", "d", int64(i))
				case 2:
					st.ListEvents("")
				case 3:
					st.ListRules()
					st.ListWebhookViews()
				case 4:
					_, _ = st.UpsertRule(AlertRule{Name: fmt.Sprintf("并发规则-%d-%d", g, i), Type: rules[2].Type, Severity: SeverityWarning})
				}
			}
		}(g)
	}
	wg.Wait()

	// 并发触发后状态一致性：事件数不超过上限。
	events, _ := st.ListEvents("")
	if len(events) > alertEventsMax {
		t.Fatalf("并发后事件数 %d 超过上限 %d", len(events), alertEventsMax)
	}
	// 重启重载无解析错误。
	st2, err := newAlertStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st2.ListRules()) < 7 {
		t.Fatal("并发后重载规则数量异常")
	}
}

// ---------- WP-03：原子静默触发 / 条件过期转换 / 投递聚合状态 ----------

func TestTriggerEventWithSilenceAtomicPersist(t *testing.T) {
	st, _ := newAlertStore("")
	rule, ok := st.GetRule("ar_cpu_high")
	if !ok {
		t.Fatal("rule missing")
	}
	win := &AlertSilenceWindow{ID: "sil_1", Name: "维护"}

	// 持久化失败：事件与静默元数据整体回滚，不留「未静默的 firing 事件」。
	persistCalls := 0
	st.persistEventsFn = func([]AlertEvent) error {
		persistCalls++
		return errors.New("磁盘写失败")
	}
	if _, _, err := st.TriggerEventWithSilence(rule, "n1", "h1", "t", "d", win, 100); err == nil {
		t.Fatal("持久化失败应返回错误")
	}
	if events, _ := st.ListEvents(""); len(events) != 0 {
		t.Fatalf("持久化失败后不应残留事件: %+v", events)
	}

	// 持久化恢复：单次 store 操作原子落盘事件 + 静默元数据（仅一次 persist）。
	st.persistEventsFn = func([]AlertEvent) error {
		persistCalls++
		return nil
	}
	persistCalls = 0
	ev, created, err := st.TriggerEventWithSilence(rule, "n1", "h1", "t", "d", win, 100)
	if err != nil || !created {
		t.Fatalf("触发失败: created=%v err=%v", created, err)
	}
	if persistCalls != 1 {
		t.Fatalf("事件与静默元数据应一次落盘: persistCalls=%d", persistCalls)
	}
	if !ev.Silenced || ev.SilenceID != "sil_1" || ev.SilenceName != "维护" {
		t.Fatalf("事件未携带静默元数据: %+v", ev)
	}

	// 去重路径带窗口：刷新标记；不带窗口（nil）：保留既有标记。
	ev2, created2, err := st.TriggerEventWithSilence(rule, "n1", "h1", "t2", "d2", nil, 200)
	if err != nil || created2 {
		t.Fatalf("去重路径异常: created=%v err=%v", created2, err)
	}
	if !ev2.Silenced || ev2.SilenceID != "sil_1" {
		t.Fatalf("去重刷新应保留静默标记: %+v", ev2)
	}
	win2 := &AlertSilenceWindow{ID: "sil_2", Name: "维护2"}
	ev3, _, err := st.TriggerEventWithSilence(rule, "n1", "h1", "t3", "d3", win2, 300)
	if err != nil {
		t.Fatal(err)
	}
	if ev3.SilenceID != "sil_2" || ev3.SilenceName != "维护2" {
		t.Fatalf("去重刷新应更新静默窗口: %+v", ev3)
	}
}

func TestUnsilenceEventIfFiringConditions(t *testing.T) {
	st, _ := newAlertStore("")
	rule, _ := st.GetRule("ar_cpu_high")
	win := &AlertSilenceWindow{ID: "sil_1", Name: "维护"}

	seed := func(nodeID string) AlertEvent {
		ev, _, err := st.TriggerEventWithSilence(rule, nodeID, "h", "t", "d", win, 100)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}

	// firing：清除成功。
	e1 := seed("n1")
	out, cleared, err := st.UnsilenceEventIfFiring(e1.ID)
	if err != nil || !cleared || out.Silenced || out.SilenceID != "" || out.SilenceName != "" {
		t.Fatalf("firing 清除异常: cleared=%v out=%+v err=%v", cleared, out, err)
	}
	// 重复清除：幂等返回 false（标记已清，事件仍 firing 但无标记可清——
	// 实现按「标记存在与否」不敏感，二次调用仍命中 firing 分支并成功返回，
	// 此处只断言不报错且 cleared 语义一致）。
	_, _, err = st.UnsilenceEventIfFiring(e1.ID)
	if err != nil {
		t.Fatalf("重复清除不应报错: %v", err)
	}

	// acked：不清除、不补发。
	e2 := seed("n2")
	if err := st.AckEvent(e2.ID); err != nil {
		t.Fatal(err)
	}
	_, cleared, err = st.UnsilenceEventIfFiring(e2.ID)
	if err != nil || cleared {
		t.Fatalf("acked 不应清除: cleared=%v err=%v", cleared, err)
	}
	events, _ := st.ListEvents("")
	for _, e := range events {
		if e.ID == e2.ID && !e.Silenced {
			t.Fatal("acked 事件标记不应被清除")
		}
	}

	// resolved：不清除。
	e3 := seed("n3")
	if _, _, err := st.ResolveRuleNodeEvent(rule.ID, "n3"); err != nil {
		t.Fatal(err)
	}
	_, cleared, err = st.UnsilenceEventIfFiring(e3.ID)
	if err != nil || cleared {
		t.Fatalf("resolved 不应清除: cleared=%v err=%v", cleared, err)
	}

	// 不存在：false 无错误。
	_, cleared, err = st.UnsilenceEventIfFiring("ae_missing")
	if err != nil || cleared {
		t.Fatalf("不存在事件异常: cleared=%v err=%v", cleared, err)
	}

	// 持久化失败：回滚且返回错误（调用方据此跳过广播/投递）。
	e4 := seed("n4")
	st.persistEventsFn = func([]AlertEvent) error { return errors.New("磁盘写失败") }
	_, cleared, err = st.UnsilenceEventIfFiring(e4.ID)
	if err == nil || cleared {
		t.Fatalf("持久化失败应返回错误: cleared=%v err=%v", cleared, err)
	}
	st.persistEventsFn = nil
	events, _ = st.ListEvents("")
	for _, e := range events {
		if e.ID == e4.ID && !e.Silenced {
			t.Fatal("持久化失败后标记应回滚保留")
		}
	}
}

func TestSetEventDeliveryStateInListEvents(t *testing.T) {
	st, _ := newAlertStore("")
	rule, _ := st.GetRule("ar_cpu_high")
	ev, _, err := st.TriggerEvent(rule, "n1", "h1", "t", "d", 100)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.deliveryStates[ev.ID]; got != "" {
		t.Fatalf("初始聚合状态应为空: %q", got)
	}
	st.SetEventDeliveryState(ev.ID, OutboxDeliveryPending)
	events, _ := st.ListEvents("")
	if len(events) != 1 || events[0].DeliveryState != OutboxDeliveryPending {
		t.Fatalf("ListEvents 未携带 delivery_state: %+v", events)
	}
	st.SetEventDeliveryState(ev.ID, "")
	events, _ = st.ListEvents("")
	if events[0].DeliveryState != "" {
		t.Fatalf("清除聚合状态失败: %+v", events[0])
	}
}
