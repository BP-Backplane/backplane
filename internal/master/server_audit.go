package master

// 审计查询接口（GET /api/v1/audit）与全系统写操作审计埋点（best-effort）。
//
// 安全红线（第一道防线在调用方——源头绝不放入敏感值；SanitizeAuditDetail 是第二道）：
//   - password/secret/signing_secret/api_key/token/单元文件全文等敏感原文
//     绝不进入 summary/target/detail；
//   - 需要表达「携带了凭据」时只记布尔标记（has_password/has_key/has_secret）；
//   - detail 写入前统一过 SanitizeAuditDetail（键名黑名单命中即 <redacted>）。
//
// 生命周期语义：auditStore 为 nil 表示初始化降级或已 Close——查询接口回 503，
// 埋点静默跳过（绝不阻塞业务）。requireAlertStore 的加锁读模式对称复刻为
// readAuditStore（alertCloseMu 保护 auditStore 置 nil 与 Close 落盘时序）。
//
// 契约约定（audit_types.go 文件头）：net_firewall_status 只读诊断不记审计；
// net_probe 成功或执行失败均记（category=net_probe）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// auditProtocolActionAnchor 契约锚：net_firewall_status 与 net_probe 同属网络诊断 action，
// 前者只读不记审计（契约见 audit_types.go / pkg/protocol/netprobe.go 文件头）。
var _ = protocol.ActionNetFirewallStatus

// ---------------- 查询接口 ----------------

// readAuditStore 返回 auditStore（可能为 nil）；与 requireAlertStore 对称，
// 指针经 atomic.Load 读取（R5-C）：与 Close 的 Swap(nil) 无 data race，
// 保证与 Close 中「锁内摘指针 + 锁外落盘」的时序对称（Close 后绝不触碰已关闭 store）。
func (s *Server) readAuditStore() *AuditStore {
	return s.auditStore.Load()
}

// ReadAuditStoreForTest 导出 readAuditStore 供 master_test 外部测试包查询审计事件。
func (s *Server) ReadAuditStoreForTest() *AuditStore { return s.readAuditStore() }

// handleListAuditEvents GET /api/v1/audit：多维过滤查询（category/node_id/status/actor/credential_id/since_ts/until_ts/q/limit/offset）。
// auditStore 降级（nil）时回 503；非法 limit/offset/category/status/since_ts/until_ts 回 400 中文提示。
// events 空时序列化为 []（AuditStore.Query 已保证非 nil，此处不自行构造 events）。
func (s *Server) handleListAuditEvents(w http.ResponseWriter, r *http.Request) {
	st := s.readAuditStore()
	if st == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "审计存储未初始化或已关闭")
		return
	}
	q := r.URL.Query()

	category := strings.TrimSpace(q.Get("category"))
	if category != "" && !auditValidCategory(AuditCategory(category)) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的审计分类 %q", category))
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !auditValidStatus(AuditStatus(status)) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的审计状态 %q（合法值: success/failed）", status))
		return
	}

	var filter AuditQueryFilter
	filter.Category = category
	filter.NodeID = strings.TrimSpace(q.Get("node_id"))
	filter.Status = status
	filter.Q = q.Get("q")
	filter.Actor = strings.TrimSpace(q.Get("actor"))
	filter.CredentialID = strings.TrimSpace(q.Get("credential_id"))

	if raw := strings.TrimSpace(q.Get("since_ts")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的 since_ts %q（必须为非负整数）", raw))
			return
		}
		filter.SinceTS = n
	}
	if raw := strings.TrimSpace(q.Get("until_ts")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的 until_ts %q（必须为非负整数）", raw))
			return
		}
		filter.UntilTS = n
	}

	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的 limit %q（必须为正整数）", raw))
			return
		}
		filter.Limit = n
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("非法的 offset %q（必须为非负整数）", raw))
			return
		}
		filter.Offset = n
	}

	writeJSON(w, http.StatusOK, st.Query(filter))
}

// ---------------- client IP 提取 ----------------

// extractClientIP 从请求中尽力提取客户端 IP（供审计 ClientIP 字段）：
//  1. X-Forwarded-For 首个逗号分段经 netip.ParseAddr 校验合法则取之（注意：代理头可伪造，
//     仅作审计参考）；
//  2. 否则 X-Real-IP 经 netip.ParseAddr 校验；
//  3. 否则 net.SplitHostPort(r.RemoteAddr) 剥端口（出错时直接用 RemoteAddr 原值，
//     兼容裸 IPv6 无端口形式如 "::1"）；
//  4. 全失败返回空串。
//
// IPv6 正确性：[::1]:8080 形式由 SplitHostPort 正确剥离；裸 IPv6 走 ParseAddr 兜底。
func extractClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if _, err := netip.ParseAddr(first); err == nil {
			return first
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if _, err := netip.ParseAddr(xri); err == nil {
			return xri
		}
	}
	if ra := r.RemoteAddr; ra != "" {
		// SplitHostPort 成功：剥端口后的 host 仍须经 ParseAddr 校验——
		// "example.com:1234" 这类主机名+端口不是 IP，绝不能写入 ClientIP（红线：
		// ClientIP 字段只存合法 IP 字面量）。
		if host, _, err := net.SplitHostPort(ra); err == nil {
			if _, perr := netip.ParseAddr(host); perr == nil {
				return host
			}
			return ""
		}
		// SplitHostPort 失败（如裸 IPv6 无端口 "::1"）：原值本身就是合法地址则返回。
		if _, err := netip.ParseAddr(ra); err == nil {
			return ra
		}
	}
	return ""
}

// ---------------- 通用审计记录 helper ----------------

// auditNewID 生成审计事件 ID（"au_" + crypto/rand 16 hex 字符，保证唯一性）。
// crypto/rand 失败时回退时间戳（碰撞概率可忽略，仅为绝不因 ID 分配失败而中断）。
func auditNewID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("au_%d", time.Now().UnixNano())
	}
	return "au_" + hex.EncodeToString(buf)
}

// auditRecord 记录一条审计事件（best-effort 红线）：
//   - defer recover 防 panic；auditStore 为 nil（降级/已关闭）直接返回；
//   - ClientIP 取 extractClientIP(r)；TimestampUnix 取当前时间；
//   - detail 先过 SanitizeAuditDetail 再写入（调用方仍须保证源头不放敏感值）；
//   - nodeID 非空且节点仍存在时补 Hostname（节点已删则留空，调用方须在 detail 里自带 hostname）；
//   - Record 失败仅记日志，绝不返回错误、绝不阻塞业务响应。
func (s *Server) auditRecord(r *http.Request, category AuditCategory, action, nodeID, target string, status AuditStatus, summary string, detail map[string]string) {
	defer func() {
		if rec := recover(); rec != nil {
			s.logger.Printf("error: 审计记录异常（已忽略，不影响业务）: %v", rec)
		}
	}()
	st := s.readAuditStore()
	if st == nil {
		return
	}
	ev := AuditEvent{
		ID:            auditNewID(),
		TimestampUnix: time.Now().Unix(),
		Category:      category,
		Action:        action,
		NodeID:        nodeID,
		Target:        target,
		Status:        status,
		Summary:       summary,
		Detail:        SanitizeAuditDetail(detail),
		ClientIP:      extractClientIP(r),
		Actor:         requestConsoleUser(r).Username,
	}
	// 凭据归因（F-02）：PAT 请求记 pat + 令牌非秘密 id；其余（Cookie 会话/匿名）记 cookie。
	// 红线：绝不写入原始令牌、哈希或 Authorization 头。
	if cred, ok := r.Context().Value(patCredentialKey{}).(*apiToken); ok && cred != nil {
		ev.AuthMethod = "pat"
		ev.CredentialID = cred.ID
	} else {
		ev.AuthMethod = "cookie"
	}
	if nodeID != "" {
		if rec, ok := s.store.GetNode(nodeID); ok {
			ev.Hostname = rec.Host.Hostname
		}
	}
	if err := st.Record(ev); err != nil {
		s.logger.Printf("error: 审计记录失败（已忽略，不影响业务）action=%s: %v", action, err)
	}
}

// ---------------- handleNodeCommand 埋点分派 ----------------

// paramStr 从 req.Params 取字符串参数（非字符串/缺失回空串）。
func paramStr(params map[string]any, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return v
	}
	return ""
}

// paramBool 从 req.Params 取布尔参数。
func paramBool(params map[string]any, key string) bool {
	if params == nil {
		return false
	}
	if v, ok := params[key].(bool); ok {
		return v
	}
	return false
}

// auditRecordForNodeCommand 对 handleNodeCommand 的写操作类 action 记审计（best-effort）。
// 只读类 action（service_status/service_logs/dmesg_logs/perf_*/net_firewall_status 等）不记；
// net_firewall_status 契约冻结为只读诊断——绝不记审计。
func (s *Server) recordAuditForNodeCommand(r *http.Request, nodeID string, req *protocol.CommandRequest, resp *protocol.CommandResponse, execErr error) {
	switch req.Action {
	// ---- service：仅记控制动作与单元文件名；单元文件全文（content）绝不入审计 ----
	case "service_control":
		op := paramStr(req.Params, "operation")
		if op == "" {
			op = paramStr(req.Params, "action")
		}
		s.auditServiceControl(r, nodeID, req.Params, op, resp, execErr)
	case "service_unit_save":
		// 红线：仅记单元文件名（unit），content（单元文件全文）绝不进入审计。
		s.auditServiceUnitWrite(r, nodeID, req.Params, "save", resp, execErr)
	case "service_unit_create":
		s.auditServiceUnitWrite(r, nodeID, req.Params, "create", resp, execErr)

	// ---- sources：仅记摘要与非敏感关键参数；源文件全文（content）绝不入审计 ----
	case "apt_mirror_apply":
		s.auditSourcesMirror(r, nodeID, "apt_mirror_apply", req.Params, resp, execErr)
	case "pkg_mirror_apply":
		s.auditSourcesMirror(r, nodeID, "pkg_mirror_apply", req.Params, resp, execErr)
	case "apt_update":
		s.auditSimpleCommand(r, nodeID, AuditCategorySources, req.Action, "执行 APT 软件源更新",
			map[string]string{}, resp, execErr)
	case "pkg_update":
		s.auditSimpleCommand(r, nodeID, AuditCategorySources, req.Action, "执行包管理器软件源更新",
			map[string]string{}, resp, execErr)
	case "apt_sources_save":
		s.auditSourcesSave(r, nodeID, req.Params, "apt", resp, execErr)
	case "pkg_sources_save":
		s.auditSourcesSave(r, nodeID, req.Params, "pkg", resp, execErr)

	// ---- ai_endpoints：handleNodeCommand 内的两个 AI 控制动作，仅记 name/engine/has_key 级别 ----
	case "ai_service_control":
		s.auditAIServiceControl(r, nodeID, req.Params, resp, execErr)
	case "ai_ollama_action":
		s.auditAIOllamaAction(r, nodeID, req.Params, resp, execErr)

	// ---- net_probe：成功或执行失败均记；net_firewall_status 只读绝不记 ----
	case protocol.ActionNetProbe:
		s.auditNetProbe(r, nodeID, req.Params, resp, execErr)

	// ---- runtime：仅 runtime_control（写操作）记审计。契约冻结：runtime_list 与
	// runtime_logs 是只读枚举/日志拉取——绝不记审计（不进本 switch 即不记，
	// 与 service_status/dmesg_logs/net_firewall_status 只读契约语义对称）。
	case protocol.ActionRuntimeControl:
		s.auditRuntimeControl(r, nodeID, req.Params, resp, execErr)
	}
}

// runtimeControlParam 从 runtime_control 请求 Params 中取 engine/op/instance 字段。
// 兼容两种外层形态：action 平铺键（与 service_control 等现有风格一致）与 T2 冻结的
// "runtime_control" 嵌套键；均无时回空串。
func runtimeControlParam(params map[string]any, key string) string {
	if v := paramStr(params, key); v != "" {
		return v
	}
	if nested, ok := params["runtime_control"].(map[string]any); ok {
		return paramStr(nested, key)
	}
	return ""
}

// auditRuntimeControl 记 runtime_control：无论传输失败（execErr，502 路径）、
// Agent 返回 OK=false 还是成功，均记 AuditCategoryRuntime（best-effort，
// 复用 auditStatusFromResp 推导 status 与 error_kind，风格对齐 auditNetProbe）。
//
// 白名单清洗：Target 取清洗后的 "engine:instance"（如 docker:nginx-prod），
// engine/op/instance 各过 ValidateRuntime* 校验；任一非法则绝不把原文放入
// Target（回 "unknown"）；detail 仅允许白名单字段 engine/op/instance（经
// auditRecord 内 SanitizeAuditDetail 统一脱敏），失败路径追加 error_kind
// （exec_error/agent_error）。绝不透传未知 params 或原始错误文案。
func (s *Server) auditRuntimeControl(r *http.Request, nodeID string, params map[string]any, resp *protocol.CommandResponse, execErr error) {
	engine := runtimeControlParam(params, "engine")
	op := runtimeControlParam(params, "op")
	instance := runtimeControlParam(params, "instance")

	// 白名单三字段全过校验才拼 Target（防危险字符污染审计字段）。
	target := "unknown"
	if protocol.ValidateRuntimeEngine(engine) == nil &&
		protocol.ValidateRuntimeOp(op) == nil &&
		protocol.ValidateRuntimeInstanceID(instance) == nil {
		target = engine + ":" + instance
	}

	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{}
	if engine != "" {
		detail["engine"] = engine
	}
	if op != "" {
		detail["op"] = op
	}
	if instance != "" {
		detail["instance"] = instance
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}

	summary := "运行时实例控制"
	if op != "" && target != "unknown" {
		summary = fmt.Sprintf("运行时控制动作 %s: %s", target, op)
	}
	s.auditRecord(r, AuditCategoryRuntime, protocol.ActionRuntimeControl, nodeID, target, status, summary, detail)
}

// auditStatusFromResp 由执行结果推导审计状态：执行传输错误 / resp 为 nil / resp.OK=false 均为 failed。
func auditStatusFromResp(resp *protocol.CommandResponse, execErr error) (AuditStatus, string) {
	if execErr != nil {
		return AuditStatusFailed, "exec_error"
	}
	if resp == nil {
		return AuditStatusFailed, "no_response"
	}
	if !resp.OK {
		return AuditStatusFailed, "agent_error"
	}
	return AuditStatusSuccess, ""
}

// auditServiceControl 记 service_control：unit + 子动作（start/stop/restart/enable/disable 等）。
func (s *Server) auditServiceControl(r *http.Request, nodeID string, params map[string]any, op string, resp *protocol.CommandResponse, execErr error) {
	unit := paramStr(params, "unit")
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{"unit": unit}
	if op != "" {
		detail["sub_action"] = op
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	summary := "服务控制"
	if op != "" {
		summary = fmt.Sprintf("服务 %s 控制动作: %s", unit, op)
	}
	s.auditRecord(r, AuditCategoryService, "service_control", nodeID, unit, status, summary, detail)
}

// auditServiceUnitWrite 记 service_unit_save / service_unit_create：仅记单元文件名（action 区分 save/create）。
// 红线：req.Params 里的 content（单元文件全文）绝不进入 detail。
func (s *Server) auditServiceUnitWrite(r *http.Request, nodeID string, params map[string]any, kind string, resp *protocol.CommandResponse, execErr error) {
	unit := paramStr(params, "unit")
	if unit == "" {
		unit = paramStr(params, "unit_name")
	}
	status, errKind := auditStatusFromResp(resp, execErr)
	action := "service_unit_save"
	if kind == "create" {
		action = "service_unit_create"
	}
	detail := map[string]string{"unit_name": unit}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	verb := "保存服务单元文件"
	if kind == "create" {
		verb = "新建服务单元文件"
	}
	s.auditRecord(r, AuditCategoryService, action, nodeID, unit, status, verb, detail)
}

// auditSourcesMirror 记 apt_mirror_apply / pkg_mirror_apply：仅记镜像名与 run_update 布尔标记。
func (s *Server) auditSourcesMirror(r *http.Request, nodeID, action string, params map[string]any, resp *protocol.CommandResponse, execErr error) {
	mirror := paramStr(params, "mirror")
	if mirror == "" {
		mirror = paramStr(params, "mirror_name")
	}
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{}
	if mirror != "" {
		detail["mirror"] = mirror
	}
	detail["run_update"] = strconv.FormatBool(paramBool(params, "run_update"))
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	summary := "应用镜像软件源"
	if mirror != "" {
		summary = fmt.Sprintf("应用镜像源: %s", mirror)
	}
	s.auditRecord(r, AuditCategorySources, action, nodeID, mirror, status, summary, detail)
}

// auditSourcesSave 记 apt_sources_save / pkg_sources_save：
// 红线——参数里若含源文件全文（content）绝不入审计，仅记目标文件路径摘要。
func (s *Server) auditSourcesSave(r *http.Request, nodeID string, params map[string]any, family string, resp *protocol.CommandResponse, execErr error) {
	action := family + "_sources_save"
	path := paramStr(params, "path")
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{
		"run_update": strconv.FormatBool(paramBool(params, "run_update")),
	}
	if path != "" {
		detail["path"] = path
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	summary := "保存软件源配置"
	if path != "" {
		summary = fmt.Sprintf("保存软件源配置: %s", path)
	}
	s.auditRecord(r, AuditCategorySources, action, nodeID, path, status, summary, detail)
}

// auditSimpleCommand 为无敏感参数的写动作（apt_update/pkg_update）记通用审计。
func (s *Server) auditSimpleCommand(r *http.Request, nodeID string, category AuditCategory, action, summary string, baseDetail map[string]string, resp *protocol.CommandResponse, execErr error) {
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := make(map[string]string, len(baseDetail)+1)
	for k, v := range baseDetail {
		detail[k] = v
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	s.auditRecord(r, category, action, nodeID, "", status, summary, detail)
}

// auditAIServiceControl 记 ai_service_control：仅记 name/engine/has_key 级别信息，
// 绝不记录请求中可能出现的任何明文凭据。
func (s *Server) auditAIServiceControl(r *http.Request, nodeID string, params map[string]any, resp *protocol.CommandResponse, execErr error) {
	target := paramStr(params, "target")
	manualID := paramStr(params, "manual_id")
	operation := paramStr(params, "operation")
	if operation == "" {
		operation = paramStr(params, "sub_action")
	}
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{}
	if target != "" {
		detail["name"] = target
	}
	if manualID != "" {
		// engine/has_key 从已存端点解析（绝不读 req.Params 里的 api_key 原文）。
		if ep, ok := s.store.GetManualAIEndpoint(manualID); ok {
			detail["engine"] = ep.Engine
			detail["has_key"] = strconv.FormatBool(ep.APIKey != "")
			if detail["name"] == "" {
				detail["name"] = ep.Name
			}
		}
	}
	if operation != "" {
		detail["operation"] = operation
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	summary := "AI 服务控制"
	if operation != "" {
		summary = fmt.Sprintf("AI 服务控制动作: %s", operation)
	}
	s.auditRecord(r, AuditCategoryAIEndpoints, "ai_service_control", nodeID, target, status, summary, detail)
}

// auditAIOllamaAction 记 ai_ollama_action：仅记动作名与模型名级别信息，绝不记录任何凭据。
func (s *Server) auditAIOllamaAction(r *http.Request, nodeID string, params map[string]any, resp *protocol.CommandResponse, execErr error) {
	subAction := paramStr(params, "sub_action")
	if subAction == "" {
		subAction = paramStr(params, "operation")
	}
	model := paramStr(params, "model")
	status, errKind := auditStatusFromResp(resp, execErr)
	detail := map[string]string{}
	if subAction != "" {
		detail["sub_action"] = subAction
	}
	if model != "" {
		detail["model"] = model
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}
	summary := "Ollama 服务动作"
	if subAction != "" {
		summary = fmt.Sprintf("Ollama 服务动作: %s", subAction)
	}
	s.auditRecord(r, AuditCategoryAIEndpoints, "ai_ollama_action", nodeID, model, status, summary, detail)
}

// auditNetProbe 记 net_probe：成功或执行失败均记（契约冻结），detail 记 host/port/mode/error_kind。
// 红线：参数里若有明文密码类字段绝不放入 detail（本实现只挑白名单字段：host/port/mode）。
func (s *Server) auditNetProbe(r *http.Request, nodeID string, params map[string]any, resp *protocol.CommandResponse, execErr error) {
	host := paramStr(params, "host")
	mode := paramStr(params, "mode")
	detail := map[string]string{}
	if host != "" {
		detail["host"] = host
	}
	if p, ok := params["port"].(float64); ok && p > 0 {
		detail["port"] = strconv.Itoa(int(p))
	}
	if mode != "" {
		detail["mode"] = mode
	}

	status := AuditStatusSuccess
	errKind := ""
	switch {
	case execErr != nil:
		status = AuditStatusFailed
		errKind = "exec_error"
	case resp == nil || !resp.OK:
		status = AuditStatusFailed
		// 优先取 Agent 结构化探测结果里的 error_kind（dns/timeout/refused/tls/http/invalid/other），
		// 其次按传输错误粗分；绝不把原始错误文案放入 detail（可能含敏感上下文）。
		errKind = "agent_error"
		if resp != nil && resp.Data != nil {
			if ek, ok := resp.Data["error_kind"].(string); ok && ek != "" {
				errKind = ek
			}
		}
	}
	if errKind != "" {
		detail["error_kind"] = errKind
	}

	summary := "网络连通性探测"
	if host != "" && mode != "" {
		summary = fmt.Sprintf("网络探测 %s: %s (%s)", mode, host, status)
	}
	s.auditRecord(r, AuditCategoryNetProbe, protocol.ActionNetProbe, nodeID, host, status, summary, detail)
}

// ---------------- AI 端点审计包装 handler ----------------
// ai_monitor.go 为禁改文件：以下两个包装 handler 复刻原 handleUpsertManualAIEndpoint /
// handleDeleteManualAIEndpoint 的校验+store 调用+PollNode 逻辑（不调用原 handler），
// 成功后记审计（仅 name/engine/has_key，禁记 api_key），失败时记 failed。
// registerRoutes 已把 POST /api/v1/ai/endpoints 与 DELETE /api/v1/ai/endpoints/{id} 指向此处。

// handleUpsertManualAIEndpointAudit POST /api/v1/ai/endpoints（审计包装版）。
func (s *Server) handleUpsertManualAIEndpointAudit(w http.ResponseWriter, r *http.Request) {
	var ep protocol.ManualAIEndpoint
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&ep); err != nil {
		writeJSONError(w, http.StatusBadRequest, "端点配置格式无效")
		return
	}
	ep.NodeID = strings.TrimSpace(ep.NodeID)
	ep.Name = strings.TrimSpace(ep.Name)
	ep.Engine = strings.TrimSpace(ep.Engine)
	ep.URL = strings.TrimRight(strings.TrimSpace(ep.URL), "/")
	if ep.Engine == "" {
		ep.Engine = "openai"
	}
	if err := validateManualEndpoint(ep); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := s.store.GetNode(ep.NodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "所属节点不存在")
		return
	}
	saved, err := s.store.UpsertManualAIEndpoint(ep)
	if err != nil {
		// 审计：保存失败也记一条（不含任何 api_key 信息）。
		s.auditRecord(r, AuditCategoryAIEndpoints, "ai_endpoint_upsert", ep.NodeID, saved.Name,
			AuditStatusFailed, "保存 AI 端点失败", map[string]string{
				"error_kind": "store_failed",
			})
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("保存端点失败: %v", err))
		return
	}
	// 同步探测目标节点（有界），保证新注册端点立即可见（与原 handler 语义一致）。
	probeCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	s.aiMonitor.PollNode(probeCtx, saved.NodeID)

	// 审计埋点：仅 name/engine/has_key，红线——绝不记录 api_key 明文。
	s.auditRecord(r, AuditCategoryAIEndpoints, "ai_endpoint_upsert", saved.NodeID, saved.Name,
		AuditStatusSuccess, fmt.Sprintf("保存 AI 端点: %s (%s)", saved.Name, saved.Engine),
		map[string]string{
			"engine":      saved.Engine,
			"has_key":     strconv.FormatBool(saved.APIKey != ""),
			"endpoint_id": saved.ID,
		})

	masked := saved
	masked.HasKey = saved.APIKey != ""
	masked.APIKey = ""
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint": masked,
	})
}

// handleDeleteManualAIEndpointAudit DELETE /api/v1/ai/endpoints/{id}（审计包装版）。
// 删除前先取已有端点的 name/engine 快照（删后不可再取），审计仅记 name/engine/has_key。
func (s *Server) handleDeleteManualAIEndpointAudit(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少端点 ID")
		return
	}
	existing, exists := s.store.GetManualAIEndpoint(id)
	if !exists {
		writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 端点")
		return
	}
	if err := s.store.DeleteManualAIEndpoint(id); err != nil {
		s.auditRecord(r, AuditCategoryAIEndpoints, "ai_endpoint_delete", existing.NodeID, existing.Name,
			AuditStatusFailed, "删除 AI 端点失败", map[string]string{
				"engine":      existing.Engine,
				"endpoint_id": id,
			})
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing.NodeID != "" {
		go func(nodeID string) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			s.aiMonitor.PollNode(bgCtx, nodeID)
		}(existing.NodeID)
	}
	// 审计埋点：删除前快照的 name/engine/has_key，绝不记 api_key。
	s.auditRecord(r, AuditCategoryAIEndpoints, "ai_endpoint_delete", existing.NodeID, existing.Name,
		AuditStatusSuccess, fmt.Sprintf("删除 AI 端点: %s", existing.Name),
		map[string]string{
			"engine":      existing.Engine,
			"has_key":     strconv.FormatBool(existing.APIKey != ""),
			"endpoint_id": id,
		})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}
