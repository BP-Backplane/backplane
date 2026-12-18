package master

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// BmcAcquireForTest 暴露 acquire 入口供 master_test 外部测试包直接驱动
// （与 HTTP handler 完全相同的受理路径），返回操作 ID/冲突 ID/冲突标志/错误。
func (s *Server) BmcAcquireForTest(targetIP, operation, username, password string) (string, string, bool, error) {
	op, conflictID, conflict, err := s.bmcVerifier.acquire(targetIP, operation, username, password, bmcAttribution{actor: "test", authMethod: "cookie", clientIP: "127.0.0.1"})
	if op == nil {
		return "", conflictID, conflict, err
	}
	return op.id, "", conflict, nil
}

// BmcMarkDispatchedForTest 暴露 markDispatched 供外部测试包驱动验证 worker。
func (s *Server) BmcMarkDispatchedForTest(opID, viaID, resetType, systemID string) {
	s.bmcVerifier.mu.Lock()
	op, ok := s.bmcVerifier.ops[opID]
	s.bmcVerifier.mu.Unlock()
	if !ok {
		return
	}
	s.bmcVerifier.markDispatched(op, viaID, resetType, systemID)
}

// BmcOperationStatusForTest 返回指定操作的验证状态（空串表示不存在）。
func (s *Server) BmcOperationStatusForTest(opID string) string {
	s.bmcVerifier.mu.Lock()
	defer s.bmcVerifier.mu.Unlock()
	op, ok := s.bmcVerifier.ops[opID]
	if !ok {
		return ""
	}
	return op.verificationStatus
}

// handleBMCPowerPower dispatches a BMC power action (protocol.BmcPowerRequest) through an
// online proxy node's agent: it validates target/operation, enforces the confirm gate for
// destructive off/cycle, resolves stored credentials when none are supplied, picks a proxy
// via selectProxyForTarget, and forwards the bmc_power command via the executor.
// Status codes mirror the probe path: 400 validation/confirm, 503 no online proxy,
// 502 proxy execution failure, 200 success.
func (s *Server) handleBMCPowerPower(w http.ResponseWriter, r *http.Request) {
	var req protocol.BmcPowerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "电源控制请求格式无效")
		return
	}
	targetIP := strings.TrimSpace(req.TargetIP)
	if _, err := netip.ParseAddr(targetIP); err != nil {
		writeJSONError(w, http.StatusBadRequest, "target_ip 必须为合法 IP 地址")
		return
	}
	operation := strings.ToLower(strings.TrimSpace(req.Operation))
	switch operation {
	case "on", "off", "cycle":
	default:
		writeJSONError(w, http.StatusBadRequest, "operation 必须为 on/off/cycle")
		return
	}
	// 破坏性操作（断电/重启）必须显式 confirm:true，防止误触。
	if (operation == "off" || operation == "cycle") && !req.Confirm {
		writeJSONError(w, http.StatusBadRequest, "off/cycle 为危险操作，必须在请求中携带 confirm:true")
		return
	}

	username := strings.TrimSpace(req.Username)
	password := req.Password
	if username == "" || password == "" {
		// 未显式传凭据时解析已存 custom/default 凭据（与探测链路同一 applianceMu 锁语义）。
		s.applianceMu.RLock()
		savedUser, savedPass, _ := s.resolveBMCCredentialLocked(targetIP)
		s.applianceMu.RUnlock()
		if username == "" {
			username = savedUser
		}
		if password == "" && username != "" && username == savedUser {
			password = savedPass
		}
	}

	viaID := s.selectProxyForTarget(targetIP)
	if viaID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "当前没有在线节点可用于代理下发 BMC 电源指令")
		return
	}

	// 每目标 IP 操作锁：上一个电源操作仍在验证中时拒绝冲突指令（409）。
	// 凭据与审计归因随操作在内存中携带：验证探测 bmc_power_state 复用同一凭据，
	// 异步验证完成的审计沿用原始请求的 actor/auth_method/credential_id/client_ip。
	op, conflictOpID, conflict, acquireErr := s.bmcVerifier.acquire(targetIP, operation, username, password, attributionFromRequest(r))
	if acquireErr != nil {
		// P1-04: Server 关闭中（cancelAll 已置 closed）——受理前拒绝，绝不派发物理指令。
		writeJSONError(w, http.StatusServiceUnavailable, "BMC 电源验证管理器已关闭，请稍后重试")
		return
	}
	if conflict {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("该 BMC 已有电源操作 %s 正在验证中，请等待其结束", conflictOpID))
		return
	}

	cmdCtx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	resp, err := s.executor.ExecuteCommand(cmdCtx, viaID, protocol.CommandRequest{
		Action: "bmc_power",
		Params: map[string]any{
			"bmc_power_request": map[string]any{
				"target_ip": targetIP,
				"username":  username,
				"password":  password,
				"operation": operation,
				"confirm":   req.Confirm,
			},
		},
	})
	if err != nil {
		// 审计（bmc_power 分类）：失败也记；红线——绝不记录密码/username 凭据细节。
		s.bmcVerifier.markDispatchFailed(op, err)
		s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusFailed,
			"BMC 电源指令下发失败", map[string]string{
				"action":              "bmc_power",
				"operation":           operation,
				"target_ip":           targetIP,
				"operation_id":        op.id,
				"error_kind":          "exec_error",
				"verification_status": protocol.BmcOperationStatusIndeterminate,
			})
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":                  false,
			"error":               fmt.Sprintf("经节点 %s 下发电源指令失败: %v", viaID, err),
			"operation_id":        op.id,
			"dispatch_status":     protocol.BmcDispatchStatusFailed,
			"verification_status": protocol.BmcOperationStatusIndeterminate,
		})
		return
	}
	if !resp.OK {
		agentErr := fmt.Errorf("%s", resp.Error)
		s.bmcVerifier.markDispatchFailed(op, agentErr)
		s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusFailed,
			"BMC 电源指令执行失败", map[string]string{
				"action":              "bmc_power",
				"operation":           operation,
				"target_ip":           targetIP,
				"operation_id":        op.id,
				"error_kind":          "agent_error",
				"verification_status": protocol.BmcOperationStatusIndeterminate,
			})
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"ok":                  false,
			"error":               bmcPowerDefaultErr(resp.Error),
			"operation_id":        op.id,
			"dispatch_status":     protocol.BmcDispatchStatusFailed,
			"verification_status": protocol.BmcOperationStatusIndeterminate,
		})
		return
	}
	// 审计埋点：仅记 action/operation/target_ip/operation_id，绝不记任何凭据。
	s.bmcVerifier.markDispatched(op, viaID, bmcResetTypeFromData(resp.Data), bmcSystemIDFromData(resp.Data))
	s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusSuccess,
		fmt.Sprintf("BMC 电源操作: %s", operation), map[string]string{
			"action":          "bmc_power",
			"operation":       operation,
			"target_ip":       targetIP,
			"operation_id":    op.id,
			"via_node":        viaID,
			"dispatch_status": protocol.BmcDispatchStatusDispatched,
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                  true,
		"via_node":            viaID,
		"output":              resp.Output,
		"data":                resp.Data,
		"operation_id":        op.id,
		"dispatch_status":     protocol.BmcDispatchStatusDispatched,
		"verification_status": protocol.BmcOperationStatusVerifying,
	})
}

// bmcResetTypeFromData 从 bmc_power 指令响应的 Data 中提取实际下发的 ResetType。
func bmcResetTypeFromData(data map[string]any) string {
	if data == nil {
		return ""
	}
	if pw, ok := data["bmc_power"].(map[string]any); ok {
		if rt, ok := pw["reset_type"].(string); ok {
			return rt
		}
	}
	return ""
}

// bmcSystemIDFromData 从 bmc_power 指令响应的 Data 中提取派发的 Redfish System Id，
// 验证探测 bmc_power_state 钉住同一 System（多 System 刀箱场景防止观测串到别的节点）。
func bmcSystemIDFromData(data map[string]any) string {
	if data == nil {
		return ""
	}
	if pw, ok := data["bmc_power"].(map[string]any); ok {
		if sid, ok := pw["system_id"].(string); ok {
			return sid
		}
	}
	return ""
}

// handleGetBmcOperation 返回指定 operation_id 的电源操作验证进度（GET /api/v1/bmc/operations/{id}）。
func (s *Server) handleGetBmcOperation(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "operation_id 不能为空")
		return
	}
	op, ok := s.bmcVerifier.get(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "电源操作不存在或已清理")
		return
	}

	out := protocol.BmcOperationInspect{
		OperationID:        op.id,
		TargetIP:           op.targetIP,
		Operation:          op.operation,
		ResetType:          op.resetType,
		DispatchStatus:     op.dispatchStatus,
		DispatchError:      op.dispatchError,
		VerificationStatus: op.verificationStatus,
		ViaNode:            op.viaNode,
		ElapsedMs:          time.Since(op.startedAt).Milliseconds(),
	}
	if !op.verifiedAt.IsZero() {
		out.VerifiedAtUnix = op.verifiedAt.Unix()
	}
	// 受控主机恢复验证状态（仅对 cycle 有意义）：与电源验证分开追踪。
	if op.operation == topology.BmcPowerOperationCycle {
		switch op.agentRecovery {
		case "recovered":
			out.AgentRecovery = "recovered"
		case "unavailable":
			out.AgentRecovery = "unavailable"
		default:
			// 归一化：验证状态已终态（indeterminate/timed_out/waiting_agent）但
			// agent_recovery 残留 waiting（如重启恢复的落盘记录）时收敛为
			// unavailable——没有存活 worker 推进恢复追踪，绝不报告 waiting。
			switch op.verificationStatus {
			case protocol.BmcOperationStatusIndeterminate, protocol.BmcOperationStatusTimedOut,
				protocol.BmcOperationStatusWaitingAgent:
				out.AgentRecovery = "unavailable"
			default:
				out.AgentRecovery = "waiting"
			}
		}
	}
	// 最近一次通过绑定校验的新鲜 PowerState 观测（bmc_power_state 探测快照）。
	if op.lastPowerState != "" {
		out.LastPowerState = op.lastPowerState
		out.LastObservedAtUnix = op.lastObservedAt
	}
	writeJSON(w, http.StatusOK, out)
}

// bmcPowerDefaultErr returns fallback when the agent error message is blank.
func bmcPowerDefaultErr(msg string) string {
	if strings.TrimSpace(msg) == "" {
		return "BMC 电源指令执行失败"
	}
	return strings.TrimSpace(msg)
}
func (s *Server) handleProbeAppliance(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ViaNodeID string `json:"via_node_id"`
		TargetIP  string `json:"target_ip"`
		Protocol  string `json:"protocol"` // "redfish" or "snmp"
		Username  string `json:"username"`
		Password  string `json:"password"`
		Community string `json:"community"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "探测请求格式无效")
		return
	}
	targetIP := strings.TrimSpace(body.TargetIP)
	if targetIP == "" {
		writeJSONError(w, http.StatusBadRequest, "请提供目标 IP 地址")
		return
	}

	viaID := strings.TrimSpace(body.ViaNodeID)
	if viaID == "" {
		viaID = s.selectProxyForTarget(targetIP)
	}
	if viaID == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "当前没有在线节点可用于代理探测")
		return
	}

	username := strings.TrimSpace(body.Username)
	password := body.Password

	protocolName := "redfish"
	community := ""
	if strings.EqualFold(body.Protocol, "snmp") {
		protocolName = "snmp"
		community = body.Community
	}
	outcome := s.probeBMCTarget(r.Context(), viaID, targetIP, protocolName, username, password, community)

	// 单目标探测保持旧接口语义：无代理节点回 503（noProxy 标志），探测失败回 502，成功回 200，避免影响现有前端调用方。
	if !outcome.resp.OK {
		status := http.StatusBadGateway
		if outcome.noProxy {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, outcome.resp)
		return
	}
	writeJSON(w, http.StatusOK, outcome.resp)
}

// MaxBatchProbeIPs 限制单次批量 BMC 探测的 IP 数量上限，防止放大代理探测负载。
const MaxBatchProbeIPs = 64

// maxBatchProbeConcurrency 限制批量探测同时下发到 Agent 的并发指令数。
const maxBatchProbeConcurrency = 8

// handleBatchProbeBMC 接受 IP 列表并做有界并发 Redfish 探测，复用单目标探测的核心链路
// （凭据解析 resolveBMCCredentialLocked、selectProxyForTarget 选代理、ExecuteCommand 分发 probe_redfish、
// applianceCache 缓存更新与 saveBMCStateLocked 持久化）。
func (s *Server) handleBatchProbeBMC(w http.ResponseWriter, r *http.Request) {
	var req protocol.BmcBatchProbeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "批量探测请求格式无效")
		return
	}
	ips := make([]string, 0, len(req.IPs))
	seen := make(map[string]struct{}, len(req.IPs))
	for _, raw := range req.IPs {
		ip := strings.TrimSpace(raw)
		if ip == "" {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请至少提供一个目标 IP 地址")
		return
	}
	if len(ips) > MaxBatchProbeIPs {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("单次批量探测最多 %d 个 IP（当前 %d）", MaxBatchProbeIPs, len(ips)))
		return
	}

	results := make([]protocol.BmcBatchProbeItem, len(ips))
	sem := make(chan struct{}, maxBatchProbeConcurrency)
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func(idx int, targetIP string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-r.Context().Done():
				results[idx] = protocol.BmcBatchProbeItem{IP: targetIP, Error: "请求已取消", ErrorKind: protocol.BmcErrorOther}
				return
			}
			start := time.Now()
			outcome := s.probeBMCTarget(r.Context(), "", targetIP, "redfish", "", "", "")
			item := protocol.BmcBatchProbeItem{
				IP:        targetIP,
				OK:        outcome.resp.OK,
				ElapsedMs: time.Since(start).Milliseconds(),
			}
			if !item.OK {
				item.Error = strings.TrimSpace(outcome.resp.Error)
				if item.Error == "" {
					item.Error = "probe failed without telemetry"
				}
				item.ErrorKind = ClassifyBMCProbeError(item.Error)
			}
			results[idx] = item
		}(i, ip)
	}
	wg.Wait()

	// 批量探测的内存态（LastError/LastProbedAt/applianceCache）已在各 goroutine 内按锁语义更新，
	// 这里统一落盘一次，避免最多 64 次重复写盘。saveBMCStateLocked 以原子 tmp+rename 写文件，
	// 与并发中的 probe_redfish 单目标落盘互不冲突。
	s.applianceMu.RLock()
	_ = s.saveBMCStateLocked()
	s.applianceMu.RUnlock()

	writeJSON(w, http.StatusOK, protocol.BmcBatchProbeResponse{Results: results})
}

// probeOutcome 携带探测结果与「无可用代理」标志，调用方据此区分 503（无代理）与 502（代理执行失败），
// 不再依赖错误消息文本匹配。
type probeOutcome struct {
	resp    *protocol.CommandResponse
	noProxy bool
}

// probeBMCTarget 复用单目标探测核心逻辑：选代理节点、解析缓存凭据、经 Agent 执行 probe_redfish，
// 并在 applianceMu 锁语义下更新缓存与持久化错误状态。viaID 为空时自动选择代理。
func (s *Server) probeBMCTarget(ctx context.Context, viaID, targetIP, protocolName, username, password, community string) probeOutcome {
	viaID = strings.TrimSpace(viaID)
	if viaID == "" {
		viaID = s.selectProxyForTarget(targetIP)
	}
	if viaID == "" {
		return probeOutcome{resp: &protocol.CommandResponse{OK: false, Error: "当前没有在线节点可用于代理探测"}, noProxy: true}
	}

	if !strings.EqualFold(protocolName, "snmp") {
		s.applianceMu.RLock()
		savedUser, savedPass, _ := s.resolveBMCCredentialLocked(targetIP)
		s.applianceMu.RUnlock()
		if username == "" && password == "" {
			username = savedUser
			password = savedPass
		} else if username != "" && password == "" && username == savedUser {
			password = savedPass
		}
	}

	action := "probe_redfish"
	params := map[string]any{
		"target_ip": targetIP,
		"username":  username,
		"password":  password,
	}
	if strings.EqualFold(protocolName, "snmp") {
		action = "probe_snmp"
		params = map[string]any{
			"target_ip": targetIP,
			"community": community,
		}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	resp, err := s.executor.ExecuteCommand(cmdCtx, viaID, protocol.CommandRequest{
		Action: action,
		Params: params,
	})
	nowUnix := time.Now().Unix()
	if err != nil {
		s.applianceMu.Lock()
		s.bmcAuth.LastError[targetIP] = err.Error()
		s.bmcAuth.LastProbedAt[targetIP] = nowUnix
		_ = s.saveBMCStateLocked()
		s.applianceMu.Unlock()
		return probeOutcome{resp: &protocol.CommandResponse{OK: false, Error: err.Error()}}
	}

	s.applianceMu.Lock()
	s.bmcAuth.LastProbedAt[targetIP] = nowUnix
	if resp.OK && resp.Data != nil {
		s.bmcAuth.LastError[targetIP] = ""
		s.applianceCache[targetIP] = resp.Data
	} else {
		errMsg := strings.TrimSpace(resp.Error)
		if errMsg == "" {
			errMsg = "probe failed without telemetry"
		}
		s.bmcAuth.LastError[targetIP] = errMsg
	}
	_ = s.saveBMCStateLocked()
	s.applianceMu.Unlock()

	if resp.OK && resp.Data != nil {
		// P1-01：owner_node_id 供受限令牌的 appliance 事件作用域过滤（见 events.go
		// wsEventInScope）——事件按目标 BMC 的归属节点判定，而非执行探测的代理节点。
		s.events.Publish("appliance_updated", viaID, map[string]any{
			"target_ip":     targetIP,
			"owner_node_id": s.bmcOwnerNodeID(targetIP),
			"data":          resp.Data,
		})
	}
	return probeOutcome{resp: resp}
}

// ClassifyBMCProbeError 将探测失败信息归一化为 timeout/auth/unreachable/tls/other 五类，便于前端按类提示与重试。
// 匹配顺序刻意安排：网络连接不可达（含 dial ...: i/o timeout）先归 unreachable，
// 其后才是通用 timeout/deadline；TLS 证书问题先于认证失败（避免证书报错被 401/403 语义吞掉）。
func ClassifyBMCProbeError(errMsg string) protocol.BmcErrorKind {
	lower := strings.ToLower(errMsg)
	switch {
	// 1. 网络连接不可达：优先于通用超时，确保 "dial tcp ...: i/o timeout"、connection refused、no route 等归 unreachable。
	case strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "no route") || strings.Contains(lower, "unreachable") ||
		strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host"):
		return protocol.BmcErrorUnreachable
	// 2. TLS/证书问题：先于认证失败匹配。
	case strings.Contains(lower, "x509") || strings.Contains(lower, "tls") || strings.Contains(lower, "certificate"):
		return protocol.BmcErrorTLS
	// 3. 认证/授权失败。
	case strings.Contains(lower, "401") || strings.Contains(lower, "403") || strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "forbidden") || strings.Contains(lower, "authentication"):
		return protocol.BmcErrorAuth
	// 4. 通用超时（此时已排除 dial 层 i/o timeout）。
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") || strings.Contains(lower, "超时"):
		return protocol.BmcErrorTimeout
	default:
		return protocol.BmcErrorOther
	}
}

func (s *Server) selectProxyForTarget(targetIP string) string {
	nodes := s.store.ListNodes()
	liveOnline := make([]NodeRecord, 0, len(nodes))
	for _, n := range nodes {
		if n.Status == graph.StatusOnline && s.executor.HasSession(n.ID) {
			liveOnline = append(liveOnline, n)
		}
	}
	if len(liveOnline) == 0 {
		// Fall back to StatusOnline if Hub has no live sessions tracked (e.g. unit tests with mocked Hub).
		for _, n := range nodes {
			if n.Status == graph.StatusOnline {
				liveOnline = append(liveOnline, n)
			}
		}
	}
	if len(liveOnline) == 0 {
		return ""
	}
	sort.Slice(liveOnline, func(i, j int) bool { return liveOnline[i].ID < liveOnline[j].ID })

	// 1. Prefer an active node that observed targetIP in its ARP table.
	for _, n := range liveOnline {
		if rep, ok := s.store.GetTopologyReport(n.ID); ok {
			for _, subNode := range rep.Graph.Nodes {
				if subNode.ID != n.ID || subNode.Metadata == nil {
					continue
				}
				if rawARPs, ok := subNode.Metadata["arp_neighbors"].([]any); ok {
					for _, item := range rawARPs {
						if m, ok := item.(map[string]any); ok && fmt.Sprint(m["ip"]) == targetIP {
							return n.ID
						}
					}
				}
			}
		}
	}

	// 2. Next, prefer an active node on a matching CIDR subnet (longest prefix first).
	if targetAddr, err := netip.ParseAddr(strings.TrimSpace(targetIP)); err == nil {
		bestID := ""
		bestBits := -1
		for _, n := range liveOnline {
			for _, pfx := range parseHostCIDRs(n.Host) {
				if pfx.Contains(targetAddr) && pfx.Bits() > bestBits {
					bestBits = pfx.Bits()
					bestID = n.ID
				}
			}
		}
		if bestID != "" {
			return bestID
		}
	}

	// 3. Deterministic fallback to first active node.
	return liveOnline[0].ID
}

// bmcOwnerNodeID 解析目标 IP 的归属受管节点（Host.BMC.IP 精确匹配）。无法归属
// （手工探测的、未配置归属节点的 BMC IP）返回 ""，调用方据此对受限令牌 fail-closed。
func (s *Server) bmcOwnerNodeID(targetIP string) string {
	targetIP = strings.TrimSpace(targetIP)
	if targetIP == "" {
		return ""
	}
	for _, n := range s.store.ListNodes() {
		if strings.TrimSpace(n.Host.BMC.IP) == targetIP {
			return n.ID
		}
	}
	return ""
}

// BmcDeviceRecord combines auto-discovered BMC ARP/port metadata with cached Redfish telemetry, credential status, and owning host mapping.
type BmcDeviceRecord struct {
	IP              string         `json:"ip"`
	MAC             string         `json:"mac,omitempty"`
	Vendor          string         `json:"vendor,omitempty"`
	ManagedNodeID   string         `json:"managed_node_id,omitempty"`
	ManagedHostname string         `json:"managed_hostname,omitempty"`
	ManagedHostIP   string         `json:"managed_host_ip,omitempty"`
	OpenPorts       []any          `json:"open_ports,omitempty"`
	SeenBy          []string       `json:"seen_by,omitempty"`
	Redfish         map[string]any `json:"redfish,omitempty"`
	AuthSource      string         `json:"auth_source"`
	AuthUsername    string         `json:"auth_username,omitempty"`
	HasPassword     bool           `json:"has_password"`
	LastError       string         `json:"last_error,omitempty"`
	LastProbedAt    int64          `json:"last_probed_at,omitempty"`
}

func (s *Server) bmcStatePath() string {
	if strings.TrimSpace(s.cfg.DataDir) == "" {
		return ""
	}
	return filepath.Join(s.cfg.DataDir, "bmc_credentials.json")
}

func (s *Server) loadBMCState() {
	p := s.bmcStatePath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			// First-ever start with no bmc_credentials.json: clean empty state.
			return
		}
		s.logger.Printf("warning: failed to read %s: %v", p, err)
		s.applianceMu.Lock()
		s.bmcLoadFailed = true
		s.applianceMu.Unlock()
		return
	}
	var loaded bmcPersistedState
	if err := json.Unmarshal(raw, &loaded); err != nil {
		s.logger.Printf("warning: failed to parse %s: %v", p, err)
		s.applianceMu.Lock()
		s.bmcLoadFailed = true
		s.applianceMu.Unlock()
		return
	}
	s.applianceMu.Lock()
	defer s.applianceMu.Unlock()
	if loaded.PerHostAuth == nil {
		loaded.PerHostAuth = make(map[string]BmcCredential)
	}
	if loaded.LastError == nil {
		loaded.LastError = make(map[string]string)
	}
	if loaded.LastProbedAt == nil {
		loaded.LastProbedAt = make(map[string]int64)
	}
	s.bmcAuth = loaded
}

func (s *Server) saveBMCStateLocked() error {
	p := s.bmcStatePath()
	if p == "" {
		return nil
	}
	if s.bmcLoadFailed {
		return fmt.Errorf("bmc_credentials.json load failed: refusing auto-persist overwrite")
	}
	raw, err := json.MarshalIndent(s.bmcAuth, "", "  ")
	if err != nil {
		return err
	}
	// 手写 tmp+WriteFile+Rename 段收口为同包共享的 writeFileAtomic（atomic_file.go）：
	// 同样含父目录 MkdirAll 兜底、0600 权限、临时文件 defer 清理与原子 rename。
	// 原 MkdirAll 为 0750、writeFileAtomic 兜底为 0700——实际运行中 bmc_credentials.json
	// 的父目录（DataDir）总是先于本函数存在（NewServer 已建），MkdirAll 对已存在
	// 目录不生效、不改权限，行为等价。
	return writeFileAtomic(p, raw)
}

// ApplianceCacheSnapshot 返回 applianceCache 的只读快照副本，供测试与只读消费方使用。
func (s *Server) ApplianceCacheSnapshot(ip string) map[string]any {
	s.applianceMu.RLock()
	defer s.applianceMu.RUnlock()
	cached, ok := s.applianceCache[ip]
	if !ok {
		return nil
	}
	cp := make(map[string]any, len(cached))
	for k, v := range cached {
		cp[k] = v
	}
	return cp
}

func (s *Server) resolveBMCCredentialLocked(ip string) (username, password, source string) {
	if c, ok := s.bmcAuth.PerHostAuth[ip]; ok && strings.TrimSpace(c.Username) != "" {
		return strings.TrimSpace(c.Username), c.Password, "custom"
	}
	if strings.TrimSpace(s.bmcAuth.DefaultAuth.Username) != "" {
		return strings.TrimSpace(s.bmcAuth.DefaultAuth.Username), s.bmcAuth.DefaultAuth.Password, "default"
	}
	return "", "", "none"
}

func (s *Server) handleUpdateBMCCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope    string `json:"scope"`
		TargetIP string `json:"target_ip"`
		Username string `json:"username"`
		Password string `json:"password"`
		Clear    bool   `json:"clear"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "凭证请求格式无效")
		return
	}
	scope := strings.TrimSpace(strings.ToLower(body.Scope))
	if scope == "" {
		scope = "default"
	}
	if scope != "default" && scope != "host" {
		writeJSONError(w, http.StatusBadRequest, "作用域必须为 default 或 host")
		return
	}
	targetIP := strings.TrimSpace(body.TargetIP)
	if scope == "host" && targetIP == "" {
		writeJSONError(w, http.StatusBadRequest, "独立凭证必须指定目标 IP 地址")
		return
	}

	s.applianceMu.Lock()
	defer s.applianceMu.Unlock()

	// 先在深拷贝副本上完成变更，落盘成功后才发布到 s.bmcAuth：prev 保留操作前状态，
	// 持久化失败时回滚，保证内存凭据与 bmc_credentials.json 一致（否则 500 后探测链路
	// 会使用未落盘的凭据，重启即丢失）。bmcAuth 的所有读写都在 applianceMu 锁内，
	// 并发读者不会观察到半更新状态；落盘走 writeFileAtomic 的 tmp+rename，不会写坏文件。
	prev := s.bmcAuth
	next := prev.cloneBMCPersistedState()

	if body.Clear {
		if scope == "default" {
			next.DefaultAuth = BmcCredential{}
		} else {
			delete(next.PerHostAuth, targetIP)
		}
	} else {
		username := strings.TrimSpace(body.Username)
		if username == "" {
			writeJSONError(w, http.StatusBadRequest, "请输入用户名")
			return
		}
		password := body.Password
		if password == "" {
			if scope == "default" {
				password = next.DefaultAuth.Password
			} else if existing, ok := next.PerHostAuth[targetIP]; ok {
				password = existing.Password
			}
		}
		if password == "" {
			writeJSONError(w, http.StatusBadRequest, "请输入密码")
			return
		}
		cred := BmcCredential{Username: username, Password: password}
		if scope == "default" {
			next.DefaultAuth = cred
		} else {
			if next.PerHostAuth == nil {
				next.PerHostAuth = make(map[string]BmcCredential)
			}
			next.PerHostAuth[targetIP] = cred
		}
	}

	s.bmcAuth = next
	if err := s.saveBMCStateLocked(); err != nil {
		s.bmcAuth = prev
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("保存凭证失败: %v", err))
		return
	}
	// 显式管理员凭据更新即代表明确的替换意图：落盘成功后清除加载失败标记，
	// 恢复探测链路的自动持久化。（applianceMu 已在函数入口持有）
	s.bmcLoadFailed = false

	// 审计埋点（bmc_power 分类）：红线——绝不记录明文密码，仅记录是否携带/清除密码。
	auditTarget := targetIP
	if scope == "default" {
		auditTarget = "default"
	}
	clearFlag := "false"
	if body.Clear {
		clearFlag = "true"
	}
	hasPassword := "false"
	if !body.Clear && body.Password != "" {
		hasPassword = "true"
	}
	s.auditRecord(r, AuditCategoryBMCPower, "bmc_credentials_update", "", auditTarget,
		AuditStatusSuccess, fmt.Sprintf("更新 BMC 凭证（scope=%s）", scope),
		map[string]string{
			"scope":        scope,
			"target_ip":    auditTarget,
			"username":     strings.TrimSpace(body.Username),
			"has_password": hasPassword,
			"clear":        clearFlag,
		})

	resp := map[string]any{
		"ok": true,
		"default_auth": map[string]any{
			"configured":   strings.TrimSpace(s.bmcAuth.DefaultAuth.Username) != "" && s.bmcAuth.DefaultAuth.Password != "",
			"username":     strings.TrimSpace(s.bmcAuth.DefaultAuth.Username),
			"has_password": s.bmcAuth.DefaultAuth.Password != "",
		},
	}
	if scope == "host" {
		u, p, src := s.resolveBMCCredentialLocked(targetIP)
		resp["target_ip"] = targetIP
		resp["auth_source"] = src
		resp["auth_username"] = u
		resp["has_password"] = p != ""
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListBMCs(w http.ResponseWriter, r *http.Request) {
	byIP := make(map[string]*BmcDeviceRecord)
	seenMap := make(map[string]map[string]struct{})

	for _, n := range s.store.ListNodes() {
		rep, ok := s.store.GetTopologyReport(n.ID)
		if !ok {
			continue
		}
		for _, subNode := range rep.Graph.Nodes {
			if subNode.ID != n.ID || subNode.Metadata == nil {
				continue
			}
			rawARPs, ok := subNode.Metadata["arp_neighbors"].([]any)
			if !ok {
				continue
			}
			for _, item := range rawARPs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role, _ := m["role"].(string)
				if role != "BMC" {
					continue
				}
				ip := fmt.Sprint(m["ip"])
				if ip == "" {
					continue
				}
				if _, exists := byIP[ip]; !exists {
					mac := fmt.Sprint(m["mac"])
					vendor, _ := m["vendor"].(string)
					ports, _ := m["open_ports"].([]any)
					byIP[ip] = &BmcDeviceRecord{
						IP:        ip,
						MAC:       mac,
						Vendor:    vendor,
						OpenPorts: ports,
					}
					seenMap[ip] = make(map[string]struct{})
				}
				seenMap[ip][n.Host.Hostname] = struct{}{}
			}
		}
	}

	// Bind each host's locally-discovered IPMI BMC IP/MAC directly to its owning managed node.
	for _, n := range s.store.ListNodes() {
		bmcIP := strings.TrimSpace(n.Host.BMC.IP)
		bmcMAC := strings.ToLower(strings.TrimSpace(n.Host.BMC.MAC))
		if bmcIP == "" && bmcMAC == "" {
			continue
		}
		var targetRec *BmcDeviceRecord
		if bmcIP != "" {
			targetRec = byIP[bmcIP]
		}
		if targetRec == nil && bmcMAC != "" {
			for _, candidate := range byIP {
				if strings.EqualFold(candidate.MAC, bmcMAC) {
					targetRec = candidate
					break
				}
			}
		}
		if targetRec == nil && bmcIP != "" {
			targetRec = &BmcDeviceRecord{
				IP:     bmcIP,
				MAC:    bmcMAC,
				Vendor: strings.TrimSpace(n.Host.DMI.SysVendor),
			}
			byIP[bmcIP] = targetRec
			seenMap[bmcIP] = make(map[string]struct{})
		}
		if targetRec != nil {
			if targetRec.MAC == "" && bmcMAC != "" {
				targetRec.MAC = bmcMAC
			}
			targetRec.ManagedNodeID = n.ID
			targetRec.ManagedHostname = n.Host.Hostname
			if len(n.Host.PrimaryIPs) > 0 {
				targetRec.ManagedHostIP = n.Host.PrimaryIPs[0]
			}
		}
	}

	// Merge cached Redfish results (including any manually probed BMC IPs not in ARP)
	s.applianceMu.RLock()
	for ip, cached := range s.applianceCache {
		rf, hasRF := cached["redfish"].(map[string]any)
		if !hasRF {
			// Also handle typed *topology.RedfishTelemetry marshaled via JSON or direct map
			if _, ok := cached["redfish"]; !ok {
				continue
			}
		}
		rec, exists := byIP[ip]
		if !exists {
			rec = &BmcDeviceRecord{IP: ip, Vendor: "Manual Redfish"}
			byIP[ip] = rec
			seenMap[ip] = make(map[string]struct{})
		}
		if hasRF {
			rec.Redfish = rf
		} else {
			// Marshal/unmarshal generic struct from cached["redfish"] so JSON shape is uniform
			if b, err := json.Marshal(cached["redfish"]); err == nil {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					rec.Redfish = m
				}
			}
		}
	}
	for ip, rec := range byIP {
		u, p, src := s.resolveBMCCredentialLocked(ip)
		rec.AuthSource = src
		rec.AuthUsername = u
		rec.HasPassword = p != ""
		rec.LastError = s.bmcAuth.LastError[ip]
		rec.LastProbedAt = s.bmcAuth.LastProbedAt[ip]
	}
	defaultAuthUser := strings.TrimSpace(s.bmcAuth.DefaultAuth.Username)
	defaultAuthPass := s.bmcAuth.DefaultAuth.Password != ""
	s.applianceMu.RUnlock()

	list := make([]BmcDeviceRecord, 0, len(byIP))
	for ip, rec := range byIP {
		for host := range seenMap[ip] {
			rec.SeenBy = append(rec.SeenBy, host)
		}
		sort.Strings(rec.SeenBy)
		list = append(list, *rec)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].IP < list[j].IP
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"bmcs": list,
		"default_auth": map[string]any{
			"configured":   defaultAuthUser != "" && defaultAuthPass,
			"username":     defaultAuthUser,
			"has_password": defaultAuthPass,
		},
	})
}

type BmcCredential struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

type bmcPersistedState struct {
	DefaultAuth  BmcCredential            `json:"default_auth,omitempty"`
	PerHostAuth  map[string]BmcCredential `json:"per_host_auth,omitempty"`
	LastError    map[string]string        `json:"last_error,omitempty"`
	LastProbedAt map[string]int64         `json:"last_probed_at,omitempty"`
}

// cloneBMCPersistedState 返回状态深拷贝（三个 map 逐键复制，BmcCredential 为值类型直接复制）。
// handleUpdateBMCCredentials 用它把变更 stage 在副本上：落盘成功才整体替换 s.bmcAuth，
// 失败则回滚到操作前快照，避免 500 后内存与磁盘凭据不一致。
func (st bmcPersistedState) cloneBMCPersistedState() bmcPersistedState {
	cp := bmcPersistedState{DefaultAuth: st.DefaultAuth}
	if st.PerHostAuth != nil {
		cp.PerHostAuth = make(map[string]BmcCredential, len(st.PerHostAuth))
		for k, v := range st.PerHostAuth {
			cp.PerHostAuth[k] = v
		}
	}
	if st.LastError != nil {
		cp.LastError = make(map[string]string, len(st.LastError))
		for k, v := range st.LastError {
			cp.LastError[k] = v
		}
	}
	if st.LastProbedAt != nil {
		cp.LastProbedAt = make(map[string]int64, len(st.LastProbedAt))
		for k, v := range st.LastProbedAt {
			cp.LastProbedAt[k] = v
		}
	}
	return cp
}

// auditBMCPowerOperation 记录一条 bmc_power 分类的审计事件，用 operation_id 关联派发/验证记录。
// 红线：绝不记录任何 BMC 凭据（密码/username）。
func (s *Server) auditBMCPowerOperation(r *http.Request, op *bmcOperation, status AuditStatus, summary string, detail map[string]string) {
	full := map[string]string{
		"action":       "bmc_power",
		"operation":    op.operation,
		"target_ip":    op.targetIP,
		"operation_id": op.id,
	}
	for k, v := range detail {
		full[k] = v
	}
	s.auditRecord(r, AuditCategoryBMCPower, "bmc_power_verify", "", op.targetIP, status, summary, full)
}
