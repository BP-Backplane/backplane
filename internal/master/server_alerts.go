package master

// 告警中心 HTTP API 路由与节点生命周期联动：
//   - 规则 CRUD（PUT 为字段级合并语义，前端只发 {"enabled":false} 也能真正关闭）；
//   - 事件历史查询与 ack；
//   - Webhook 目标 CRUD 与同步连通性探测（响应经脱敏视图，绝不回显明文凭据）；
//   - 节点 meta 更新（广播 host_updated）与节点删除（409 在线防线 + 全缓存级联清理）。
//
// 安全红线：
//   - Webhook 读路径只序列化 WebhookTargetView（结构上无 Secret 字段）；
//     仅 /test 探测在 Master 内部经 GetWebhookInternal 取完整配置投递，响应只回状态码；
//   - 写 Webhook 前 URL 先经 webhookTargetAllowed 预校验（SSRF 拦截，生产默认拒绝回环/私网）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// registerAlertsRoutes 注册告警中心全部 HTTP 路由（由 registerRoutes 统一调用）。
func (s *Server) registerAlertsRoutes(mux *http.ServeMux) {
	// 规则。
	mux.HandleFunc("GET /api/v1/alerts/rules", s.handleListAlertRules)
	mux.HandleFunc("PUT /api/v1/alerts/rules", func(w http.ResponseWriter, r *http.Request) {
		s.handleUpsertAlertRule(w, r, "")
	})
	mux.HandleFunc("PUT /api/v1/alerts/rules/{id}", s.handleUpsertAlertRuleAtPath) // 主路径
	// 事件历史。
	mux.HandleFunc("GET /api/v1/alerts/history", s.handleListAlertEvents)
	mux.HandleFunc("POST /api/v1/alerts/history/{id}/ack", s.handleAckAlertEvent)
	// Webhook 目标。
	mux.HandleFunc("GET /api/v1/alerts/webhooks", s.handleListAlertWebhooks)
	upsertHandler := func(w http.ResponseWriter, r *http.Request, pathID string) {
		s.handleUpsertAlertWebhook(w, r, pathID)
	}
	mux.HandleFunc("PUT /api/v1/alerts/webhooks", func(w http.ResponseWriter, r *http.Request) {
		upsertHandler(w, r, "")
	}) // body 带 id 的兜底路径
	mux.HandleFunc("POST /api/v1/alerts/webhooks", func(w http.ResponseWriter, r *http.Request) {
		upsertHandler(w, r, "")
	}) // 前端兼容 POST 语义
	mux.HandleFunc("PUT /api/v1/alerts/webhooks/{id}", s.handleUpsertAlertWebhookAtPath)
	mux.HandleFunc("DELETE /api/v1/alerts/webhooks/{id}", s.handleDeleteAlertWebhook)
	mux.HandleFunc("POST /api/v1/alerts/webhooks/{id}/test", s.handleTestAlertWebhook)
	// 维护窗口 / 静默。
	mux.HandleFunc("GET /api/v1/alerts/silences", s.handleListAlertSilences)
	mux.HandleFunc("POST /api/v1/alerts/silences", s.handleCreateAlertSilence)
	mux.HandleFunc("POST /api/v1/alerts/silences/preview", s.handlePreviewAlertSilence)
	mux.HandleFunc("DELETE /api/v1/alerts/silences/{id}", s.handleDeleteAlertSilence)
	// 节点生命周期联动。
	mux.HandleFunc("PUT /api/v1/nodes/{id}/meta", s.handleUpdateNodeMeta)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", s.handleDeleteNode)
}

// ---------------- 降级防线 ----------------

// requireAlertStore 返回告警中心就绪状态；未就绪（初始化失败或已 Close 置 nil）时
// 已写 500 响应并返回 false。所有 alertStore 依赖的 handler 首行调用。
// 指针经 atomic.Load 读取（R5-C）：与 Close 的 Swap(nil) 无 data race；
// alertCloseMu 仅用于把「摘指针」与「落盘关闭」的时序约束在 Close 侧，
// handler 读路径无需持锁。
func (s *Server) requireAlertStore(w http.ResponseWriter) (*AlertStore, bool) {
	st := s.alertStore.Load()
	if st == nil {
		writeJSONError(w, http.StatusInternalServerError, "告警存储未初始化或已关闭")
		return nil, false
	}
	return st, true
}

// isAlertStoreClosedErr 区分「存储已关闭」与其他持久化失败，供 handler 选择 500/400。
func isAlertStoreClosedErr(err error) bool {
	return errors.Is(err, ErrAlertStoreClosed)
}

// ---------------- 规则 ----------------

// handleListAlertRules GET /api/v1/alerts/rules → {"rules": []AlertRule}。
func (s *Server) handleListAlertRules(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	rules := st.ListRules()
	if rules == nil {
		rules = []AlertRule{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

// handleUpsertAlertRuleAtPath PUT /api/v1/alerts/rules/{id}：path id 优先，body id 忽略。
func (s *Server) handleUpsertAlertRuleAtPath(w http.ResponseWriter, r *http.Request) {
	s.handleUpsertAlertRule(w, r, r.PathValue("id"))
}

// handleUpsertAlertRule PUT /api/v1/alerts/rules（body 读 id 兜底）。
//
// 合并语义：body 解析为 map[string]json.RawMessage 做字段级检测——只有显式出现的
// 字段才覆盖既有值。这是为了让零值字段（enabled=false、threshold=0）能被真正提交：
// 若解码进带默认值的 struct，JSON 未出现的字段落零值后与「显式传零值」不可区分，
// 前端只发 {"enabled":false} 会把其余字段清零。
func (s *Server) handleUpsertAlertRule(w http.ResponseWriter, r *http.Request, pathID string) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&fields); err != nil {
		writeJSONError(w, http.StatusBadRequest, "规则请求体格式无效")
		return
	}

	id := strings.TrimSpace(pathID)
	if id == "" {
		// 兜底路径：从 body 读 id。
		var idBody struct {
			ID string `json:"id"`
		}
		if raw, present := fields["id"]; present {
			_ = json.Unmarshal(raw, &idBody.ID)
		}
		id = strings.TrimSpace(idBody.ID)
	}
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少规则 ID（路径或请求体二选一）")
		return
	}

	base, found := st.GetRule(id)
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("告警规则 %s 不存在", id))
		return
	}
	merged := base
	// apply 字段级合并：字段缺省 = 保留既有值；字段显式出现 = 覆盖（含显式空串
	// 清除，如 service_id/metric 置 ""）。解码失败必须 400，不得当作缺省静默
	// 忽略（P1-03：旧实现把 JSON 解码失败与字段缺省同等处理，非法值无声丢失）。
	invalid := false
	apply := func(key string, dst any) bool {
		raw, present := fields[key]
		if !present {
			return false
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("字段 %s 值无效", key))
			invalid = true
			return false
		}
		return true
	}
	var (
		name        string
		enabled     bool
		typ         string
		severity    string
		threshold   float64
		durationSec int
		cooldownSec int
		window      string
		serviceID   string
		metric      string
	)
	// min_requests 用指针区分三态：缺省 = 保留；显式 null = 清除（回落默认）；
	// 显式数值 = 覆盖（正整数，0 非法 400——P1-03：min_requests 须为正）。
	var minRequests *int
	if apply("name", &name) {
		merged.Name = strings.TrimSpace(name)
	}
	if apply("enabled", &enabled) {
		merged.Enabled = enabled
	}
	if apply("type", &typ) {
		merged.Type = typ
	}
	if apply("severity", &severity) {
		merged.Severity = severity
	}
	if apply("threshold", &threshold) {
		merged.Threshold = threshold
	}
	if apply("duration_sec", &durationSec) {
		merged.DurationSec = durationSec
	}
	if apply("cooldown_sec", &cooldownSec) {
		merged.CooldownSec = cooldownSec
	}
	// S1 AI 规则专属字段（仅 AI 类型生效，校验在 UpsertRule 内完成）。
	if apply("window", &window) {
		merged.Window = strings.TrimSpace(window)
	}
	if apply("min_requests", &minRequests) {
		switch {
		case minRequests == nil:
			merged.MinRequests = 0 // 显式 null：清除，回落默认
		case *minRequests == 0:
			writeJSONError(w, http.StatusBadRequest, "min_requests 须为正整数（清除请传 null）")
			invalid = true
		default:
			merged.MinRequests = *minRequests
		}
	}
	if apply("metric", &metric) {
		merged.Metric = strings.TrimSpace(metric)
	}
	if apply("service_id", &serviceID) {
		merged.ServiceID = strings.TrimSpace(serviceID)
	}
	if invalid {
		return
	}
	// id 字段不允许改（保持与路径一致）。
	merged.ID = id

	rule, err := st.UpsertRule(merged)
	if err != nil {
		if isAlertStoreClosedErr(err) {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_rule_upsert", "", rule.ID, AuditStatusFailed,
			"保存告警规则失败", map[string]string{"rule_id": id})
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 审计埋点（alerts 分类）：仅记非敏感的规则配置字段。
	s.auditRecord(r, AuditCategoryAlerts, "alert_rule_upsert", "", rule.ID, AuditStatusSuccess,
		fmt.Sprintf("保存告警规则: %s (%s)", rule.Name, rule.Type), map[string]string{
			"rule_id":  rule.ID,
			"name":     rule.Name,
			"type":     rule.Type,
			"severity": rule.Severity,
			"enabled":  strconv.FormatBool(rule.Enabled),
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rule": rule})
}

// ---------------- 事件历史 ----------------

// handleListAlertEvents GET /api/v1/alerts/history?status=...：
// status 空/缺省 = 全部；非法值 400。响应含 firing_count（过滤结果中 firing 数）。
func (s *Server) handleListAlertEvents(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "":
	case AlertStatusFiring, AlertStatusResolved, AlertStatusAcked:
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的状态过滤 %q（合法值: firing/resolved/acked，留空为全部）", status))
		return
	}
	events, firingCount := st.ListEvents(status)
	if events == nil {
		events = []AlertEvent{}
	}
	// PAT 作用域：受限令牌只看到 node_ids/分组命中节点的事件，firing_count 基于过滤结果。
	if scope := requestPATScope(r); scope.active() {
		events, firingCount = filterAlertEventsByScope(s, events, scope)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "firing_count": firingCount})
}

// handleAckAlertEvent POST /api/v1/alerts/history/{id}/ack：
// 成功返回最新事件（前端直接消费 json.event）；不存在 404；非 firing 409；
// 错误信息统一放 {"error": "..."} 供前端 toast。
func (s *Server) handleAckAlertEvent(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少事件 ID")
		return
	}
	// PAT 作用域预检：越权节点的事件直接 403（不产生 ack 副作用）。
	if scope := requestPATScope(r); scope.active() {
		if ev, ok := alertEventByID(st, id); ok && !scopeNodeAllowed(s, ev.NodeID, scope) {
			writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该告警节点")
			return
		}
	}
	event, err := st.AckAndGetEvent(id)
	if err != nil {
		status := http.StatusConflict // 默认按「状态不允许」处理
		switch {
		case isAlertStoreClosedErr(err):
			status = http.StatusInternalServerError
		case strings.Contains(err.Error(), "不存在"):
			status = http.StatusNotFound
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_event_ack", "", id, AuditStatusFailed,
			"确认告警事件失败", map[string]string{
				"event_id":   id,
				"error_kind": auditAckErrKind(err),
			})
		writeJSONError(w, status, err.Error())
		return
	}
	// 审计埋点：仅记事件标识与状态级别信息。
	s.auditRecord(r, AuditCategoryAlerts, "alert_event_ack", event.NodeID, id, AuditStatusSuccess,
		fmt.Sprintf("确认告警事件: %s", event.Title), map[string]string{
			"event_id": event.ID,
			"rule_id":  event.RuleID,
			"severity": event.Severity,
			"node_id":  event.NodeID,
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": event})
}

// auditAckErrKind 把 ack 失败原因归一化为非敏感错误分类（错误原文可能含内部 ID 上下文，
// 审计仅存分类标签）。
func auditAckErrKind(err error) string {
	switch {
	case err == nil:
		return ""
	case isAlertStoreClosedErr(err):
		return "store_closed"
	case strings.Contains(err.Error(), "不存在"):
		return "not_found"
	default:
		return "invalid_state"
	}
}

// ---------------- Webhook ----------------

// handleListAlertWebhooks GET /api/v1/alerts/webhooks：只回脱敏视图（结构上无明文 secret 字段）。
func (s *Server) handleListAlertWebhooks(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	views := st.ListWebhookViews()
	if views == nil {
		views = []WebhookTargetView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": views})
}

// handleUpsertAlertWebhookAtPath PUT /api/v1/alerts/webhooks/{id}：path id 优先。
func (s *Server) handleUpsertAlertWebhookAtPath(w http.ResponseWriter, r *http.Request) {
	s.handleUpsertAlertWebhook(w, r, r.PathValue("id"))
}

// handleUpsertAlertWebhook PUT/POST /api/v1/alerts/webhooks（body 读 id 兜底）。
// URL 非空时先经 webhookTargetAllowed 预校验（SSRF 拦截，400）；
// 更新已有目标时 Secret/SigningSecret 留空保留旧凭据（store 层语义）。
func (s *Server) handleUpsertAlertWebhook(w http.ResponseWriter, r *http.Request, pathID string) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	var target WebhookTarget
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&target); err != nil {
		writeJSONError(w, http.StatusBadRequest, "Webhook 请求体格式无效")
		return
	}
	// 兜底路径：path id 优先，否则保留 body 解析出的 id（trim 归一化）。
	if id := strings.TrimSpace(pathID); id != "" {
		target.ID = id
	} else {
		target.ID = strings.TrimSpace(target.ID)
	}
	target.Name = strings.TrimSpace(target.Name)
	target.URL = strings.TrimSpace(target.URL)
	target.Email = strings.TrimSpace(target.Email)
	target.Kind = strings.TrimSpace(target.Kind)

	if target.Kind != WebhookKindEmail && target.URL != "" && s.webhookDisp != nil {
		if _, _, err := s.webhookDisp.webhookTargetAllowed(target.URL); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	hasSecret := "false"
	if target.Secret != "" || target.SigningSecret != "" {
		hasSecret = "true"
	}
	view, err := st.UpsertWebhook(target)
	if err != nil {
		if isAlertStoreClosedErr(err) {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_webhook_upsert", "", target.ID, AuditStatusFailed,
			"保存告警 Webhook 失败", map[string]string{"webhook_id": target.ID})
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 审计埋点：仅记 name/kind 与 has_secret 布尔标记，红线——绝不记 secret/signing_secret；
	// URL 可能内嵌 user:pass@ 凭据（飞书/自定义机器人回调形态），须先过 auditSanitizeURL
	// 剥离 userinfo 段，sanitize 为空（非 URL 形态）时不记 url 键（宁缺勿垃圾值）。
	upsertDetail := map[string]string{
		"webhook_id": view.ID,
		"name":       view.Name,
		"kind":       view.Kind,
		"has_secret": hasSecret,
	}
	if u := auditSanitizeURL(view.URL); u != "" {
		upsertDetail["url"] = u
	}
	s.auditRecord(r, AuditCategoryAlerts, "alert_webhook_upsert", "", view.ID, AuditStatusSuccess,
		fmt.Sprintf("保存告警 Webhook: %s (%s)", view.Name, view.Kind), upsertDetail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "webhook": view})
}

// handleDeleteAlertWebhook DELETE /api/v1/alerts/webhooks/{id}：不存在 404。
func (s *Server) handleDeleteAlertWebhook(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 Webhook ID")
		return
	}
	// 删除前先取快照（仅用非敏感字段；GetWebhookInternal 含密文，此处只取 name/kind/url 进审计）。
	snap, hasSnap := st.GetWebhookInternal(id)
	if err := st.DeleteWebhook(id); err != nil {
		if isAlertStoreClosedErr(err) {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_webhook_delete", "", id, AuditStatusFailed,
			"删除告警 Webhook 失败", map[string]string{"webhook_id": id})
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	// 审计埋点：删除前快照的 name/kind/url，绝不记 secret/signing_secret；
	// URL 同样须过 auditSanitizeURL 剥离 userinfo 凭据段，为空时不记 url 键。
	delDetail := map[string]string{"webhook_id": id}
	delSummary := "删除告警 Webhook"
	if hasSnap {
		delDetail["name"] = snap.Name
		delDetail["kind"] = snap.Kind
		if u := auditSanitizeURL(snap.URL); u != "" {
			delDetail["url"] = u
		}
		delSummary = fmt.Sprintf("删除告警 Webhook: %s", snap.Name)
	}
	s.auditRecord(r, AuditCategoryAlerts, "alert_webhook_delete", "", id, AuditStatusSuccess, delSummary, delDetail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestAlertWebhook POST /api/v1/alerts/webhooks/{id}/test：
// 同步探测一次。对端返回了状态码（含 4xx/5xx）→ HTTP 200 携带真实结果；
// 未返回状态码（statusCode==0，SSRF 拦截/网络/超时）→ SSRF 类 400、网络类 502。
// 内部经 GetWebhookInternal 取完整配置（含凭据）投递，响应绝不回显凭据。
func (s *Server) handleTestAlertWebhook(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	if s.webhookDisp == nil {
		writeJSONError(w, http.StatusInternalServerError, "Webhook 投递器未初始化")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	target, found := st.GetWebhookInternal(id)
	if !found {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("Webhook %s 不存在", id))
		return
	}
	code, elapsedMs, err := s.webhookDisp.TestWebhook(r.Context(), target)
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	if code == 0 {
		// 未到达对端：SSRF/scheme 拦截按客户端错误 400，其余（网络/超时）按上游故障 502。
		status := http.StatusBadGateway
		lower := strings.ToLower(errMsg)
		if strings.Contains(lower, "ssrf") || strings.Contains(lower, "内网") ||
			strings.Contains(lower, "保留地址") || strings.Contains(lower, "scheme") ||
			strings.Contains(lower, "主机名") || strings.Contains(lower, "解析失败") || strings.Contains(lower, "无解析结果") ||
			strings.Contains(lower, "url") {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"ok":          false,
			"status_code": 0,
			"elapsed_ms":  elapsedMs,
			"error":       errMsg,
		})
		return
	}
	// 到达对端：HTTP 200，ok 反映 2xx，非 2xx 附错误信息供前端提示。
	ok2xx := err == nil && code >= 200 && code < 300
	if errMsg == "" && !ok2xx {
		errMsg = fmt.Sprintf("Webhook 目标返回非 2xx 状态码: %d", code)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          ok2xx,
		"status_code": code,
		"elapsed_ms":  elapsedMs,
		"error":       errMsg,
	})
}

// ---------------- 节点生命周期 ----------------

// handleUpdateNodeMeta PUT /api/v1/nodes/{id}/meta：tags 去空/trim/去重后写入，
// 成功广播 host_updated（前端 ClusterOverview 据此刷新分组/标签）。
func (s *Server) handleUpdateNodeMeta(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var meta NodeMeta
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&meta); err != nil {
		writeJSONError(w, http.StatusBadRequest, "节点元信息请求体格式无效")
		return
	}
	meta.Alias = strings.TrimSpace(meta.Alias)
	meta.Group = strings.TrimSpace(meta.Group)
	meta.Notes = strings.TrimSpace(meta.Notes)
	meta.Tags = sanitizeNodeMetaTags(meta.Tags)

	rec, err := s.store.UpdateNodeMeta(id, meta)
	if err != nil {
		if strings.Contains(err.Error(), "unknown node") {
			writeJSONError(w, http.StatusNotFound, "未找到指定节点")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("更新节点元信息失败: %v", err))
		return
	}
	view := rec.PublicView()
	s.events.Publish("host_updated", id, view)
	// 审计埋点（node_meta 分类）：仅记非敏感的元信息标记与数量（标签/备注正文不入库）。
	noteLen := strconv.Itoa(len(rec.Meta.Notes))
	s.auditRecord(r, AuditCategoryNodeMeta, "node_meta_update", id, rec.Host.Hostname, AuditStatusSuccess,
		fmt.Sprintf("更新节点元信息: %s", rec.Host.Hostname), map[string]string{
			"node_id":    id,
			"has_alias":  strconv.FormatBool(rec.Meta.Alias != ""),
			"has_group":  strconv.FormatBool(rec.Meta.Group != ""),
			"has_notes":  strconv.FormatBool(rec.Meta.Notes != ""),
			"note_len":   noteLen,
			"tags_count": strconv.Itoa(len(rec.Meta.Tags)),
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": view})
}

// sanitizeNodeMetaTags 标签清洗：trim 每个标签、丢弃空串、按出现顺序去重。
func sanitizeNodeMetaTags(tags []string) []string {
	if tags == nil {
		return nil
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, raw := range tags {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// handleDeleteNode DELETE /api/v1/nodes/{id}：
//   - 节点不存在 404；
//   - 在线判定（Status==online 或 executor.HasSession）→ 409（双保险：FileStore.DeleteNode
//     自身也持锁拒绝在线节点，此处前置拦截只为返回语义清晰的 409）；
//   - 删除成功后级联清理该节点的全部内存态（wsTargets/告警事件/评估状态/性能缓存/
//     appliance 缓存/BMC 错误状态；PerHostAuth 凭据保留——共享 BMC IP 语义见体内注释），
//     各锁独立获取，绝不交叉嵌套持锁。
func parseQueryBoolFlag(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	q := r.URL.Query()
	uninstallAgent := parseQueryBoolFlag(q.Get("uninstall_agent"), false)
	keepData := parseQueryBoolFlag(q.Get("keep_data"), true)
	force := parseQueryBoolFlag(q.Get("force"), false)

	hasSession := s.executor != nil && s.executor.HasSession(id)
	isOnline := rec.Status == graph.StatusOnline || hasSession
	preHost := rec.Host.Hostname

	if !isOnline {
		s.deleteNodeWithCascade(w, r, id, rec, "node_delete", fmt.Sprintf("删除离线节点: %s", preHost), map[string]any{
			"agent_uninstalled": false,
			"keep_data":         keepData,
		})
		return
	}

	if !uninstallAgent && !force {
		writeJSONError(w, http.StatusConflict, ErrNodeOnlineDeleteForbidden.Error()+"：请先下线节点或删除其会话")
		return
	}

	agentUninstalled := false
	uninstallErrMsg := ""
	if uninstallAgent {
		if !hasSession || s.executor == nil {
			uninstallErrMsg = "节点虽标记在线但当前无活跃代理会话，无法远程卸载 bp-agent"
		} else {
			cmdCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			resp, err := s.executor.ExecuteCommand(cmdCtx, id, protocol.CommandRequest{
				Action: protocol.ActionAgentSelfUninstall,
				Params: map[string]any{"keep_data": keepData},
			})
			cancel()
			if err != nil {
				uninstallErrMsg = fmt.Sprintf("下发远端 bp-agent 卸载指令失败: %v", err)
			} else if resp == nil || !resp.OK {
				reason := "远端节点返回失败"
				if resp != nil && strings.TrimSpace(resp.Error) != "" {
					reason = resp.Error
				}
				uninstallErrMsg = "远端卸载 bp-agent 失败: " + reason
			} else {
				agentUninstalled = true
			}
		}
		if !agentUninstalled && !force {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":            uninstallErrMsg,
				"uninstall_failed": true,
			})
			return
		}
	}

	if s.hub != nil {
		s.hub.CloseSession(id)
	}
	if rec.Status == graph.StatusOnline {
		_ = s.store.SetNodeStatus(id, graph.StatusOffline)
	}

	auditSummary := fmt.Sprintf("删除节点: %s", preHost)
	if agentUninstalled {
		if keepData {
			auditSummary = fmt.Sprintf("删除节点并自动卸载 bp-agent（保留数据）: %s", preHost)
		} else {
			auditSummary = fmt.Sprintf("删除节点并自动卸载 bp-agent（清空数据）: %s", preHost)
		}
	} else if force {
		auditSummary = fmt.Sprintf("强制移除节点注册: %s", preHost)
	}
	s.deleteNodeWithCascade(w, r, id, rec, "node_delete", auditSummary, map[string]any{
		"agent_uninstalled": agentUninstalled,
		"keep_data":         keepData,
		"forced":            force && !agentUninstalled,
	})
}

// handleAgentDeregister POST /api/v1/agent/deregister：
// 允许已持有合法 (X-Backplane-Node-ID, X-Backplane-Node-Secret) 的机器（如卸载脚本）
// 主动向 Master 注销并级联删除本机节点注册信息。
func (s *Server) handleAgentDeregister(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.Header.Get(protocol.HeaderNodeID))
	nodeSecret := r.Header.Get(protocol.HeaderNodeSecret)
	if nodeID == "" || !s.store.VerifyNodeSecret(nodeID, nodeSecret) {
		writeJSONError(w, http.StatusUnauthorized, "invalid node credentials")
		return
	}
	rec, ok := s.store.GetNode(nodeID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	if s.hub != nil {
		s.hub.CloseSession(nodeID)
	}
	if rec.Status == graph.StatusOnline {
		_ = s.store.SetNodeStatus(nodeID, graph.StatusOffline)
	}
	preHost := rec.Host.Hostname
	s.deleteNodeWithCascade(w, r, nodeID, rec, "agent_deregister", fmt.Sprintf("节点代理注销并删除注册: %s", preHost), nil)
}

func (s *Server) deleteNodeWithCascade(w http.ResponseWriter, r *http.Request, id string, rec *NodeRecord, auditAction, auditSummary string, extra map[string]any) {
	bmcIP := strings.TrimSpace(rec.Host.BMC.IP)
	// 删节点前先取 hostname 快照：删后 GetNode 失败，auditRecord 无法再补 Hostname，
	// 必须提前把 hostname 放入 detail 自带。
	preHost := rec.Host.Hostname
	if err := s.store.DeleteNode(id); err != nil {
		if errors.Is(err, ErrNodeOnlineDeleteForbidden) {
			writeJSONError(w, http.StatusConflict, err.Error()+"：请先下线节点")
			return
		}
		if strings.Contains(err.Error(), "unknown node") {
			writeJSONError(w, http.StatusNotFound, "未找到指定节点")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("删除节点失败: %v", err))
		return
	}

	// ---- 级联清理（各锁独立，无嵌套）----
	if s.wsTargets != nil {
		if _, err := s.wsTargets.deleteNode(id); err != nil {
			s.logger.Printf("alert/node delete: 清理 Web 服务目标配置失败 node=%s: %v", id, err)
		}
	}
	// 子系统指针经 atomic.Load 单次快照读取（R5-C）：与 Server.Close 的
	// Swap(nil) 无 data race；Close 竞态下拿到 nil 则跳过（已关闭），
	// 拿到非 nil 则 store 尚未落盘（Close 的落盘在摘指针之后），触碰安全。
	if st := s.alertStore.Load(); st != nil {
		if n := st.DeleteNodeEvents(id); n > 0 {
			s.logger.Printf("alert/node delete: 级联删除告警事件 node=%s count=%d", id, n)
		}
	}
	if ev := s.alertEval.Load(); ev != nil {
		ev.RemoveNodeState(id)
	}
	s.perfMu.Lock()
	delete(s.perfCache, id)
	delete(s.perfFlight, id)
	s.perfMu.Unlock()
	if bmcIP != "" {
		// applianceCache 与 bmcAuth（LastError/LastProbedAt）由 applianceMu 共锁（见 server_bmc.go 模式）。
		s.applianceMu.Lock()
		delete(s.applianceCache, bmcIP)
		delete(s.bmcAuth.LastError, bmcIP)
		delete(s.bmcAuth.LastProbedAt, bmcIP)
		// PerHostAuth 语义（见 handleUpdateBMCCredentials）：用户显式配置的 per-host 凭据，
		// 以目标 BMC IP 为键、全局共享而非节点独占——同一 IP 可能被多个节点（或人工探测）
		// 复用。因此此处不删凭据：若另一存活节点仍在用同一 BMC IP，删凭据会直接
		// 破坏其探测（正确性损失）；保留孤儿凭据仅有少量磁盘占用（远小于删错的代价）。
		// 清理入口已由现有 PUT /api/v1/bmc/credentials {scope:host, clear:true} 提供。
		// 与 applianceCache 不同：缓存丢失只是性能损失（下次探测重建），凭据丢失不可重建。
		if err := s.saveBMCStateLocked(); err != nil {
			// 内存态已清但落盘失败：记录不阻断删除（bmc_credentials.json 会在下次
			// 凭据变更时整体重写，孤儿条目至多在文件中短暂残留）。
			s.logger.Printf("node delete: 持久化 BMC 状态失败 node=%s ip=%s: %v", id, bmcIP, err)
		}
		s.applianceMu.Unlock()
	}

	// 审计埋点（node_meta 分类）：节点已删，GetNode 必失败——hostname 从删前快照 detail 自带。
	s.auditRecord(r, AuditCategoryNodeMeta, auditAction, "", preHost, AuditStatusSuccess,
		auditSummary, map[string]string{
			"node_id":  id,
			"hostname": preHost,
		})
	s.logger.Printf("deleted node: id=%s hostname=%s action=%s", id, rec.Host.Hostname, auditAction)
	out := map[string]any{"ok": true, "node_id": id}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------- 维护窗口 / 静默 ----------------

// requireAlertSilenceStore 返回静默存储就绪状态；未初始化或已关闭时已写 500 并返回 false。
// 指针经 atomic.Load 读取（R5-C），与 requireAlertStore 同模式。
func (s *Server) requireAlertSilenceStore(w http.ResponseWriter) (*AlertSilenceStore, bool) {
	st := s.alertSilences.Load()
	if st == nil {
		writeJSONError(w, http.StatusInternalServerError, "静默存储未初始化或已关闭")
		return nil, false
	}
	return st, true
}

// isAlertSilenceStoreClosedErr 区分「静默存储已关闭」与其他持久化失败。
func isAlertSilenceStoreClosedErr(err error) bool {
	return errors.Is(err, ErrAlertSilenceStoreClosed)
}

// AlertSilenceView 是维护窗口条目的序列化视图，附带 now 时刻的生命周期状态标记。
type AlertSilenceView struct {
	AlertSilenceWindow
	State string `json:"state"`
}

// handleListAlertSilences GET /api/v1/alerts/silences → {"silences": []AlertSilenceView}。
// PAT 作用域：受限令牌仅保留 NodeIDs 命中或 Groups 命中的静默窗口
// （window.NodeIDs/Groups 双维度都空 = 全集群静默，对受限令牌无法过滤，一并剔除）；
// 混合作用域窗口剔除作用域外目标（节点/分组）后输出。
func (s *Server) handleListAlertSilences(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertSilenceStore(w)
	if !ok {
		return
	}
	now := time.Now().Unix()
	list := st.ListSilences()
	views := make([]AlertSilenceView, 0, len(list))
	scope := requestPATScope(r)
	for _, win := range list {
		if scope.active() {
			if !silenceInPATScope(s, win, scope) {
				continue
			}
			win = trimSilenceWindowForScope(s, win, scope)
		}
		views = append(views, AlertSilenceView{AlertSilenceWindow: win, State: alertSilenceState(win, now)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"silences": views})
}

// silenceInPATScope 判断静默窗口是否落在受限令牌作用域：NodeIDs 维度非空时
// 须有节点 ID 命中（scopeNodeAllowed 同口径，含分组实时解析）；Groups 维度
// 非空时须令牌分组非空且有分组命中——allowsGroup 的「空分组=不限」语义会让
// 仅节点令牌（groups 为空）对全部分组静默可见，故此处显式要求分组非空。
// 双维度都空的窗口作用于全集群，受限令牌不可见。
func silenceInPATScope(s *Server, win AlertSilenceWindow, scope tokenPolicyScope) bool {
	if len(win.NodeIDs) == 0 && len(win.Groups) == 0 {
		return false
	}
	if len(win.NodeIDs) > 0 {
		for _, id := range win.NodeIDs {
			if scopeNodeAllowed(s, id, scope) {
				return true
			}
		}
	}
	if len(win.Groups) > 0 && len(scope.policy.Groups) > 0 {
		for _, g := range win.Groups {
			if scope.allowGroup(g) {
				return true
			}
		}
	}
	return false
}

// trimSilenceWindowForScope 返回剔除作用域外目标后的窗口副本：NodeIDs 维度仅保留
// scopeNodeAllowed 命中的节点，Groups 维度仅保留令牌显式分组命中的分组（P1-01：
// 混合作用域窗口对受限令牌只展示其相关部分）。空维度为通配，不动。
// P1-02：分组裁剪显式要求 scope.groups 非空——allowsGroup 的「空分组=不限」
// 语义会让仅节点令牌（groups 空）看到无关分组名。
func trimSilenceWindowForScope(s *Server, win AlertSilenceWindow, scope tokenPolicyScope) AlertSilenceWindow {
	if len(win.NodeIDs) > 0 {
		keptNodes := make([]string, 0, len(win.NodeIDs))
		for _, id := range win.NodeIDs {
			if scopeNodeAllowed(s, id, scope) {
				keptNodes = append(keptNodes, id)
			}
		}
		win.NodeIDs = keptNodes
	}
	if len(win.Groups) > 0 {
		if len(scope.policy.Groups) > 0 {
			keptGroups := make([]string, 0, len(win.Groups))
			for _, g := range win.Groups {
				if scope.allowGroup(g) {
					keptGroups = append(keptGroups, g)
				}
			}
			win.Groups = keptGroups
		} else {
			// 仅节点令牌无分组语义：窗口分组维度整体剔除。
			win.Groups = nil
		}
	}
	return win
}

// handleCreateAlertSilence POST /api/v1/alerts/silences：归一化 + 校验由存储层完成，
// 成功后记审计（仅非敏感字段）。
func (s *Server) handleCreateAlertSilence(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertSilenceStore(w)
	if !ok {
		return
	}
	var silence AlertSilenceWindow
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&silence); err != nil {
		writeJSONError(w, http.StatusBadRequest, "静默窗口请求体格式无效")
		return
	}
	saved, err := st.AddSilence(silence)
	if err != nil {
		if isAlertSilenceStoreClosedErr(err) {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_silence_create", "", silence.ID, AuditStatusFailed,
			"创建静默窗口失败", map[string]string{"silence_id": silence.ID, "name": silence.Name})
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryAlerts, "alert_silence_create", "", saved.ID, AuditStatusSuccess,
		fmt.Sprintf("创建静默窗口: %s (%s)", saved.Name, saved.Reason), map[string]string{
			"silence_id":     saved.ID,
			"name":           saved.Name,
			"reason":         saved.Reason,
			"starts_at_unix": strconv.FormatInt(saved.StartsAtUnix, 10),
			"ends_at_unix":   strconv.FormatInt(saved.EndsAtUnix, 10),
			"created_by":     saved.CreatedBy,
		})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "silence": saved})
}

// handlePreviewAlertSilence POST /api/v1/alerts/silences/preview：
// 返回命中范围的节点、受影响规则类型与当前 firing 事件。
func (s *Server) handlePreviewAlertSilence(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAlertSilenceStore(w); !ok {
		return
	}
	alarmStore, ok := s.requireAlertStore(w)
	if !ok {
		return
	}
	var window AlertSilenceWindow
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&window); err != nil {
		writeJSONError(w, http.StatusBadRequest, "静默窗口预览请求体格式无效")
		return
	}
	window = normalizeAlertSilence(window)
	if err := validateAlertSilence(window); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 命中范围的节点：NodeIDs 维度非空时要求节点 ID 命中，Groups 维度非空时要求分组命中。
	nodes := s.store.ListNodes()
	matched := make([]NodeRecord, 0, len(nodes))
	nodeSet := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if !alertSilenceMatchesNode(window, n.ID) {
			continue
		}
		if !alertSilenceMatchesGroup(window, n.Meta.Group) {
			continue
		}
		matched = append(matched, n)
		nodeSet[n.ID] = true
	}

	// 受影响规则类型：RuleTypes 维度非空时为该集合，否则为全部启用规则类型。
	ruleTypes := cloneStringSlice(window.RuleTypes)
	if len(ruleTypes) == 0 {
		for _, rule := range alarmStore.ListRules() {
			if rule.Enabled {
				ruleTypes = append(ruleTypes, rule.Type)
			}
		}
	}
	ruleSet := make(map[string]bool, len(ruleTypes))
	for _, t := range ruleTypes {
		ruleSet[t] = true
	}

	// 当前 firing 事件按同一范围过滤。
	firing, _ := alarmStore.ListEvents(AlertStatusFiring)
	events := make([]AlertEvent, 0, len(firing))
	for _, e := range firing {
		if !nodeSet[e.NodeID] || !ruleSet[e.RuleType] {
			continue
		}
		group := ""
		if n, ok := s.store.GetNode(e.NodeID); ok {
			group = n.Meta.Group
		}
		if !alertSilenceMatchesGroup(window, group) {
			continue
		}
		events = append(events, e)
	}

	previews := make([]AlertSilencePreviewNode, 0, len(matched))
	for _, n := range matched {
		previews = append(previews, AlertSilencePreviewNode{
			NodeID:   n.ID,
			Hostname: n.Host.Hostname,
			Group:    n.Meta.Group,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"nodes":      previews,
		"rule_types": ruleTypes,
		"events":     events,
		"counts": map[string]any{
			"nodes":  len(previews),
			"events": len(events),
		},
	})
}

// AlertSilencePreviewNode 是静默预览返回的节点条目。
type AlertSilencePreviewNode struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname"`
	Group    string `json:"group"`
}

// handleDeleteAlertSilence DELETE /api/v1/alerts/silences/{id}：删除前取快照进审计，
// 不存在 404。
func (s *Server) handleDeleteAlertSilence(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAlertSilenceStore(w)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少静默窗口 ID")
		return
	}
	snap, hasSnap := st.GetSilence(id)
	if err := st.DeleteSilence(id); err != nil {
		if isAlertSilenceStoreClosedErr(err) {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditRecord(r, AuditCategoryAlerts, "alert_silence_delete", "", id, AuditStatusFailed,
			"删除静默窗口失败", map[string]string{"silence_id": id})
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	detail := map[string]string{"silence_id": id}
	summary := "删除静默窗口"
	if hasSnap {
		detail["name"] = snap.Name
		detail["reason"] = snap.Reason
		summary = fmt.Sprintf("删除静默窗口: %s", snap.Name)
	}
	s.auditRecord(r, AuditCategoryAlerts, "alert_silence_delete", "", id, AuditStatusSuccess, summary, detail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
