// server_node.go — 节点布局保存、SPA 静态资源与节点指令下发 handler（自 server.go 纯结构拆分）。

package master

import (
	"context"
	"encoding/json"
	"fmt"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleSaveNodeLayout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.GetNode(id); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var layout map[string]NodeLayoutOverride
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&layout); err != nil {
		writeJSONError(w, http.StatusBadRequest, "拓扑布局请求格式无效")
		return
	}
	if err := s.store.SaveNodeLayout(id, layout); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "saved", "count": len(layout)})
}

func (s *Server) handleSPA(webFS fs.FS) http.Handler {
	fileServer := http.FileServerFS(webFS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSONError(w, http.StatusNotFound, "未找到目标接口")
			return
		}
		cleanPath := strings.TrimPrefix(r.URL.Path, "/")
		if cleanPath == "" {
			cleanPath = "index.html"
		}
		if _, err := fs.Stat(webFS, cleanPath); err != nil {
			// SPA fallback to index.html for client-side routes.
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fileServer.ServeHTTP(w, r2)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) handleNodeCommand(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	var req protocol.CommandRequest
	// P0-01 严格解析：单个 JSON 对象 + EOF（尾部数据/畸形 JSON 一律 400），
	// 与 withConsoleAuth 的严格解析语义一致——handler 解码的就是中间件校验过的
	// 那一个对象，杜绝尾随数据让两级解析看到不同命令。EOF 判定用第二次
	// Decode 必须返回 io.EOF（Decoder.More() 对尾部 } / ] 返回 false，会漏放）。
	cmdDec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024))
	var extra json.RawMessage
	if err := cmdDec.Decode(&req); err != nil || cmdDec.Decode(&extra) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "远程指令请求格式无效")
		return
	}
	if req.Action == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少指令动作参数 (action)")
		return
	}
	if s.cfg.ConsoleAuth != nil && !roleAllows(requestConsoleUser(r).Role, consoleCommandRole(req)) {
		writeJSONError(w, http.StatusForbidden, "当前角色无权执行此指令")
		return
	}
	// P0-01 双重收敛：受限令牌 bmc_power 已在 withConsoleAuth 403；此处针对
	// 精确解码后的命令再判定一次（防御纵深，杜绝任何中间件旁路）。
	if cred, ok := r.Context().Value(patCredentialKey{}).(*apiToken); ok && cred != nil {
		if denied, reason := patCommandDenial(cred, req); denied {
			writeJSONError(w, http.StatusForbidden, reason)
			return
		}
	}
	// bmc_power 旁路收敛：通用指令通道直达专用已验证端点（confirm 门禁/凭据解析/
	// bmcVerifier 跟踪/审计与 POST /api/v1/bmc/power 完全一致）。
	if req.Action == "bmc_power" {
		s.dispatchGenericBMCPower(w, r, req)
		return
	}
	var dmesgSinceIdx int
	if req.Action == "dmesg_logs" {
		if req.Params != nil {
			if v, ok := req.Params["since_idx"].(float64); ok && v > 0 {
				dmesgSinceIdx = int(v)
			}
		}
		// Attach last persisted log anchor so Agent can return only newly appended delta lines over Yamux.
		if existing := s.store.GetNodeKernelLogs(nodeID); len(existing) > 0 {
			last := existing[len(existing)-1]
			if req.Params == nil {
				req.Params = make(map[string]any)
			}
			req.Params["tail_anchor"] = map[string]any{
				"level":   last.Level,
				"time":    last.Time,
				"message": last.Message,
			}
		}
	}
	if req.Action == "ai_service_benchmark" && req.Params != nil {
		// P0-03 存储凭据绑定：manual_id 解析出的端点必须属于目标节点（节点绑定时），
		// 目标地址必须与存储端点一致（为空时以存储 URL 绑定覆写），受限令牌还须命中
		// 端点归属节点作用域——杜绝调用方携任意 endpoint 把存储 API Key 引流到外部地址。
		manualID := strings.TrimSpace(paramStr(req.Params, "manual_id"))
		if manualID != "" {
			ep, ok := s.store.GetManualAIEndpoint(manualID)
			if !ok {
				writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 服务端点")
				return
			}
			epURL := strings.TrimRight(strings.TrimSpace(ep.URL), "/")
			if ep.NodeID != "" && ep.NodeID != nodeID {
				writeJSONError(w, http.StatusForbidden, "AI 服务端点不属于该节点")
				return
			}
			if denied, reason := patAIBenchmarkEndpointDenied(s, ep.NodeID, requestPATScope(r)); denied {
				writeJSONError(w, http.StatusForbidden, reason)
				return
			}
			dest := strings.TrimRight(strings.TrimSpace(paramStr(req.Params, "endpoint")), "/")
			if epURL != "" {
				if dest == "" {
					req.Params["endpoint"] = epURL
				} else if dest != epURL {
					writeJSONError(w, http.StatusBadRequest, "AI 测速目标地址与存储端点不一致")
					return
				}
			}
			if paramStr(req.Params, "api_key") == "" && ep.APIKey != "" {
				req.Params["api_key"] = ep.APIKey
			}
		}
	}
	cmdCtx := r.Context()
	switch req.Action {
	case "apt_update", "apt_mirror_apply", "apt_sources_save",
		"pkg_update", "pkg_mirror_apply", "pkg_sources_save",
		"ai_ollama_action", "fs_set_perms":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 125*time.Second)
		defer cancel()
	case "ai_service_benchmark":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 50*time.Second)
		defer cancel()
	case protocol.ActionPkgCheckUpdates:
		// 只读升级检查（apt list --upgradable 等）收敛为 60s。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
	case protocol.ActionNetProbe, protocol.ActionNetFirewallStatus:
		// 网络诊断类指令收敛为 20s（原先落默认 130s 等待过长）。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
	case "ai_service_control":
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 40*time.Second)
		defer cancel()
	case protocol.ActionRuntimeList, protocol.ActionRuntimeLogs:
		// 运行时只读枚举/日志拉取收敛为 20s（与 net_probe 同款短超时，防挂死占用会话）。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
	case "fs_delete", protocol.ActionRuntimeControl:
		// 运行时控制与递归删除略大于 Agent 侧 60s 执行上限，取 65s。
		var cancel context.CancelFunc
		cmdCtx, cancel = context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
	}
	resp, err := s.executor.ExecuteCommand(cmdCtx, nodeID, req)
	if err != nil {
		// 传输层失败（超时/断流/无会话）：在 502 提前 return 前补记 failed 审计，
		// 否则其后的 recordAuditForNodeCommand 永不可达，exec_error 分支死代码。
		// 同一分派逻辑、同一白名单挑字段（绝不记原始错误文案与 params 敏感值）。
		s.recordAuditForNodeCommand(r, nodeID, &req, nil, err)
		writeJSON(w, http.StatusBadGateway, protocol.CommandResponse{OK: false, Error: err.Error()})
		return
	}
	if resp != nil && resp.OK && (req.Action == "ai_service_control" || req.Action == "ai_ollama_action") {
		go func(id string) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			s.aiMonitor.PollNode(bgCtx, id)
		}(nodeID)
	}
	if req.Action == "dmesg_logs" && resp != nil && resp.OK && resp.Data != nil {
		if rawBytes, mErr := json.Marshal(resp.Data); mErr == nil {
			var payload struct {
				Entries     []protocol.DmesgEntry `json:"entries"`
				Incremental bool                  `json:"incremental"`
			}
			if json.Unmarshal(rawBytes, &payload) == nil {
				if merged, storeErr := s.store.MergeNodeKernelLogs(nodeID, payload.Entries); storeErr == nil {
					respEntries := merged
					respIncremental := false
					if dmesgSinceIdx > 0 && dmesgSinceIdx <= len(merged) {
						respEntries = merged[dmesgSinceIdx:]
						respIncremental = true
					}
					resp.Output = fmt.Sprintf("已加载并保存 %d 条完整内核日志", len(merged))
					resp.Data = map[string]any{
						"entries":     respEntries,
						"total":       len(merged),
						"incremental": respIncremental,
					}
				}
			}
		}
	}
	// 写操作审计埋点（best-effort，绝不失败/阻塞业务响应）；net_firewall_status 只读不记。
	s.recordAuditForNodeCommand(r, nodeID, &req, resp, err)
	writeJSON(w, http.StatusOK, resp)
}
