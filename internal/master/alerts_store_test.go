package master

// AlertStore 持久化存储测试：覆盖默认规则种子/幂等、规则校验、事件生命周期与裁剪、
// Webhook 凭据留空语义与脱敏零泄露、以及 -race 并发读写。

import (
	"encoding/json"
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
	if len(rules) != 7 {
		t.Fatalf("默认规则数量 = %d, 期望 7", len(rules))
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
	if len(saved) != 7 {
		t.Fatalf("持久化规则数量 = %d, 期望 7", len(saved))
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
	if len(rules) != 7 {
		t.Fatalf("重复初始化后规则数量 = %d, 期望 7（幂等失败）", len(rules))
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
	if len(st.ListRules()) != 7 {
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
	// 新增事件在未满上限时延迟落盘，Close 兑现后再重载。
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := newAlertStore(dir)
	if err != nil {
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
	if n := len(st.ListRules()); n != 7 {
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
	if n := len(st.ListRules()); n != 8 {
		t.Fatalf("替换后规则数量 = %d, 期望 8", n)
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
	// acked 后同 (rule,node) 可再次触发新事件（去重只对 firing 生效）。
	if _, isNew, err = st.TriggerEvent(rule, "n1", "host1", "CPU 过高", "99%", 300); err != nil || !isNew {
		t.Fatalf("acked 后应可新建事件: isNew=%v err=%v", isNew, err)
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

	// 节点级联删除：n1 下现有 ev（acked）+ 重触发事件，共 2 条。
	n := st.DeleteNodeEvents("n1")
	if n != 2 {
		t.Fatalf("DeleteNodeEvents(n1) = %d, 期望 2", n)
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
					st.TriggerEvent(rules[0], nodeID, nodeID, "离线", "d", int64(i))
				case 1:
					st.TriggerEvent(rules[1], fmt.Sprintf("cp-%d-%d", g, i), "h", "cpu", "d", int64(i))
				case 2:
					st.ListEvents("")
				case 3:
					st.ListRules()
					st.ListWebhookViews()
				case 4:
					st.UpsertRule(AlertRule{Name: fmt.Sprintf("并发规则-%d-%d", g, i), Type: rules[2].Type, Severity: SeverityWarning})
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
