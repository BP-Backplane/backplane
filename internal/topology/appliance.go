package topology

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RedfishTelemetry captures read-only BMC hardware inventory, power, and thermal metrics.
type RedfishTelemetry struct {
	TargetIP           string            `json:"target_ip"`
	Manufacturer       string            `json:"manufacturer,omitempty"`
	Model              string            `json:"model,omitempty"`
	SerialNumber       string            `json:"serial_number,omitempty"`
	BiosVersion        string            `json:"bios_version,omitempty"`
	BMCFirmwareVersion string            `json:"bmc_firmware_version,omitempty"`
	PowerState         string            `json:"power_state,omitempty"`
	Health             string            `json:"health,omitempty"`
	CPUCount           int               `json:"cpu_count,omitempty"`
	MemoryGiB          float64           `json:"memory_gib,omitempty"`
	PowerWatts         float64           `json:"power_watts,omitempty"`
	Temperatures       []SensorMetric    `json:"temperatures,omitempty"`
	Fans               []SensorMetric    `json:"fans,omitempty"`
	RawSummary         map[string]string `json:"raw_summary,omitempty"`
	CollectedAt        int64             `json:"collected_at_unix"`
}

// SensorMetric represents a temperature (°C) or fan (RPM) metric from Redfish Thermal.
type SensorMetric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// SNMPIface describes one interface read from MIB-II ifTable.
type SNMPIface struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	OperUp   bool   `json:"oper_up"`
	SpeedMbp int64  `json:"speed_mbps"`
}

// SNMPTelemetry captures read-only MIB-II system and interface state from a switch or router.
type SNMPTelemetry struct {
	TargetIP    string      `json:"target_ip"`
	SysName     string      `json:"sys_name,omitempty"`
	SysDescr    string      `json:"sys_descr,omitempty"`
	UptimeSec   int64       `json:"uptime_sec,omitempty"`
	PortsTotal  int         `json:"ports_total"`
	PortsUp     int         `json:"ports_up"`
	PortsDown   int         `json:"ports_down"`
	Interfaces  []SNMPIface `json:"interfaces,omitempty"`
	CollectedAt int64       `json:"collected_at_unix"`
}

// ProbeRedfish fetches read-only Redfish Systems and Chassis/Thermal/Power telemetry from a BMC IP.
// It tries Redfish Session Auth (X-Auth-Token, required by many Huawei iBMC & Inspur ISBMC firmwares)
// and falls back to HTTP Basic Auth, cleaning up created Redfish sessions on return.
func ProbeRedfish(ctx context.Context, targetIP, username, password string) (*RedfishTelemetry, error) {
	cli, err := newRedfishClient(targetIP, 30*time.Second)
	if err != nil {
		return nil, err
	}

	getJSON := func(path string) (map[string]any, int, error) {
		return cli.getJSON(ctx, username, password, path, 15*time.Second)
	}
	getJSONWithTimeout := func(path string, timeout time.Duration) (map[string]any, int, error) {
		return cli.getJSON(ctx, username, password, path, timeout)
	}

	rootDoc, code, err := getJSON("/redfish/v1")
	if err != nil {
		return nil, fmt.Errorf("Redfish HTTPS 连接失败: %w", err) //nolint:staticcheck // ST1005: 以专有名词 Redfish 开头
	}
	if code >= 400 {
		return nil, fmt.Errorf("Redfish /redfish/v1 返回异常状态 (HTTP %d)", code) //nolint:staticcheck // ST1005: 以专有名词 Redfish 开头
	}

	// Attempt Redfish Session Login when credentials are provided (required by Inspur/Huawei/Enginetech when BasicAuth is disabled)
	cli.loginSession(ctx, username, password, "/redfish/v1", rootDoc)
	defer cli.release()
	sessionAuthCode := cli.sessionAuthCode

	res := &RedfishTelemetry{
		TargetIP:    targetIP,
		CollectedAt: time.Now().UTC().Unix(),
		RawSummary:  map[string]string{},
	}
	if ver, ok := rootDoc["RedfishVersion"].(string); ok {
		res.RawSummary["redfish_version"] = ver
	}
	if name, ok := rootDoc["Name"].(string); ok && name != "" {
		res.RawSummary["service_name"] = name
	}

	// Read all System members (supports multi-node blade servers where Systems has >1 member).
	systemsPath := odataLink(rootDoc, "Systems")
	if systemsPath == "" {
		systemsPath = "/redfish/v1/Systems"
	}
	sysCol, sc, err := getJSON(systemsPath)
	if err == nil && (sc == 401 || sc == 403) {
		return nil, errors.New(cli.authFailureMessage(sc))
	}
	if err == nil && sc >= 500 && sessionAuthCode != 0 {
		return nil, errors.New(cli.authFailureMessage(sc))
	}
	if err == nil && sc == 200 {
		sysLinks := allMemberODataIDs(sysCol, 8)
		for idx, sysLink := range sysLinks {
			sysDoc, sc2, err2 := getJSON(sysLink)
			if err2 == nil && (sc2 == 401 || sc2 == 403) {
				if idx == 0 {
					return nil, fmt.Errorf("Redfish 读取系统详情被拒绝 (HTTP %d)：请检查 BMC 凭证", sc2) //nolint:staticcheck // ST1005: 以专有名词 Redfish 开头
				}
				continue
			}
			if err2 != nil || sc2 != 200 {
				continue
			}
			if res.Manufacturer == "" {
				res.Manufacturer, _ = sysDoc["Manufacturer"].(string)
			}
			if res.Model == "" {
				res.Model, _ = sysDoc["Model"].(string)
				if res.Model == "" {
					res.Model, _ = sysDoc["SKU"].(string)
				}
			}
			if res.SerialNumber == "" {
				res.SerialNumber, _ = sysDoc["SerialNumber"].(string)
			}
			if res.BiosVersion == "" {
				res.BiosVersion, _ = sysDoc["BiosVersion"].(string)
			}
			if res.PowerState == "" {
				res.PowerState, _ = sysDoc["PowerState"].(string)
			}
			if st, ok := sysDoc["Status"].(map[string]any); ok {
				if h, _ := st["Health"].(string); h != "" {
					res.Health = worseRedfishHealth(res.Health, h)
				}
			}
			if ps, ok := sysDoc["ProcessorSummary"].(map[string]any); ok {
				if cnt, ok := ps["Count"].(float64); ok {
					res.CPUCount += int(cnt)
				}
			}
			if ms, ok := sysDoc["MemorySummary"].(map[string]any); ok {
				if gib, ok := ms["TotalSystemMemoryGiB"].(float64); ok {
					res.MemoryGiB += gib
				}
			}
		}
	}

	managersPath := odataLink(rootDoc, "Managers")
	if managersPath == "" {
		managersPath = "/redfish/v1/Managers"
	}
	if collection, code, err := getJSONWithTimeout(managersPath, 5*time.Second); err == nil && code == 200 {
		links := allMemberODataIDs(collection, 8)
		for _, link := range links {
			manager, status, err := getJSONWithTimeout(link, 4*time.Second)
			if err != nil || status != 200 {
				continue
			}
			managerType, _ := manager["ManagerType"].(string)
			if managerType == "BMC" || len(links) == 1 && managerType == "" {
				res.BMCFirmwareVersion, _ = manager["FirmwareVersion"].(string)
				if res.BMCFirmwareVersion != "" {
					break
				}
			}
		}
	}

	// Read all Chassis Thermal & Power metrics (supporting both legacy /Thermal+/Power and
	// Redfish 1.13+ ThermalSubsystem/PowerSubsystem via @odata.id links).
	chassisPath := odataLink(rootDoc, "Chassis")
	if chassisPath == "" {
		chassisPath = "/redfish/v1/Chassis"
	}
	if chCol, cc, err := getJSON(chassisPath); err == nil && cc == 200 {
		chLinks := allMemberODataIDs(chCol, 8)
		multiChassis := len(chLinks) > 1
		for chIdx, chLink := range chLinks {
			chDoc, cc2, err := getJSON(chLink)
			if err != nil || cc2 != 200 {
				chDoc = nil
			}
			chPrefix := ""
			if multiChassis {
				chID, _ := chDoc["Id"].(string)
				if chID == "" {
					chID = fmt.Sprintf("Chassis%d", chIdx+1)
				}
				chPrefix = chID + " / "
			}
			if chDoc != nil {
				if res.Manufacturer == "" {
					res.Manufacturer, _ = chDoc["Manufacturer"].(string)
				}
				if res.Model == "" {
					res.Model, _ = chDoc["Model"].(string)
				}
				if res.SerialNumber == "" {
					res.SerialNumber, _ = chDoc["SerialNumber"].(string)
				}
				if res.PowerState == "" {
					res.PowerState, _ = chDoc["PowerState"].(string)
				}
			}

			// Thermal: follow @odata.id if present; fall back to legacy <chLink>/Thermal when ThermalSubsystem isn't advertised.
			thermalURL := odataLink(chDoc, "Thermal")
			if thermalURL == "" && odataLink(chDoc, "ThermalSubsystem") == "" {
				thermalURL = strings.TrimRight(chLink, "/") + "/Thermal"
			}
			gotThermal := false
			if thermalURL != "" {
				if thDoc, tc, err := getJSONWithTimeout(thermalURL, 12*time.Second); err == nil && tc == 200 {
					gotThermal = true
					appendLegacyThermal(res, thDoc, chPrefix)
				}
			}
			// Redfish 1.13+ fallback: ThermalSubsystem -> Fans + Sensors
			if !gotThermal {
				if tsURL := odataLink(chDoc, "ThermalSubsystem"); tsURL != "" {
					if tsDoc, tsc, err := getJSONWithTimeout(tsURL, 10*time.Second); err == nil && tsc == 200 {
						if fansURL := odataLink(tsDoc, "Fans"); fansURL != "" {
							if fansCol, fc, err := getJSONWithTimeout(fansURL, 10*time.Second); err == nil && fc == 200 {
								for _, fLink := range allMemberODataIDs(fansCol, 64) {
									if len(res.Fans) >= 128 {
										break
									}
									if fDoc, fc2, err := getJSONWithTimeout(fLink, 6*time.Second); err == nil && fc2 == 200 {
										if isRedfishAbsent(fDoc) {
											continue
										}
										name, _ := fDoc["Name"].(string)
										if sp, ok := fDoc["SpeedPercent"].(map[string]any); ok {
											if val, ok := sp["SpeedRPM"].(float64); ok {
												res.Fans = append(res.Fans, SensorMetric{Name: chPrefix + name, Value: val, Unit: "RPM"})
												continue
											}
											if val, ok := sp["Reading"].(float64); ok {
												res.Fans = append(res.Fans, SensorMetric{Name: chPrefix + name, Value: val, Unit: "%"})
												continue
											}
										}
									}
								}
							}
						}
					}
				}
				if sensURL := odataLink(chDoc, "Sensors"); sensURL != "" {
					if sCol, sc2, err := getJSONWithTimeout(sensURL, 10*time.Second); err == nil && sc2 == 200 {
						for _, sLink := range allMemberODataIDs(sCol, 64) {
							if len(res.Temperatures) >= 128 {
								break
							}
							if sDoc, sc3, err := getJSONWithTimeout(sLink, 6*time.Second); err == nil && sc3 == 200 {
								if isRedfishAbsent(sDoc) {
									continue
								}
								rtype, _ := sDoc["ReadingType"].(string)
								val, ok := sDoc["Reading"].(float64)
								if !ok {
									continue
								}
								name, _ := sDoc["Name"].(string)
								switch rtype {
								case "Temperature":
									res.Temperatures = append(res.Temperatures, SensorMetric{Name: chPrefix + name, Value: val, Unit: "°C"})
								case "Rotational":
									if len(res.Fans) < 128 {
										res.Fans = append(res.Fans, SensorMetric{Name: chPrefix + name, Value: val, Unit: "RPM"})
									}
								case "Power":
									if res.PowerWatts == 0 && val > 0 && strings.Contains(strings.ToLower(name), "total") {
										res.PowerWatts = val
									}
								}
							}
						}
					}
				}
			}

			// Power: follow @odata.id if present; fall back to legacy <chLink>/Power when PowerSubsystem isn't advertised.
			powerURL := odataLink(chDoc, "Power")
			if powerURL == "" && odataLink(chDoc, "PowerSubsystem") == "" {
				powerURL = strings.TrimRight(chLink, "/") + "/Power"
			}
			if powerURL != "" {
				if pwrDoc, pc, err := getJSONWithTimeout(powerURL, 10*time.Second); err == nil && pc == 200 {
					if pcList, ok := pwrDoc["PowerControl"].([]any); ok {
						for _, rawPC := range pcList {
							pcm, ok := rawPC.(map[string]any)
							if !ok {
								continue
							}
							if w, ok := pcm["PowerConsumedWatts"].(float64); ok && w > 0 {
								res.PowerWatts += w
							} else if pm, ok := pcm["PowerMetrics"].(map[string]any); ok {
								if avg, ok := pm["AverageConsumedWatts"].(float64); ok && avg > 0 {
									res.PowerWatts += avg
								}
							}
						}
					}
				}
			}
		}
	}

	if res.Model == "" && res.SerialNumber == "" && res.PowerState == "" && res.BiosVersion == "" && res.BMCFirmwareVersion == "" {
		if sessionAuthCode != 0 {
			return nil, fmt.Errorf("Redfish 会话认证失败 (HTTP %d)：请检查 BMC 用户名/密码", cli.sessionAuthCode) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
		}
		return nil, errors.New("Redfish 未返回整机资产或电源数据，请检查该 BMC 账号密码及只读权限") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	return res, nil
}

// BMC power operations accepted by ResetRedfishPower (frozen contract with protocol.BmcPowerRequest.Operation).
const (
	BmcPowerOperationOn    = "on"
	BmcPowerOperationOff   = "off"
	BmcPowerOperationCycle = "cycle"
)

// BMCResetResult reports which Redfish ResetType was actually dispatched for a power action.
type BMCResetResult struct {
	TargetIP  string `json:"target_ip"`
	Operation string `json:"operation"`
	// ResetType is the Redfish #ComputerSystem.Reset value that was sent (e.g. "ForceOff", "GracefulRestart").
	ResetType string `json:"reset_type"`
	// SystemID identifies the Redfish System resource the action was dispatched to.
	SystemID string `json:"system_id,omitempty"`
}

// ResetRedfishPower performs a write power action (on/off/cycle) against a BMC via Redfish
// ComputerSystem Reset. It reuses the shared Redfish session/Basic auth chain of
// redfishClient, locates the first reachable /redfish/v1/Systems member, reads its
// Actions.#ComputerSystem.Reset target plus ResetType@Redfish.AllowableValues, and
// POSTs the ResetType that best matches the requested operation (falling back to
// On / ForceOff / ForceRestart when the firmware advertises no AllowableValues).
// Errors keep the same semantics as probing so ClassifyBMCProbeError can categorize them
// (401/403 auth, dial errors unreachable, deadlines timeout, x509 tls).
func ResetRedfishPower(ctx context.Context, targetIP, username, password, operation string) (*BMCResetResult, error) {
	operation = strings.ToLower(strings.TrimSpace(operation))
	switch operation {
	case BmcPowerOperationOn, BmcPowerOperationOff, BmcPowerOperationCycle:
	default:
		return nil, fmt.Errorf("不支持的电源操作 %q：仅支持 on/off/cycle", operation)
	}
	cli, err := newRedfishClient(targetIP, 30*time.Second)
	if err != nil {
		return nil, err
	}

	rootDoc, code, err := cli.getJSON(ctx, username, password, "/redfish/v1", 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Redfish HTTPS 连接失败: %w", err) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if code >= 400 {
		return nil, fmt.Errorf("Redfish /redfish/v1 返回异常状态 (HTTP %d)", code) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	cli.loginSession(ctx, username, password, "/redfish/v1", rootDoc)
	defer cli.release()

	// Locate the first System member whose Reset action advertises the requested operation.
	systemsPath := odataLink(rootDoc, "Systems")
	if systemsPath == "" {
		systemsPath = "/redfish/v1/Systems"
	}
	sysCol, sc, err := cli.getJSON(ctx, username, password, systemsPath, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Redfish 读取 Systems 集合失败: %w", err) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if sc == 401 || sc == 403 || (sc >= 500 && cli.sessionAuthCode != 0) {
		return nil, errors.New(cli.authFailureMessage(sc))
	}
	if sc != 200 {
		return nil, fmt.Errorf("Redfish Systems 集合返回异常状态 (HTTP %d)", sc) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}

	memberLinks := allMemberODataIDs(sysCol, 8)
	if len(memberLinks) == 0 {
		return nil, errors.New("Redfish Systems 集合未返回任何成员，无法下发电源指令") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}

	var (
		bestLink, bestID, bestResetType string
		bestScore                       = -1
		authErr                         error
		authFailed                      bool
	)
	for _, sysLink := range memberLinks {
		sysDoc, sc2, err2 := cli.getJSON(ctx, username, password, sysLink, 15*time.Second)
		if err2 != nil {
			continue
		}
		if sc2 == 401 || sc2 == 403 {
			authFailed = true
			if authErr == nil {
				authErr = errors.New(cli.authFailureMessage(sc2))
			}
			continue
		}
		if sc2 != 200 || sysDoc == nil {
			continue
		}
		if redfishResetAction(sysDoc) == "" {
			continue
		}
		score, resetType := pickResetType(operation, redfishAllowableResetTypes(sysDoc))
		if score > bestScore {
			bestScore = score
			bestLink = sysLink
			bestID, _ = sysDoc["Id"].(string)
			bestResetType = resetType
		}
	}
	if authFailed && bestScore <= 0 {
		return nil, authErr
	}
	if bestLink == "" {
		return nil, errors.New("Redfish Systems 资源未暴露 #ComputerSystem.Reset 电源操作，无法下发该指令") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}

	// Dispatch the Reset action with the chosen ResetType.
	bodyBytes, _ := json.Marshal(map[string]any{"ResetType": bestResetType})
	resp, err := cli.post(ctx, username, password, bestLink+"/Actions/ComputerSystem.Reset", bodyBytes, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("Redfish 下发电源指令失败: %w", err) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode == 401 || resp.StatusCode == 403 || (resp.StatusCode >= 500 && cli.sessionAuthCode != 0) {
		return nil, errors.New(cli.authFailureMessage(resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Redfish 电源指令被拒绝 (HTTP %d)：ResetType=%s", resp.StatusCode, bestResetType) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}

	return &BMCResetResult{
		TargetIP:  strings.TrimSpace(targetIP),
		Operation: operation,
		ResetType: bestResetType,
		SystemID:  bestID,
	}, nil
}

// redfishResetAction extracts the #ComputerSystem.Reset action target URI from a System document.
func redfishResetAction(sysDoc map[string]any) string {
	actions, ok := sysDoc["Actions"].(map[string]any)
	if !ok {
		return ""
	}
	for key, raw := range actions {
		if !strings.EqualFold(key, "#ComputerSystem.Reset") {
			continue
		}
		odata, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		target, _ := odata["target"].(string)
		return strings.TrimSpace(target)
	}
	return ""
}

// redfishAllowableResetTypes extracts ResetType@Redfish.AllowableValues from the
// #ComputerSystem.Reset action (case-insensitive key match).
func redfishAllowableResetTypes(sysDoc map[string]any) []string {
	actions, ok := sysDoc["Actions"].(map[string]any)
	if !ok {
		return nil
	}
	for key, raw := range actions {
		if !strings.EqualFold(key, "#ComputerSystem.Reset") {
			continue
		}
		odata, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		for akey, aval := range odata {
			if !strings.Contains(strings.ToLower(akey), "allowablevalues") {
				continue
			}
			list, ok := aval.([]any)
			if !ok {
				continue
			}
			var out []string
			for _, item := range list {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, strings.TrimSpace(s))
				}
			}
			return out
		}
	}
	return nil
}

// pickResetType maps an on/off/cycle operation onto the best ResetType advertised by the
// firmware, returning a score (higher = better match) and the chosen value.
// Score: exact-ish preference match (case-insensitive) wins; without AllowableValues the
// standard fallback verbs (On / ForceOff / ForceRestart) score 1 so the Reset still has
// a chance on firmware that omits the annotation.
func pickResetType(operation string, allowable []string) (score int, resetType string) {
	preferred := [][]string{
		{BmcPowerOperationOn, "On", "ForceOn"},
		{BmcPowerOperationOff, "ForceOff", "GracefulShutdown"},
		{BmcPowerOperationCycle, "ForceRestart", "PowerCycle", "GracefulRestart"},
	}
	// Fallback verbs dispatched when the firmware advertises no (matching) AllowableValues:
	// on=On, off=ForceOff, cycle=ForceRestart (graceful variants are only chosen when listed).
	fallback := map[string]string{
		BmcPowerOperationOn:    "On",
		BmcPowerOperationOff:   "ForceOff",
		BmcPowerOperationCycle: "ForceRestart",
	}
	idx := 0
	switch operation {
	case BmcPowerOperationOff:
		idx = 1
	case BmcPowerOperationCycle:
		idx = 2
	}
	pref := preferred[idx]

	for _, cand := range allowable {
		lc := strings.ToLower(cand)
		for rank, p := range pref {
			if lc == strings.ToLower(p) {
				s := 100 - rank*10
				if s > score {
					score = s
					resetType = cand
				}
			}
		}
	}
	if score > 0 {
		return score, resetType
	}
	// No AllowableValues advertised (or none matched): use the standard fallback verbs.
	return 1, fallback[operation]
}

func resolveRedfishURL(base *url.URL, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("empty redfish path")
	}
	u, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(u)
	// Never follow a Location/link that downgrades HTTPS to HTTP.
	if resolved.Scheme != "https" {
		resolved.Scheme = "https"
	}
	return resolved.String(), nil
}

func odataLink(doc map[string]any, key string) string {
	if doc == nil {
		return ""
	}
	sub, ok := doc[key].(map[string]any)
	if !ok {
		return ""
	}
	id, _ := sub["@odata.id"].(string)
	return strings.TrimSpace(id)
}

func allMemberODataIDs(col map[string]any, maxItems int) []string {
	members, ok := col["Members"].([]any)
	if !ok || len(members) == 0 {
		return nil
	}
	var out []string
	for _, raw := range members {
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := m["@odata.id"].(string); strings.TrimSpace(id) != "" {
			out = append(out, strings.TrimSpace(id))
		}
	}
	return out
}

func isRedfishAbsent(doc map[string]any) bool {
	st, ok := doc["Status"].(map[string]any)
	if !ok {
		return false
	}
	state, _ := st["State"].(string)
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "absent", "unavailableoffline", "disabled":
		return true
	}
	return false
}

func appendLegacyThermal(res *RedfishTelemetry, thDoc map[string]any, prefix string) {
	if temps, ok := thDoc["Temperatures"].([]any); ok {
		for _, rawT := range temps {
			if len(res.Temperatures) >= 128 {
				break
			}
			tm, ok := rawT.(map[string]any)
			if !ok || isRedfishAbsent(tm) {
				continue
			}
			// Keep 0°C or sub-zero readings; only skip sensors with missing/null ReadingCelsius.
			if val, ok := tm["ReadingCelsius"].(float64); ok {
				name, _ := tm["Name"].(string)
				res.Temperatures = append(res.Temperatures, SensorMetric{Name: prefix + name, Value: val, Unit: "°C"})
			}
		}
	}
	if fans, ok := thDoc["Fans"].([]any); ok {
		for _, rawF := range fans {
			if len(res.Fans) >= 128 {
				break
			}
			fm, ok := rawF.(map[string]any)
			if !ok || isRedfishAbsent(fm) {
				continue
			}
			// Keep 0 RPM fans — a stalled/failed fan reporting 0 RPM must remain visible!
			if val, ok := fm["Reading"].(float64); ok {
				name, _ := fm["Name"].(string)
				unit, _ := fm["ReadingUnits"].(string)
				if unit == "" {
					unit = "RPM"
				}
				res.Fans = append(res.Fans, SensorMetric{Name: prefix + name, Value: val, Unit: unit})
			}
		}
	}
}

func worseRedfishHealth(cur, next string) string {
	rank := func(h string) int {
		switch strings.ToLower(strings.TrimSpace(h)) {
		case "critical":
			return 3
		case "warning":
			return 2
		case "ok":
			return 1
		default:
			return 0
		}
	}
	if rank(next) > rank(cur) {
		return next
	}
	return cur
}

// ProbeSNMPv2c performs pure-Go read-only SNMPv2c queries (MIB-II system + ifTable) against a switch/router.
func ProbeSNMPv2c(ctx context.Context, targetIP, community string) (*SNMPTelemetry, error) {
	if strings.TrimSpace(targetIP) == "" {
		return nil, errors.New("请提供目标 IP 地址")
	}
	if community == "" {
		community = "public"
	}

	conn, err := net.DialTimeout("udp", net.JoinHostPort(targetIP, "161"), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("SNMP UDP 连接失败: %w", err)
	}
	defer func() { _ = conn.Close() }()

	res := &SNMPTelemetry{
		TargetIP:    targetIP,
		CollectedAt: time.Now().UTC().Unix(),
	}

	// 1. Get sysDescr, sysUpTime, sysName
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 1, 0}); err == nil {
		res.SysDescr = v.strVal
	} else {
		return nil, fmt.Errorf("SNMP 探测超时或被拒绝（请检查 Community %q）: %w", community, err)
	}
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 3, 0}); err == nil {
		res.UptimeSec = v.intVal / 100
	}
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 5, 0}); err == nil {
		res.SysName = v.strVal
	}

	// 2. Walk ifDescr (1.3.6.1.2.1.2.2.1.2), ifHighSpeed (1.3.6.1.2.1.31.1.1.1.15, Mbps for 10G/25G/40G/100G+),
	// ifSpeed (.2.2.1.5, 32-bit bps fallback), and ifOperStatus (.2.2.1.8) via SNMPv2c GetBulk (falling back to GetNext).
	const maxPorts = 256
	descrMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 2}, maxPorts)
	highSpeedMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 31, 1, 1, 1, 15}, maxPorts)
	speedMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 5}, maxPorts)
	statusMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 8}, maxPorts)

	for idx, name := range descrMap {
		ifName := name.strVal
		low := strings.ToLower(ifName)
		if strings.HasPrefix(low, "null") || strings.HasPrefix(low, "lo") {
			continue
		}
		up := statusMap[idx].intVal == 1
		if up {
			res.PortsUp++
		} else {
			res.PortsDown++
		}
		res.PortsTotal++
		res.Interfaces = append(res.Interfaces, SNMPIface{
			Index:    idx,
			Name:     ifName,
			OperUp:   up,
			SpeedMbp: ResolveSNMPIfaceSpeedMbps(highSpeedMap[idx].intVal, speedMap[idx].intVal),
		})
	}
	sort.Slice(res.Interfaces, func(i, j int) bool {
		return res.Interfaces[i].Index < res.Interfaces[j].Index
	})
	return res, nil
}

// ResolveSNMPIfaceSpeedMbps prefers 64-bit-capable ifHighSpeed (Mbps) and avoids reporting the
// 32-bit saturation sentinel (4294967295 bps -> fake 4294 Mbps) from legacy ifSpeed.
func ResolveSNMPIfaceSpeedMbps(ifHighSpeedMbps, ifSpeedBps int64) int64 {
	if ifHighSpeedMbps > 0 {
		return ifHighSpeedMbps
	}
	if ifSpeedBps > 0 && ifSpeedBps < 4294967295 {
		return ifSpeedBps / 1000000
	}
	return 0
}

type snmpVal struct {
	oid    []int
	strVal string
	intVal int64
}

func snmpGetSingle(conn net.Conn, ctx context.Context, community string, oid []int) (snmpVal, error) {
	return snmpExchange(conn, ctx, 0xA0, community, oid)
}

func snmpWalkSubtree(conn net.Conn, ctx context.Context, community string, base []int, maxRows int) map[int]snmpVal {
	out := make(map[int]snmpVal)
	curOID := append([]int(nil), base...)
	useBulk := true
	for len(out) < maxRows {
		if useBulk {
			rem := maxRows - len(out)
			if rem > 20 {
				rem = 20
			}
			vals, err := snmpGetBulk(conn, ctx, community, curOID, rem)
			if err != nil {
				// Fall back to single GetNext if the switch rejects GetBulk or times out on bulk PDU.
				useBulk = false
				continue
			}
			if len(vals) == 0 {
				break
			}
			progressed := false
			done := false
			for _, val := range vals {
				if !oidHasPrefix(val.oid, base) {
					done = true
					break
				}
				if oidEqual(curOID, val.oid) {
					done = true
					break
				}
				if len(val.oid) > len(base) {
					ifIdx := val.oid[len(val.oid)-1]
					out[ifIdx] = val
				}
				curOID = val.oid
				progressed = true
				if len(out) >= maxRows {
					done = true
					break
				}
			}
			if done || !progressed {
				break
			}
			continue
		}

		val, err := snmpExchange(conn, ctx, 0xA1, community, curOID)
		if err != nil || !oidHasPrefix(val.oid, base) {
			break
		}
		if len(val.oid) > len(base) {
			ifIdx := val.oid[len(val.oid)-1]
			out[ifIdx] = val
		}
		if oidEqual(curOID, val.oid) {
			break
		}
		curOID = val.oid
	}
	return out
}

func snmpGetBulk(conn net.Conn, ctx context.Context, community string, oid []int, maxRep int) ([]snmpVal, error) {
	reqID := rand.Int31() & 0x7fffffff
	pkt := encodeSNMPBulkRequest(reqID, community, oid, maxRep)

	deadline := time.Now().Add(2000 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	if _, err := conn.Write(pkt); err != nil {
		return nil, err
	}
	buf := make([]byte, 8192)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return ParseSNMPResponseAll(buf[:n])
}

func encodeSNMPBulkRequest(reqID int32, community string, oid []int, maxRep int) []byte {
	oidBytes := encodeOID(oid)
	varbind := encodeTLV(0x30, append(encodeTLV(0x06, oidBytes), 0x05, 0x00))
	vbList := encodeTLV(0x30, varbind)

	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(int64(reqID)))...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // non-repeaters: 0
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(int64(maxRep)))...)
	pduBody = append(pduBody, vbList...)
	pdu := encodeTLV(0xA5, pduBody) // GetBulkRequest-PDU

	var msgBody []byte
	msgBody = append(msgBody, 0x02, 0x01, 0x01) // SNMPv2c = 1
	msgBody = append(msgBody, encodeTLV(0x04, []byte(community))...)
	msgBody = append(msgBody, pdu...)
	return encodeTLV(0x30, msgBody)
}

func snmpExchange(conn net.Conn, ctx context.Context, pduTag byte, community string, oid []int) (snmpVal, error) {
	reqID := rand.Int31() & 0x7fffffff
	pkt := encodeSNMPRequest(reqID, pduTag, community, oid)

	deadline := time.Now().Add(1500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	if _, err := conn.Write(pkt); err != nil {
		return snmpVal{}, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return snmpVal{}, err
	}
	return ParseSNMPResponse(buf[:n])
}

func encodeSNMPRequest(reqID int32, pduTag byte, community string, oid []int) []byte {
	oidBytes := encodeOID(oid)
	varbind := encodeTLV(0x30, append(encodeTLV(0x06, oidBytes), 0x05, 0x00))
	vbList := encodeTLV(0x30, varbind)

	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(int64(reqID)))...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-status: 0
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-index: 0
	pduBody = append(pduBody, vbList...)
	pdu := encodeTLV(pduTag, pduBody)

	var msgBody []byte
	msgBody = append(msgBody, 0x02, 0x01, 0x01) // SNMPv2c = 1
	msgBody = append(msgBody, encodeTLV(0x04, []byte(community))...)
	msgBody = append(msgBody, pdu...)
	return encodeTLV(0x30, msgBody)
}

// ParseSNMPResponse decodes the first varbind of an SNMPv2c GetResponse BER packet.
func ParseSNMPResponse(pkt []byte) (snmpVal, error) {
	vals, err := ParseSNMPResponseAll(pkt)
	if err != nil {
		return snmpVal{}, err
	}
	if len(vals) == 0 {
		return snmpVal{}, errors.New("snmp noSuchObject/endOfMibView")
	}
	return vals[0], nil
}

// ParseSNMPResponseAll decodes all varbinds from an SNMPv2c GetResponse BER packet.
func ParseSNMPResponseAll(pkt []byte) ([]snmpVal, error) {
	tag, body, _, err := readTLV(pkt)
	if err != nil || tag != 0x30 {
		return nil, errors.New("invalid snmp sequence")
	}
	// skip version + community
	_, _, rest, err := readTLV(body)
	if err != nil {
		return nil, err
	}
	_, _, rest, err = readTLV(rest)
	if err != nil {
		return nil, err
	}
	pduTag, pduBody, _, err := readTLV(rest)
	if err != nil || pduTag != 0xA2 {
		return nil, errors.New("expected GetResponse PDU")
	}
	// reqID, errStatus, errIndex, varbindList
	_, _, rest, err = readTLV(pduBody)
	if err != nil {
		return nil, err
	}
	_, errStatBytes, rest, err := readTLV(rest)
	if err != nil {
		return nil, err
	}
	if decodeInt(errStatBytes) != 0 {
		return nil, fmt.Errorf("snmp agent error status %d", decodeInt(errStatBytes))
	}
	_, _, rest, err = readTLV(rest)
	if err != nil {
		return nil, err
	}
	_, vbList, _, err := readTLV(rest)
	if err != nil {
		return nil, err
	}
	var out []snmpVal
	for len(vbList) > 0 {
		var vb []byte
		_, vb, vbList, err = readTLV(vbList)
		if err != nil {
			break
		}
		oidTag, oidRaw, valBytes, err := readTLV(vb)
		if err != nil || oidTag != 0x06 {
			continue
		}
		valTag, valBody, _, err := readTLV(valBytes)
		if err != nil {
			continue
		}
		if valTag == 0x80 || valTag == 0x81 || valTag == 0x82 {
			break
		}
		res := snmpVal{oid: decodeOID(oidRaw)}
		switch valTag {
		case 0x04: // OCTET STRING
			res.strVal = strings.TrimSpace(string(valBody))
		case 0x02, 0x41, 0x42, 0x43, 0x46: // INTEGER, Counter32, Gauge32, TimeTicks, Counter64
			res.intVal = decodeInt(valBody)
			res.strVal = strconv.FormatInt(res.intVal, 10)
		}
		out = append(out, res)
	}
	return out, nil
}

func encodeTLV(tag byte, val []byte) []byte {
	out := []byte{tag}
	l := len(val)
	if l < 128 {
		out = append(out, byte(l))
	} else {
		var lenBytes []byte
		for v := l; v > 0; v >>= 8 {
			lenBytes = append([]byte{byte(v & 0xff)}, lenBytes...)
		}
		out = append(out, byte(0x80|len(lenBytes)))
		out = append(out, lenBytes...)
	}
	return append(out, val...)
}

func readTLV(b []byte) (byte, []byte, []byte, error) {
	if len(b) < 2 {
		return 0, nil, nil, errors.New("truncated TLV")
	}
	tag := b[0]
	lByte := int(b[1])
	pos := 2
	length := 0
	if lByte < 128 {
		length = lByte
	} else {
		numOctets := lByte & 0x7f
		if numOctets == 0 || pos+numOctets > len(b) {
			return 0, nil, nil, errors.New("invalid BER length")
		}
		for i := 0; i < numOctets; i++ {
			length = (length << 8) | int(b[pos+i])
		}
		pos += numOctets
	}
	if pos+length > len(b) {
		return 0, nil, nil, errors.New("TLV exceeds packet")
	}
	return tag, b[pos : pos+length], b[pos+length:], nil
}

func encodeInt(v int64) []byte {
	var buf [8]byte
	i := 8
	for {
		i--
		buf[i] = byte(v & 0xff)
		v >>= 8
		if v == 0 && (buf[i]&0x80) == 0 {
			break
		}
	}
	return buf[i:]
}

func decodeInt(b []byte) int64 {
	var v int64
	for _, x := range b {
		v = (v << 8) | int64(x)
	}
	return v
}

func encodeOID(oid []int) []byte {
	if len(oid) < 2 {
		return nil
	}
	out := []byte{byte(oid[0]*40 + oid[1])}
	for _, sub := range oid[2:] {
		if sub < 128 {
			out = append(out, byte(sub))
			continue
		}
		var enc []byte
		for v := sub; v > 0; v >>= 7 {
			enc = append([]byte{byte(v & 0x7f)}, enc...)
		}
		for i := 0; i < len(enc)-1; i++ {
			enc[i] |= 0x80
		}
		out = append(out, enc...)
	}
	return out
}

func decodeOID(b []byte) []int {
	if len(b) == 0 {
		return nil
	}
	out := []int{int(b[0] / 40), int(b[0] % 40)}
	cur := 0
	for _, x := range b[1:] {
		cur = (cur << 7) | int(x&0x7f)
		if (x & 0x80) == 0 {
			out = append(out, cur)
			cur = 0
		}
	}
	return out
}

func oidHasPrefix(oid, prefix []int) bool {
	if len(oid) < len(prefix) {
		return false
	}
	for i := range prefix {
		if oid[i] != prefix[i] {
			return false
		}
	}
	return true
}

func oidEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
