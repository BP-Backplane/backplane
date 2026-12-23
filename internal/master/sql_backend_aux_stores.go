// sql_backend_aux_stores.go — AlertStore/AuditStore/webservicesTargetStore 的 SQL 适配（自 sql_backend.go 拆分）。
package master

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---- SQL adapters for AlertStore, AuditStore, webservicesTargetStore ----

func newSQLAlertStore(repo *sqlRepo) (*AlertStore, error) {
	st := &AlertStore{
		persistRulesFn: func(rules []AlertRule) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertRules(ctx, repo.db, rules)
		},
		persistEventsFn: func(events []AlertEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertEvents(ctx, repo.db, events)
		},
		persistWebhooksFn: func(hooks []WebhookTarget) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertWebhooks(ctx, repo.db, hooks)
		},
	}
	// R6-C：SQL 模式同样启用磁盘通知发件箱——newWebhookDispatcher 以
	// filepath.Dir(historyPath) 为数据目录初始化 AlertNotificationOutbox
	// （alerts_outbox.json 落盘），保证重启后待投递记录不丢；规则/事件/
	// Webhook 本体仍由 persistXxxFn 落 SQL，historyPath 仅作 outbox 目录锚点。
	if dd := strings.TrimSpace(repo.dataDir); dd != "" {
		st.historyPath = filepath.Join(dd, "alerts_history.json")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Rules: a successfully queried empty table may seed defaults; a failed
	// query/scan/decode must abort before anything is replaced.
	rRows, err := repo.db.QueryContext(ctx, "SELECT rule_json FROM "+repo.qid(repo.tbl("alert_rules")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_rules 失败: %w", err)
	}
	for rRows.Next() {
		var raw string
		if err := rRows.Scan(&raw); err != nil {
			_ = rRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_rules 行失败: %w", err)
		}
		var r AlertRule
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			_ = rRows.Close()
			return nil, fmt.Errorf("解码 SQL 告警规则失败: %w", err)
		}
		if r.ID == "" {
			_ = rRows.Close()
			return nil, fmt.Errorf("SQL 告警规则行缺少 id")
		}
		st.rules = append(st.rules, r)
	}
	if err := rRows.Err(); err != nil {
		_ = rRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_rules 失败: %w", err)
	}
	_ = rRows.Close()
	if len(st.rules) == 0 {
		st.rules = alertDefaultRules()
		if err := st.persistRulesLocked(); err != nil {
			return nil, err
		}
	} else if merged := mergeMissingBuiltinAlertRules(st.rules, alertDefaultRules()); len(merged) != len(st.rules) {
		// 升级补齐缺失的内置规则（含 S1 AI 规则），保留全部用户已改规则。
		st.rules = merged
		if err := st.persistRulesLocked(); err != nil {
			return nil, err
		}
	}

	// Events
	eRows, err := repo.db.QueryContext(ctx, "SELECT event_json FROM "+repo.qid(repo.tbl("alert_events"))+" ORDER BY fired_at_unix ASC")
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_events 失败: %w", err)
	}
	for eRows.Next() {
		var raw string
		if err := eRows.Scan(&raw); err != nil {
			_ = eRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_events 行失败: %w", err)
		}
		var ev AlertEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			_ = eRows.Close()
			return nil, fmt.Errorf("解码 SQL 告警事件失败: %w", err)
		}
		if ev.ID == "" {
			_ = eRows.Close()
			return nil, fmt.Errorf("SQL 告警事件行缺少 id")
		}
		st.events = append(st.events, ev)
	}
	if err := eRows.Err(); err != nil {
		_ = eRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_events 失败: %w", err)
	}
	_ = eRows.Close()

	// Webhooks
	wRows, err := repo.db.QueryContext(ctx, "SELECT webhook_json FROM "+repo.qid(repo.tbl("alert_webhooks")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_webhooks 失败: %w", err)
	}
	for wRows.Next() {
		var raw string
		if err := wRows.Scan(&raw); err != nil {
			_ = wRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_webhooks 行失败: %w", err)
		}
		var wh WebhookTarget
		if err := json.Unmarshal([]byte(raw), &wh); err != nil {
			_ = wRows.Close()
			return nil, fmt.Errorf("解码 SQL Webhook 失败: %w", err)
		}
		if wh.ID == "" {
			_ = wRows.Close()
			return nil, fmt.Errorf("SQL Webhook 行缺少 id")
		}
		st.webhooks = append(st.webhooks, wh)
	}
	if err := wRows.Err(); err != nil {
		_ = wRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_webhooks 失败: %w", err)
	}
	_ = wRows.Close()

	return st, nil
}

func newSQLAuditStore(repo *sqlRepo) (*AuditStore, error) {
	st := &AuditStore{
		logger: auditDefaultLogger,
		persistEventsFn: func(events []AuditEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAuditEvents(ctx, repo.db, events)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT audit_json FROM "+repo.qid(repo.tbl("audit_events"))+" ORDER BY ts_unix ASC")
	if err != nil {
		return nil, fmt.Errorf("加载 SQL audit_events 失败: %w", err)
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描 SQL audit_events 行失败: %w", err)
		}
		var ev AuditEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解码 SQL 审计事件失败: %w", err)
		}
		if ev.ID == "" {
			_ = rows.Close()
			return nil, fmt.Errorf("SQL 审计事件行缺少 id")
		}
		st.events = append(st.events, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历 SQL audit_events 失败: %w", err)
	}
	_ = rows.Close()
	return st, nil
}

func newSQLWebservicesStore(repo *sqlRepo) (*webservicesTargetStore, error) {
	st := &webservicesTargetStore{
		targets: make(map[string][]protocol.WebSvcTargetConfig),
		persistTargetsFn: func(all map[string][]protocol.WebSvcTargetConfig) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceWebserviceTargets(ctx, repo.db, all)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT node_id, target_json FROM "+repo.qid(repo.tbl("webservices_targets")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL webservices_targets 失败: %w", err)
	}
	for rows.Next() {
		var nid, raw string
		if err := rows.Scan(&nid, &raw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描 SQL webservices_targets 行失败: %w", err)
		}
		var cfg protocol.WebSvcTargetConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解码 SQL Web 服务目标失败: %w", err)
		}
		if cfg.ID == "" {
			_ = rows.Close()
			return nil, fmt.Errorf("SQL Web 服务目标行缺少 id")
		}
		st.targets[nid] = append(st.targets[nid], cfg)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历 SQL webservices_targets 失败: %w", err)
	}
	_ = rows.Close()
	return st, nil
}
