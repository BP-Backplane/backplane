package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// bmc_power 电源控制指令由独立的 BMC 模块注册，不修改 commands.go 注册表：
// 探测类指令（probe_redfish 等）走 commands.go init，写操作类电源指令走本文件 init。
func init() {
	registerCommand("bmc_power", handleBMCPower)
	registerTimeout("bmc_power", 30*time.Second)
	registerCommand("bmc_power_state", handleBMCPowerState)
	registerTimeout("bmc_power_state", 25*time.Second)
}

// handleBMCPower 解析 protocol.BmcPowerRequest 字段（target_ip/username/password/operation）
// 并调用 topology.ResetRedfishPower 下发 Redfish 电源指令。错误文本保留 401/403/dial/
// deadline 等原始语义，Master 侧可用 ClassifyBMCProbeError 归一化分类。
func handleBMCPower(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var powerReq protocol.BmcPowerRequest
	// 兼容嵌套参数 {"bmc_power_request": {...}} 与扁平参数（target_ip 等直接放 Params 顶层）。
	raw, ok := req.Params["bmc_power_request"]
	if !ok || raw == nil {
		raw = req.Params
	}
	if err := reencodeInto(raw, &powerReq); err != nil {
		return protocol.CommandResponse{OK: false, Error: "bmc_power 参数格式无效: " + err.Error()}
	}

	res, err := topology.ResetRedfishPower(ctx, powerReq.TargetIP, powerReq.Username, powerReq.Password, powerReq.Operation)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已对 BMC %s 下发电源指令 %s（ResetType=%s）", res.TargetIP, res.Operation, res.ResetType),
		Data:   map[string]any{"bmc_power": res},
	}
}

// handleBMCPowerState 解析 protocol.BmcPowerStateRequest（target_ip/username/password/system_id）
// 并调用 topology.ProbeRedfishPowerState 做一次轻量级新鲜 PowerState 探测（只读，不采集整机资产）。
// 返回 Data["bmc_power_state"] 直接序列化为 protocol.BmcPowerStateResult，与 Master 侧
// bmc_verification.go 的解码契约（observed_at_unix/verified/system_id）逐字段对齐。
func handleBMCPowerState(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	var stateReq protocol.BmcPowerStateRequest
	raw, ok := req.Params["bmc_power_state_request"]
	if !ok || raw == nil {
		raw = req.Params
	}
	if err := reencodeInto(raw, &stateReq); err != nil {
		return protocol.CommandResponse{OK: false, Error: "bmc_power_state 参数格式无效: " + err.Error()}
	}
	if stateReq.TargetIP == "" {
		return protocol.CommandResponse{OK: false, Error: "bmc_power_state 缺少 target_ip"}
	}

	res, err := topology.ProbeRedfishPowerState(ctx, stateReq.TargetIP, stateReq.Username, stateReq.Password, stateReq.SystemID)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK: true,
		Data: map[string]any{"bmc_power_state": protocol.BmcPowerStateResult{
			TargetIP:       strings.TrimSpace(res.TargetIP),
			PowerState:     res.PowerState,
			Health:         res.Health,
			SystemID:       res.SystemID,
			ObservedAtUnix: res.CollectedAt,
			Verified:       true,
		}},
	}
}

// reencodeInto 将 JSON 兼容值（map[string]any 等）经 JSON 转码后反序列化到目标结构体。
func reencodeInto(src any, dst any) error {
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
