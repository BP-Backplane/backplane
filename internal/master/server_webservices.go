package master

// Web 服务目标 CRUD 与指标采集聚合路由（注册于 registerWebservicesRoutes，
// 采集流程实现见 perf_analysis.go）。
//
// 安全红线：所有读响应均经 webSvcTargetToView 脱敏（Password 只写、APIKey 永不回显），
// 日志中严禁输出任何明文凭据。采集指标时仅将真实凭据注入下发给在线节点 Agent 的请求参数。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// webSvcCollectTimeout 放宽到 30s：自动发现 + 多目标状态探测可能整体耗时较长。
const webSvcCollectTimeout = 30 * time.Second

func (s *Server) registerWebservicesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/nodes/{id}/webservices-targets", s.handleListWebSvcTargets)
	mux.HandleFunc("PUT /api/v1/nodes/{id}/webservices-targets", s.handleUpsertWebSvcTarget)
	mux.HandleFunc("DELETE /api/v1/nodes/{id}/webservices-targets/{targetId}", s.handleDeleteWebSvcTarget)
	mux.HandleFunc("GET /api/v1/nodes/{id}/webservices-metrics", s.handleWebSvcMetrics)
	mux.HandleFunc("GET /api/v1/nodes/{id}/perf-analysis", s.handlePerfAnalysis)
}

// validWebSvcKind 校验目标 Kind 是否属于已知 Web 服务类型。
func validWebSvcKind(kind string) bool {
	switch kind {
	case protocol.WebSvcKindNginx, protocol.WebSvcKindApache,
		protocol.WebSvcKindPHPFPM, protocol.WebSvcKindMySQL,
		protocol.WebSvcKindTomcat:
		return true
	}
	return false
}

// handleListWebSvcTargets 返回节点全部已保存目标（脱敏视图）。节点不存在 404。
func (s *Server) handleListWebSvcTargets(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	list := s.wsTargets.listByNode(id)
	views := make([]protocol.WebSvcTargetView, 0, len(list))
	for _, cfg := range list {
		views = append(views, webSvcTargetToView(cfg))
	}
	writeJSON(w, http.StatusOK, map[string]any{"targets": views})
}

// handleUpsertWebSvcTarget 新增/更新一条 Web 服务目标配置。
// 校验 Kind 与 Name 非空；Password/APIKey 留空保留已存值；响应仅含脱敏视图。
func (s *Server) handleUpsertWebSvcTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var cfg protocol.WebSvcTargetConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&cfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, "目标配置请求体格式无效")
		return
	}
	cfg.ID = strings.TrimSpace(cfg.ID)
	cfg.Kind = strings.TrimSpace(cfg.Kind)
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.StatusURL = strings.TrimSpace(cfg.StatusURL)
	cfg.SocketPath = strings.TrimSpace(cfg.SocketPath)
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Username = strings.TrimSpace(cfg.Username)

	if !validWebSvcKind(cfg.Kind) {
		writeJSONError(w, http.StatusBadRequest, "目标类型无效（仅支持 nginx / apache / php-fpm / mysql / tomcat）")
		return
	}
	if cfg.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "请填写目标名称")
		return
	}
	// 端口校验：越界（含负值）一律 400。注意 protocol.WebSvcTargetConfig.Port 带
	// omitempty，显式传 0/-1 会被 JSON 编码省略、解码后落到零值，与「不填」不可区分，
	// 故 0 仍按「未配置」放行（维持既有行为，避免破坏前端可选端口语义）。
	if cfg.Port != 0 && (cfg.Port < 0 || cfg.Port > 65535) {
		writeJSONError(w, http.StatusBadRequest, "端口需在 1-65535 之间（不填请留空）")
		return
	}

	// 审计前置快照：仅取非敏感字段（红线——password/api_key 绝不入审计）。
	_, hadOld := s.wsTargets.findTarget(id, cfg.ID)
	saved, err := s.wsTargets.upsert(id, cfg)
	if err != nil {
		s.auditRecord(r, AuditCategoryWebservices, "webservices_target_upsert", id, cfg.Name, AuditStatusFailed,
			"保存 Web 服务目标失败", map[string]string{
				"node_id":         id,
				"kind":            cfg.Kind,
				"name":            cfg.Name,
				"has_credentials": "unknown",
			})
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("保存目标配置失败: %v", err))
		return
	}
	// 审计埋点（webservices 分类）：仅记 kind/name/url(host:port)/has_credentials 布尔标记，
	// 红线——password/api_key 原文绝不进入 detail。
	action := "webservices_target_upsert"
	if !hadOld {
		action = "webservices_target_create"
	}
	view := webSvcTargetToView(saved)
	// 红线：StatusURL 可能内嵌 user:pass@ 凭据，记审计前必须剥离 userinfo 段。
	urlSummary := auditSanitizeURL(saved.StatusURL)
	if urlSummary == "" && saved.Host != "" {
		urlSummary = saved.Host
		if saved.Port > 0 {
			urlSummary = fmt.Sprintf("%s:%d", saved.Host, saved.Port)
		}
	}
	hasCreds := "false"
	if saved.Password != "" || saved.APIKey != "" || saved.Username != "" {
		hasCreds = "true"
	}
	s.auditRecord(r, AuditCategoryWebservices, action, id, saved.Name, AuditStatusSuccess,
		fmt.Sprintf("保存 Web 服务目标: %s (%s)", saved.Name, saved.Kind), map[string]string{
			"node_id":         id,
			"kind":            saved.Kind,
			"name":            saved.Name,
			"url":             urlSummary,
			"has_credentials": hasCreds,
			"target_id":       saved.ID,
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"target": view,
	})
}

// handleDeleteWebSvcTarget 删除指定目标配置；目标不存在 404。
func (s *Server) handleDeleteWebSvcTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	targetID := strings.TrimSpace(r.PathValue("targetId"))
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	if targetID == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少目标 ID")
		return
	}
	// 删除前取快照仅用非敏感字段（kind/name/url 摘要）。
	snap, hasSnap := s.wsTargets.findTarget(id, targetID)
	removed, err := s.wsTargets.deleteTarget(id, targetID)
	if err != nil {
		s.auditRecord(r, AuditCategoryWebservices, "webservices_target_delete", id, "", AuditStatusFailed,
			"删除 Web 服务目标失败", map[string]string{"node_id": id, "target_id": targetID})
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("删除目标配置失败: %v", err))
		return
	}
	if !removed {
		writeJSONError(w, http.StatusNotFound, "未找到指定的 Web 服务目标")
		return
	}
	// 审计埋点：仅记快照的 kind/name/url 摘要，绝不记凭据。
	delDetail := map[string]string{"node_id": id, "target_id": targetID}
	delSummary := "删除 Web 服务目标"
	if hasSnap {
		delDetail["kind"] = snap.Kind
		delDetail["name"] = snap.Name
		if u := auditSanitizeURL(snap.StatusURL); u != "" {
			delDetail["url"] = u
		} else if snap.Host != "" {
			delDetail["url"] = snap.Host
		}
		delSummary = fmt.Sprintf("删除 Web 服务目标: %s", snap.Name)
	}
	s.auditRecord(r, AuditCategoryWebservices, "webservices_target_delete", id, "", AuditStatusSuccess, delSummary, delDetail)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// auditSanitizeURL 剥离 URL 中可能内嵌的 userinfo（user:pass@）凭据段：
// 解析失败或无 scheme/host 时退回原值去空格（Host/socket 路径类字段不含凭据语义）；
// 解析成功时仅保留 scheme://host/path，userinfo/query/fragment 一律丢弃。
// 供 webservices 审计埋点使用（红线：凭据绝不随 URL 进审计）。
func auditSanitizeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		// 非 URL 形态（如 socket 路径）：不含凭据段语义，原样保留。
		return raw
	}
	out := u.Scheme + "://" + u.Host
	if u.Path != "" && u.Path != "/" {
		out += u.Path
	}
	return out
}

// webSvcMetricsPayload 是 GET /webservices-metrics 的响应结构（与前端 NodeWebServicesView 对齐）。
type webSvcMetricsPayload struct {
	Discoveries     []protocol.WebSvcDiscovery `json:"discoveries"`
	Metrics         []protocol.WebSvcMetric    `json:"metrics"`
	CollectedAtUnix int64                      `json:"collected_at_unix"`
}

// handleWebSvcMetrics 经节点 Agent 下发自动发现 + 指标采集（注入节点已启用目标的真实凭据）。
// 节点不存在 404；节点离线 503；单侧失败合理降级（另一侧为空数组），双侧失败回 502 清晰错误。
func (s *Server) handleWebSvcMetrics(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	nodeRec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	if nodeRec.Status != graph.StatusOnline || !s.executor.HasSession(id) {
		writeJSONError(w, http.StatusServiceUnavailable, "节点当前离线，无法采集 Web 服务指标")
		return
	}

	payload, err := s.collectWebSvcMetrics(r.Context(), id)
	if err != nil {
		// 红线：502 回显前必须按该节点已存凭据脱敏，杜绝 Agent 错误泄露明文凭据。
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": s.redactErr(id, err)})
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// collectWebSvcMetrics 下发 ActionWebSvcDiscover 与 ActionWebSvcMetrics 并解析响应。
// 两个动作相互独立：单个失败仅记录降级，不影响另一侧结果；双双失败返回整体错误。
// 注：Agent 错误仅在此处记录为降级信息（不对外回显），若双侧失败其 msg 会在
// handleWebSvcMetrics 的 502 回显前经 s.redactErr 统一脱敏。
func (s *Server) collectWebSvcMetrics(ctx context.Context, nodeID string) (webSvcMetricsPayload, error) {
	targets := s.wsTargets.enabledByNode(nodeID)

	payload := webSvcMetricsPayload{
		Discoveries:     []protocol.WebSvcDiscovery{},
		Metrics:         []protocol.WebSvcMetric{},
		CollectedAtUnix: time.Now().Unix(),
	}

	var errs []string

	// 自动发现（不依赖用户配置，无凭据）。
	discCtx, cancelDisc := context.WithTimeout(ctx, webSvcCollectTimeout)
	discResp, discErr := s.executor.ExecuteCommand(discCtx, nodeID, protocol.CommandRequest{
		Action: protocol.ActionWebSvcDiscover,
	})
	cancelDisc()
	switch {
	case discErr != nil:
		errs = append(errs, fmt.Sprintf("自动发现失败: %v", discErr))
	case !discResp.OK:
		errs = append(errs, fmt.Sprintf("自动发现失败: %s", strings.TrimSpace(discResp.Error)))
	default:
		if discoveries := decodeAgentSlice[protocol.WebSvcDiscovery](discResp.Data, "discoveries"); len(discoveries) > 0 {
			payload.Discoveries = applyHasCredentials(discoveries, targets)
		}
	}

	// 指标采集（注入已启用目标的真实凭据）。
	metricsCtx, cancelMetrics := context.WithTimeout(ctx, webSvcCollectTimeout)
	metricsResp, metricsErr := s.executor.ExecuteCommand(metricsCtx, nodeID, protocol.CommandRequest{
		Action: protocol.ActionWebSvcMetrics,
		Params: map[string]any{"targets": targets},
	})
	cancelMetrics()
	switch {
	case metricsErr != nil:
		errs = append(errs, fmt.Sprintf("指标采集失败: %v", metricsErr))
	case !metricsResp.OK:
		errs = append(errs, fmt.Sprintf("指标采集失败: %s", strings.TrimSpace(metricsResp.Error)))
	default:
		if metrics := decodeAgentSlice[protocol.WebSvcMetric](metricsResp.Data, "metrics"); metrics != nil {
			payload.Metrics = metrics
		}
	}

	if len(payload.Discoveries) == 0 && len(payload.Metrics) == 0 && len(errs) > 0 {
		return webSvcMetricsPayload{}, &webSvcCollectError{msg: strings.Join(errs, "；")}
	}
	return payload, nil
}

// webSvcCollectError 包装聚合采集的整体失败信息（保持中文清晰错误）。
// SetPerfCacheTTLForTest 供单测注入缩短诊断缓存 TTL（仅限测试，生产勿用）。
func (s *Server) SetPerfCacheTTLForTest(d time.Duration) {
	s.perfMu.Lock()
	s.perfCacheTTL = d
	s.perfMu.Unlock()
}

type webSvcCollectError struct{ msg string }

func (e *webSvcCollectError) Error() string { return e.msg }

// applyHasCredentials 按节点已配置目标回填 discoveries[i].HasCredentials：
// 同一 Kind 且目标名称与发现名称（或发现监听端口与目标 Host:Port）匹配即视为已配置凭据入口。
// 注意：仅回填布尔标记，绝不把凭据本身写进响应。
func applyHasCredentials(discoveries []protocol.WebSvcDiscovery, targets []protocol.WebSvcTargetConfig) []protocol.WebSvcDiscovery {
	out := make([]protocol.WebSvcDiscovery, len(discoveries))
	copy(out, discoveries)
	for i := range out {
		if out[i].PIDs == nil {
			out[i].PIDs = []int{}
		}
		if out[i].ListenPorts == nil {
			out[i].ListenPorts = []int{}
		}
		if out[i].Endpoints == nil {
			out[i].Endpoints = []string{}
		}
		for _, t := range targets {
			if t.Kind != out[i].Kind {
				continue
			}
			name := strings.TrimSpace(out[i].Name)
			if strings.EqualFold(t.Name, name) {
				out[i].HasCredentials = true
				break
			}
			// 目标配置了 Host/Port 时，匹配发现目标的监听端口。
			if t.Host != "" && t.Port > 0 {
				for _, p := range out[i].ListenPorts {
					if p == t.Port {
						out[i].HasCredentials = true
						break
					}
				}
				if out[i].HasCredentials {
					break
				}
			}
		}
	}
	return out
}

// handlePerfAnalysis 聚合深度快照 + Web 服务指标 + 心跳趋势，走真实 DiagnosePerformance 规则引擎。
// 不带 refresh=1 且存在新鲜缓存时直接返回缓存；refresh=1 强制重采（防重入：并发时等待并复用进行中的结果）。
// S5 PAT 隔离：缓存始终保存完整内部报告；每条返回路径（新鲜缓存命中 / 等待在途采集 /
// 新完成采集 / 离线降级回退）都经 perfReportForPAT 生成授权特定副本（ai.read 缺失剔除
// AI findings，alerts.read 缺失剔除告警佐证行，重算 overall_severity）；节点作用域经
// scopeNodeAllowed 强制。
func (s *Server) handlePerfAnalysis(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	nodeRec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	scope := requestPATScope(r)
	if scope.active() && !scopeNodeAllowed(s, id, scope) {
		writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
		return
	}

	refresh := r.URL.Query().Get("refresh") == "1"
	task := &perfAnalysisTask{done: make(chan struct{})}
	// P1-21：缓存检查、在途检查与新任务注册在同一次锁获取内原子完成，
	// 杜绝「两个并发调用方都判定无任务、各自派发采集并互相覆盖注册」的竞态。
	// done 为完成即关闭通道 + 不可变 result：多个并发等待方都能收到结果。
	s.perfMu.Lock()
	cached, hasCached := s.perfCache[id]
	cacheFresh := !refresh && hasCached && time.Since(time.Unix(cached.AnalyzedAtUnix, 0)) < s.perfCacheTTL
	inFlight := s.perfFlight[id]
	if inFlight == nil && !cacheFresh {
		s.perfFlight[id] = task // 原子占位：本调用方成为唯一采集者
	}
	s.perfMu.Unlock()
	if cacheFresh {
		writeJSON(w, http.StatusOK, perfReportForPAT(cached, scope))
		return
	}
	if inFlight != nil {
		select {
		case <-inFlight.done:
			rep := inFlight.result
			if rep != nil {
				writeJSON(w, http.StatusOK, perfReportForPAT(rep, scope))
			} else {
				writeJSONError(w, http.StatusBadGateway, "性能深度采集失败，请确认节点在线且 agent 支持 perf_deep_snapshot 动作")
			}
		case <-r.Context().Done():
			writeJSONError(w, http.StatusServiceUnavailable, "请求已取消，诊断仍在后台进行，请稍后重试")
		}
		return
	}

	online := nodeRec.Status == graph.StatusOnline && s.executor.HasSession(id)
	// R2-P1-01：单一完成例程覆盖采集者的每一条退出路径（离线无缓存 503 / 采集
	// 失败 / 采集成功）：发布终态结果、恰好一次关闭 done、条件移除自己注册的任务。
	// 旧实现离线无缓存路径只删除任务不关 done，先拿到任务的并发等待方会一直阻塞
	// 到自身请求上下文取消。
	completeTask := func(rep *protocol.PerfAnalysisReport) {
		task.result = rep
		close(task.done)
		s.perfMu.Lock()
		if s.perfFlight[id] == task { // 只移除本采集者自己注册的任务
			delete(s.perfFlight, id)
		}
		s.perfMu.Unlock()
	}
	if !online && !hasCached {
		completeTask(nil)
		writeJSONError(w, http.StatusServiceUnavailable, "节点当前离线，无法执行性能深度采集（且尚无历史诊断缓存）")
		return
	}

	rep := s.runPerfAnalysis(r.Context(), id, online, hasCached, true)
	if rep != nil && online && rep.Snapshot != nil {
		// 红线：仅在线且拿到真实快照时才覆写缓存；离线（哪怕旧缓存已过 TTL）绝不用
		// 离线降级报告覆盖已有缓存，避免前端丢失最后一次有效诊断结果。
		s.perfMu.Lock()
		s.perfCache[id] = rep
		s.perfMu.Unlock()
	} else if rep != nil && !online {
		// 离线降级报告附加离线提示后原样返回，但不写入缓存。
		rep.Warnings = append(rep.Warnings, "节点当前离线，本报告为离线降级输出，未覆盖已有诊断缓存")
	}
	completeTask(rep)

	if rep == nil {
		writeJSONError(w, http.StatusBadGateway, "性能深度采集失败：节点未返回有效 PerfSnapshot，请确认节点在线且 agent 支持 perf_deep_snapshot 动作")
		return
	}
	writeJSON(w, http.StatusOK, perfReportForPAT(rep, scope))
}
