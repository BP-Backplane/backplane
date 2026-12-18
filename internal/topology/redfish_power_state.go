package topology

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Redfish PowerState 枚举值（来自 Redfish ComputerSystem 资源的 PowerState 字段）。
const (
	RedfishPowerStateOn      = "On"
	RedfishPowerStateOff     = "Off"
	RedfishPowerStateUnknown = "Unknown"
)

// RedfishPowerState 是一次轻量级新鲜 PowerState 探测的结果。
type RedfishPowerState struct {
	TargetIP    string `json:"target_ip"`
	PowerState  string `json:"power_state"`
	Health      string `json:"health,omitempty"`
	SystemID    string `json:"system_id,omitempty"`
	CollectedAt int64  `json:"collected_at_unix"`
}

// NormalizeRedfishPowerState 将任意大小写文本归一化为 RedfishPowerState 三值。
func NormalizeRedfishPowerState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on":
		return RedfishPowerStateOn
	case "off":
		return RedfishPowerStateOff
	default:
		return RedfishPowerStateUnknown
	}
}

// ProbeRedfishPowerState fetches a fresh read-only PowerState (+ Status health) from a
// /redfish/v1/Systems member, without collecting full chassis/thermal/inventory data.
// When systemID is non-empty the observation is strictly bound to the member whose Id
// matches (multi-system blade servers: the power action was dispatched to that exact
// System); no member matching systemID is an error — it must never silently fall back
// to another System. When systemID is empty, the first member reporting a PowerState
// is returned.
// Reuses the shared redfishClient session/Basic auth chain so probing errors keep
// ClassifyBMCProbeError-compatible semantics.
func ProbeRedfishPowerState(ctx context.Context, targetIP, username, password, systemID string) (*RedfishPowerState, error) {
	systemID = strings.TrimSpace(systemID)
	cli, err := newRedfishClient(targetIP, 20*time.Second)
	if err != nil {
		return nil, err
	}

	rootDoc, code, err := cli.getJSON(ctx, username, password, "/redfish/v1", 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Redfish HTTPS 连接失败: %w", err) //nolint:staticcheck // ST1005: 以专有名词 Redfish 开头
	}
	if code >= 400 {
		return nil, fmt.Errorf("Redfish /redfish/v1 返回异常状态 (HTTP %d)", code) //nolint:staticcheck // ST1005
	}
	cli.loginSession(ctx, username, password, "/redfish/v1", rootDoc)
	defer cli.release()

	systemsPath := odataLink(rootDoc, "Systems")
	if systemsPath == "" {
		systemsPath = "/redfish/v1/Systems"
	}
	sysCol, sc, err := cli.getJSON(ctx, username, password, systemsPath, 12*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Redfish 读取 Systems 集合失败: %w", err) //nolint:staticcheck // ST1005
	}
	if sc == 401 || sc == 403 {
		return nil, errors.New(cli.authFailureMessage(sc))
	}
	if sc == 200 {
		var fallback *RedfishPowerState
		for _, link := range allMemberODataIDs(sysCol, 8) {
			sysDoc, sc2, err2 := cli.getJSON(ctx, username, password, link, 12*time.Second)
			if err2 != nil || sc2 != 200 || sysDoc == nil {
				continue
			}
			state, _ := sysDoc["PowerState"].(string)
			if state == "" {
				continue
			}
			health := ""
			if status, ok := sysDoc["Status"].(map[string]any); ok {
				health, _ = status["Health"].(string)
			}
			id, _ := sysDoc["Id"].(string)
			res := &RedfishPowerState{
				TargetIP:    strings.TrimSpace(targetIP),
				PowerState:  NormalizeRedfishPowerState(state),
				Health:      health,
				SystemID:    id,
				CollectedAt: time.Now().UTC().Unix(),
			}
			if systemID != "" && strings.TrimSpace(id) == systemID {
				return res, nil
			}
			if systemID == "" && fallback == nil {
				fallback = res
			}
		}
		if fallback != nil {
			return fallback, nil
		}
		if systemID != "" {
			return nil, fmt.Errorf("Redfish Systems 集合中未找到 Id 为 %q 的 System", systemID) //nolint:staticcheck // ST1005
		}
	}
	return nil, fmt.Errorf("Redfish Systems 未返回任何带 PowerState 的成员 (HTTP %d)", sc) //nolint:staticcheck // ST1005
}
