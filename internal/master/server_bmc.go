package master

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
		s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusFailed,
			"BMC 电源指令下发失败", map[string]string{
				"action":     "bmc_power",
				"operation":  operation,
				"target_ip":  targetIP,
				"error_kind": "exec_error",
			})
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("经节点 %s 下发电源指令失败: %v", viaID, err))
		return
	}
	if !resp.OK {
		s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusFailed,
			"BMC 电源指令执行失败", map[string]string{
				"action":     "bmc_power",
				"operation":  operation,
				"target_ip":  targetIP,
				"error_kind": "agent_error",
			})
		writeJSONError(w, http.StatusBadGateway, bmcPowerDefaultErr(resp.Error))
		return
	}
	// 审计埋点：仅记 action/operation/target_ip，绝不记任何凭据。
	s.auditRecord(r, AuditCategoryBMCPower, "bmc_power", "", targetIP, AuditStatusSuccess,
		fmt.Sprintf("BMC 电源操作: %s", operation), map[string]string{
			"action":    "bmc_power",
			"operation": operation,
			"target_ip": targetIP,
			"via_node":  viaID,
		})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"via_node": viaID,
		"output":   resp.Output,
		"data":     resp.Data,
	})
}

// bmcPowerDefaultErr returns fallback when the agent error message is blank.
func bmcPowerDefaultErr(msg string) string {
	if strings.TrimSpace(msg) == "" {
		return "BMC 电源指令执行失败"
	}
	return strings.TrimSpace(msg)
}
