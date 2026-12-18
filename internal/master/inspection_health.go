package master

import (
	"encoding/json"
	"fmt"
	"strings"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// inspection_health.go — 可选（opt-in）巡检健康类别：raid / smart / network / firmware / pressure。
//
// 默认巡检项（services/disks/kernel）保持走 Agent 实时指令不变；健康类别复用 Master
// 已有观测（store 拓扑报告、versionInventory 版本清单、perf 诊断缓存、在线节点 disk_smart
// 实采），每节点输出结构化 coverage：healthy / degraded / unavailable / unsupported。

// 健康 coverage 状态常量。
const (
	inspectionHealthHealthy     = "healthy"
	inspectionHealthDegraded    = "degraded"
	inspectionHealthUnavailable = "unavailable"
	inspectionHealthUnsupported = "unsupported"
)

// inspectionHealthCoverage 是单个健康类别对一个节点的结构化观测结论。
type inspectionHealthCoverage struct {
	Category string `json:"category"`
	State    string `json:"state"` // healthy|degraded|unavailable|unsupported
	Detail   string `json:"detail,omitempty"`
}

// isInspectionHealthCategory 判断巡检项是否为 opt-in 健康类别。
func isInspectionHealthCategory(v string) bool {
	switch v {
	case "raid", "smart", "network", "firmware", "pressure":
		return true
	}
	return false
}

// splitInspectionChecks 将巡检项拆分为默认 Agent 实时检查与健康类别。
func splitInspectionChecks(checks []string) (legacy []string, health []string) {
	for _, c := range checks {
		if isInspectionHealthCategory(c) {
			health = append(health, c)
			continue
		}
		legacy = append(legacy, c)
	}
	return legacy, health
}

// healthCoverageFindings 把 degraded/unavailable 的 coverage 转成 warning findings，
// 使节点 severity 聚合与 --fail-on 策略自然感知健康类别退化。
func healthCoverageFindings(covs []inspectionHealthCoverage) []nodeInspectionFinding {
	var out []nodeInspectionFinding
	for _, cov := range covs {
		switch cov.State {
		case inspectionHealthDegraded:
			out = append(out, nodeInspectionFinding{Check: cov.Category, Severity: "warning", Summary: cov.Category + " 健康状态退化", Detail: cov.Detail})
		case inspectionHealthUnavailable:
			out = append(out, nodeInspectionFinding{Check: cov.Category, Severity: "warning", Summary: cov.Category + " 观测不可用", Detail: cov.Detail})
		}
	}
	return out
}

// computeInspectionHealth 按请求顺序为节点计算各健康类别 coverage。
// smartReport 为在线节点 disk_smart 实采结果（nil 表示未采集/离线）。
func (s *Server) computeInspectionHealth(node NodeRecord, categories []string, smartReport *topology.DiskManagementReport) []inspectionHealthCoverage {
	if len(categories) == 0 {
		return nil
	}
	covs := make([]inspectionHealthCoverage, 0, len(categories))
	for _, category := range categories {
		switch category {
		case "raid":
			covs = append(covs, s.healthCoverRaid(node.ID))
		case "smart":
			covs = append(covs, healthCoverSmart(smartReport))
		case "network":
			covs = append(covs, s.healthCoverNetwork(node.ID))
		case "firmware":
			covs = append(covs, s.healthCoverFirmware(node))
		case "pressure":
			covs = append(covs, s.healthCoverPressure(node.ID))
		}
	}
	return covs
}

// decodeSmartReport 从 disk_smart 响应解析磁盘管理报告；解析失败返回 nil。
func decodeSmartReport(resp *protocol.CommandResponse) *topology.DiskManagementReport {
	if resp == nil || !resp.OK {
		return nil
	}
	var report topology.DiskManagementReport
	raw, err := json.Marshal(resp.Data["disk_management"])
	if err != nil || json.Unmarshal(raw, &report) != nil {
		return nil
	}
	return &report
}

// healthCoverRaid 基于 store 持久化拓扑报告的 RAID 阵列判定（与 raid_degraded 告警同源）。
func (s *Server) healthCoverRaid(nodeID string) inspectionHealthCoverage {
	report, ok := s.store.GetTopologyReport(nodeID)
	if !ok {
		return inspectionHealthCoverage{Category: "raid", State: inspectionHealthUnavailable, Detail: "无拓扑报告"}
	}
	if len(report.RAIDArrays) == 0 {
		return inspectionHealthCoverage{Category: "raid", State: inspectionHealthUnsupported}
	}
	var bad []string
	for _, a := range report.RAIDArrays {
		degraded := alertRaidStateIsBad(a.State) || a.FailedDisks > 0 ||
			(a.TotalDisks > 0 && a.ActiveDisks < a.TotalDisks)
		if degraded {
			bad = append(bad, fmt.Sprintf("%s(%s)", a.Device, a.State))
		}
	}
	if len(bad) > 0 {
		return inspectionHealthCoverage{Category: "raid", State: inspectionHealthDegraded, Detail: strings.Join(bad, "; ")}
	}
	return inspectionHealthCoverage{Category: "raid", State: inspectionHealthHealthy}
}

// healthCoverSmart 基于 disk_smart 实采报告判定盘 SMART 健康与坏道属性。
func healthCoverSmart(report *topology.DiskManagementReport) inspectionHealthCoverage {
	if report == nil {
		return inspectionHealthCoverage{Category: "smart", State: inspectionHealthUnavailable, Detail: "节点离线或 disk_smart 未采集"}
	}
	if len(report.PhysicalDisks) == 0 {
		return inspectionHealthCoverage{Category: "smart", State: inspectionHealthUnsupported}
	}
	var bad []string
	for _, disk := range report.PhysicalDisks {
		if health := strings.TrimSpace(disk.HealthStatus); health != "" &&
			!strings.EqualFold(health, "OK") && !strings.EqualFold(health, "PASSED") && !strings.EqualFold(health, "HEALTHY") {
			bad = append(bad, disk.Device+" "+health)
		}
		for _, attribute := range disk.Attributes {
			switch attribute.ID {
			case "5", "197", "198", "nvme_media_errors", "scsi_grown_defects":
				if attribute.RawValue >= 1 {
					bad = append(bad, fmt.Sprintf("%s %s=%d", disk.Device, attribute.Label, attribute.RawValue))
				}
			}
		}
	}
	if len(bad) > 0 {
		return inspectionHealthCoverage{Category: "smart", State: inspectionHealthDegraded, Detail: strings.Join(bad, "; ")}
	}
	return inspectionHealthCoverage{Category: "smart", State: inspectionHealthHealthy}
}

// healthCoverNetwork 基于拓扑报告 NIC 节点链路状态判定。
func (s *Server) healthCoverNetwork(nodeID string) inspectionHealthCoverage {
	report, ok := s.store.GetTopologyReport(nodeID)
	if !ok {
		return inspectionHealthCoverage{Category: "network", State: inspectionHealthUnavailable, Detail: "无拓扑报告"}
	}
	var nics []graph.Node
	for _, dev := range report.Graph.Nodes {
		if dev.Kind == graph.KindNIC {
			nics = append(nics, dev)
		}
	}
	if len(nics) == 0 {
		return inspectionHealthCoverage{Category: "network", State: inspectionHealthUnsupported}
	}
	var down []string
	for _, nic := range nics {
		if nic.Status != graph.StatusOnline {
			state, _ := nic.Metadata["oper_state"].(string)
			down = append(down, nic.Name+"("+state+")")
		}
	}
	if len(down) > 0 {
		return inspectionHealthCoverage{Category: "network", State: inspectionHealthDegraded, Detail: "链路未就绪: " + strings.Join(down, ", ")}
	}
	return inspectionHealthCoverage{Category: "network", State: inspectionHealthHealthy}
}

// healthCoverFirmware 基于版本清单（BIOS/BMC/GPU 驱动）与基线判定。
func (s *Server) healthCoverFirmware(node NodeRecord) inspectionHealthCoverage {
	baselines, _ := s.readVersionBaselines()
	var rows []versionObservation
	for _, row := range s.versionInventory() {
		if row.NodeID == node.ID {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return inspectionHealthCoverage{Category: "firmware", State: inspectionHealthUnavailable, Detail: "无版本观测"}
	}
	var missing, drift []string
	for _, row := range rows {
		if row.Version == "" {
			missing = append(missing, row.Kind)
			continue
		}
		if baseline := baselines[row.Key]; baseline != "" && baseline != row.Version {
			drift = append(drift, fmt.Sprintf("%s %s→%s", row.Key, row.Version, baseline))
		}
	}
	if len(missing) > 0 {
		return inspectionHealthCoverage{Category: "firmware", State: inspectionHealthDegraded, Detail: "版本未知: " + strings.Join(missing, ", ")}
	}
	if len(drift) > 0 {
		return inspectionHealthCoverage{Category: "firmware", State: inspectionHealthDegraded, Detail: "基线漂移: " + strings.Join(drift, "; ")}
	}
	return inspectionHealthCoverage{Category: "firmware", State: inspectionHealthHealthy}
}

// healthCoverPressure 基于 perf 诊断缓存中的 PSI 指标判定（阈值与 perf 诊断规则一致）。
func (s *Server) healthCoverPressure(nodeID string) inspectionHealthCoverage {
	s.perfMu.Lock()
	cached := s.perfCache[nodeID]
	s.perfMu.Unlock()
	if cached == nil || cached.Snapshot == nil {
		return inspectionHealthCoverage{Category: "pressure", State: inspectionHealthUnavailable, Detail: "无性能快照缓存（需先执行 perf 诊断/Webservices 指标采集）"}
	}
	psi := cached.Snapshot.PSI
	if !psi.Available {
		return inspectionHealthCoverage{Category: "pressure", State: inspectionHealthUnsupported, Detail: "内核未暴露 PSI"}
	}
	type psiProbe struct {
		name  string
		m     *protocol.PSIMetric
		limit float64
	}
	probes := []psiProbe{
		{"cpu_some", psi.CPUSome, diagCPUPSIWarnAvg10},
		{"cpu_full", psi.CPUFull, diagCPUPSIWarnAvg10},
		{"io_some", psi.IOSome, diagIOPSIPSIWarnAvg10},
		{"io_full", psi.IOFull, diagIOPSIPSIWarnAvg10},
		{"mem_some", psi.MemSome, diagMemPSIWarnAvg10},
		{"mem_full", psi.MemFull, diagMemPSIWarnAvg10},
	}
	var hot []string
	for _, p := range probes {
		if p.m != nil && p.m.Avg10 >= p.limit {
			hot = append(hot, fmt.Sprintf("%s avg10=%.1f%%", p.name, p.m.Avg10))
		}
	}
	if len(hot) > 0 {
		return inspectionHealthCoverage{Category: "pressure", State: inspectionHealthDegraded, Detail: strings.Join(hot, "; ")}
	}
	return inspectionHealthCoverage{Category: "pressure", State: inspectionHealthHealthy}
}
