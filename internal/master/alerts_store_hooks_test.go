package master

// AlertStore 持久化钩子错误分支单测：注入 persistRulesFn/persistEventsFn 失败，
// 验证「落盘失败必回滚内存」红线与各写路径的错误传播。纯内存 + 钩子，无磁盘依赖。

import (
	"errors"
	"testing"
)

func TestAlertStorePersistHookFailuresRollback(t *testing.T) {
	st, err := newAlertStore("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// 规则持久化失败：UpsertRule 报错且内存回滚。
	st.persistRulesFn = func([]AlertRule) error { return errors.New("disk full") }
	if _, err := st.UpsertRule(AlertRule{Name: "x", Type: AlertTypeCPUHigh}); err == nil {
		t.Fatal("expected rule persist failure")
	}
	for _, r := range st.ListRules() {
		if r.Name == "x" {
			t.Fatal("rule not rolled back after persist failure")
		}
	}
	st.persistRulesFn = nil

	// 事件持久化失败：TriggerEvent 报错且不留事件。
	st.persistEventsFn = func([]AlertEvent) error { return errors.New("io error") }
	rule := st.ListRules()[0]
	if _, _, err := st.TriggerEvent(rule, "n1", "host", "t", "d", 1000); err == nil {
		t.Fatal("expected event persist failure")
	}
	if events, firing := st.ListEvents(AlertStatusFiring); firing != 0 || len(events) != 0 {
		t.Fatalf("event not rolled back: firing=%d len=%d", firing, len(events))
	}

	// Webhook 持久化失败：UpsertWebhook 报错且不留配置。
	st.persistWebhooksFn = func([]WebhookTarget) error { return errors.New("io error") }
	if _, err := st.UpsertWebhook(WebhookTarget{Name: "w", Kind: WebhookKindGeneric, URL: "https://example.com/hook"}); err == nil {
		t.Fatal("expected webhook persist failure")
	}
	if hooks := st.ListWebhooksInternal(); len(hooks) != 0 {
		t.Fatalf("webhook not rolled back: %+v", hooks)
	}
	st.persistWebhooksFn = nil

	// 钩子成功路径：恢复后写入正常。
	st.persistEventsFn = nil
	if _, _, err := st.TriggerEvent(rule, "n1", "host", "t", "d", 1000); err != nil {
		t.Fatalf("trigger after restoring hook: %v", err)
	}
}

func TestAlertStoreClosedRejectsAllWriters(t *testing.T) {
	st, err := newAlertStore("")
	if err != nil {
		t.Fatal(err)
	}
	rule := st.ListRules()[0]
	if _, _, err := st.TriggerEvent(rule, "n1", "host", "t", "d", 1000); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	writers := map[string]func() error{
		"UpsertRule":        func() error { _, err := st.UpsertRule(AlertRule{Name: "x", Type: AlertTypeCPUHigh}); return err },
		"TriggerEvent":      func() error { _, _, err := st.TriggerEvent(rule, "n2", "host", "t", "d", 2000); return err },
		"ResolveByRuleNode": func() error { return st.ResolveByRuleNode(rule.ID, "n1") },
		"AckEvent": func() error {
			events, _ := st.ListEvents(AlertStatusFiring)
			if len(events) == 0 {
				return nil
			}
			return st.AckEvent(events[0].ID)
		},
		"UpsertWebhook": func() error {
			_, err := st.UpsertWebhook(WebhookTarget{Name: "w", Kind: WebhookKindGeneric, URL: "https://example.com/hook"})
			return err
		},
		"DeleteWebhook": func() error { return st.DeleteWebhook("missing") },
	}
	for name, fn := range writers {
		if err := fn(); err == nil {
			t.Errorf("%s on closed store must fail", name)
		}
	}
	// DeleteNodeEvents 无 error 返回：关闭后必须返回 0 且不动内存。
	if got := st.DeleteNodeEvents("n1"); got != 0 {
		t.Errorf("DeleteNodeEvents on closed store = %d, want 0", got)
	}
	if events, _ := st.ListEvents(AlertStatusFiring); len(events) == 0 {
		t.Error("closed store must not delete events")
	}
}
