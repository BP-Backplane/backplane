package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type nodeOperationResult struct {
	NodeID   string                  `json:"node_id"`
	Name     string                  `json:"name"`
	Status   string                  `json:"status"`
	Message  string                  `json:"message,omitempty"`
	Severity string                  `json:"severity,omitempty"`
	Findings []nodeInspectionFinding `json:"findings,omitempty"`
	// Health 为 opt-in 健康类别（raid/smart/network/firmware/pressure）的结构化 coverage。
	Health []inspectionHealthCoverage `json:"health,omitempty"`
}

type nodeInspectionFinding struct {
	Check    string `json:"check"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Detail   string `json:"detail,omitempty"`
}

func (s *Server) handleGroupInspection(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Group  string   `json:"group"`
		Check  string   `json:"check"`
		Checks []string `json:"checks"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSONError(w, http.StatusBadRequest, "巡检请求格式无效")
		return
	}
	checks, err := normalizeInspectionChecks(request.Checks, request.Check)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	group := strings.TrimSpace(request.Group)
	if group == "" {
		writeJSONError(w, http.StatusBadRequest, "请选择节点分组")
		return
	}
	var nodes []NodeRecord
	for _, node := range s.store.ListNodes() {
		if strings.TrimSpace(node.Meta.Group) == group {
			nodes = append(nodes, node)
		}
	}
	// PAT 作用域：受限令牌只巡检 node_ids/分组命中的节点（分组成员实时解析）。
	nodes = requestPATScope(r).filterNodes(nodes)
	if len(nodes) == 0 {
		writeJSONError(w, http.StatusNotFound, "分组中没有节点")
		return
	}
	success := streamNodeOperations(w, r.Context(), nodes, 6, func(ctx context.Context, node NodeRecord) nodeOperationResult {
		legacyChecks, healthChecks := splitInspectionChecks(checks)
		if node.Status != graph.StatusOnline || s.executor == nil || !s.executor.HasSession(node.ID) {
			// 离线节点仍可用 store 侧观测计算健康类别（smart 需要实采，记 unavailable）。
			covs := s.computeInspectionHealth(node, healthChecks, nil)
			return nodeOperationResult{Status: "offline", Severity: "offline", Message: "节点离线",
				Findings: healthCoverageFindings(covs), Health: covs}
		}
		var (
			mu          sync.Mutex
			findings    []nodeInspectionFinding
			messages    []string
			outcomes    []inspectionOutcome
			smartReport *topology.DiskManagementReport
			wg          sync.WaitGroup
		)
		hasLegacy := func(name string) bool {
			for _, c := range legacyChecks {
				if c == name {
					return true
				}
			}
			return false
		}
		hasHealth := func(name string) bool {
			for _, c := range healthChecks {
				if c == name {
					return true
				}
			}
			return false
		}
		runCheck := func(check string) {
			wg.Add(1)
			go func(check string) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
				defer cancel()
				resp, err := s.executor.ExecuteCommand(ctx, node.ID, protocol.CommandRequest{Action: inspectionAction(check)})
				outcome := summarizeInspection(check, resp, err)
				mu.Lock()
				findings = append(findings, outcome.findings...)
				messages = append(messages, outcome.message)
				outcomes = append(outcomes, outcome)
				// smart 复用 disks 的 disk_smart 实采结果，避免重复下发。
				if (check == "smart" || (check == "disks" && hasHealth("smart"))) && smartReport == nil {
					smartReport = decodeSmartReport(resp)
				}
				mu.Unlock()
			}(check)
		}
		for _, check := range legacyChecks {
			runCheck(check)
		}
		if hasHealth("smart") && !hasLegacy("disks") {
			runCheck("smart")
		}
		wg.Wait()
		covs := s.computeInspectionHealth(node, healthChecks, smartReport)
		findings = append(findings, healthCoverageFindings(covs)...)
		severity := "ok"
		for _, finding := range findings {
			if finding.Severity == "critical" {
				severity = "critical"
				break
			}
			if finding.Severity == "warning" && severity == "ok" {
				severity = "warning"
			}
		}
		status := "success"
		for _, outcome := range outcomes {
			if outcome.failed {
				status = "failed"
				if severity == "ok" {
					severity = "error"
				}
				break
			}
		}
		return nodeOperationResult{Status: status, Severity: severity, Message: strings.Join(messages, "\n"), Findings: findings, Health: covs}
	})
	status := AuditStatusSuccess
	if success != len(nodes) {
		status = AuditStatusFailed
	}
	s.auditRecord(r, AuditCategoryOperations, "group_inspection", "", group, status,
		fmt.Sprintf("分组巡检 %s：%d/%d 台完成", group, success, len(nodes)), map[string]string{
			"check": request.Check, "total": strconv.Itoa(len(nodes)), "success": strconv.Itoa(success),
		})
}

func normalizeInspectionChecks(checks []string, legacy string) ([]string, error) {
	provided := checks != nil || strings.TrimSpace(legacy) != ""
	var out []string
	seen := map[string]bool{}
	add := func(v string) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil
		}
		if v == "disk" {
			v = "disks"
		}
		if seen[v] {
			return nil
		}
		switch v {
		case "services", "disks", "kernel", "raid", "smart", "network", "firmware", "pressure":
		default:
			return fmt.Errorf("巡检项 %q 无效（可选 services/disks/kernel/raid/smart/network/firmware/pressure）", v)
		}
		seen[v] = true
		out = append(out, v)
		return nil
	}
	for _, c := range checks {
		if err := add(c); err != nil {
			return nil, err
		}
	}
	if err := add(legacy); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		if provided {
			return nil, errors.New("巡检项为空")
		}
		out = []string{"services", "disks", "kernel"}
	}
	return out, nil
}

func streamNodeOperations(w http.ResponseWriter, parent context.Context, nodes []NodeRecord, concurrency int, run func(context.Context, NodeRecord) nodeOperationResult) int {
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	encoder := json.NewEncoder(w)
	flush := http.NewResponseController(w).Flush
	if err := encoder.Encode(map[string]int{"total": len(nodes)}); err != nil {
		return 0
	}
	_ = flush()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	jobs := make(chan NodeRecord, len(nodes))
	for _, node := range nodes {
		jobs <- node
	}
	close(jobs)
	results := make(chan nodeOperationResult, concurrency)
	var workers sync.WaitGroup
	for range min(concurrency, len(nodes)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for node := range jobs {
				if ctx.Err() != nil {
					return
				}
				result := run(ctx, node)
				name := strings.TrimSpace(node.Meta.Alias)
				if name == "" {
					name = node.Host.Hostname
				}
				runes := []rune(result.Message)
				if len(runes) > 6000 {
					result.Message = string(runes[:6000]) + "…"
				}
				result.NodeID = node.ID
				result.Name = name
				select {
				case results <- result:
				default:
					select {
					case results <- result:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	go func() {
		workers.Wait()
		close(results)
	}()
	success := 0
	for result := range results {
		if result.Status == "success" {
			success++
		}
		if err := encoder.Encode(result); err != nil {
			cancel()
			break
		}
		if err := flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			cancel()
			break
		}
	}
	return success
}

type inspectionOutcome struct {
	failed   bool
	message  string
	findings []nodeInspectionFinding
}

func inspectionAction(check string) string {
	switch check {
	case "services":
		return "services_snapshot"
	case "disks", "smart":
		return "disk_smart"
	default:
		return "dmesg_errors"
	}
}

func summarizeInspection(check string, resp *protocol.CommandResponse, err error) inspectionOutcome {
	if err != nil {
		return inspectionOutcome{failed: true, message: "巡检命令执行失败：" + err.Error()}
	}
	if resp == nil {
		return inspectionOutcome{failed: true, message: "节点未返回巡检结果"}
	}
	if !resp.OK {
		return inspectionOutcome{failed: true, message: resp.Error}
	}
	switch check {
	case "kernel":
		if strings.TrimSpace(resp.Output) == "" {
			return inspectionOutcome{message: "近期未发现内核错误"}
		}
		return inspectionOutcome{
			message:  resp.Output,
			findings: []nodeInspectionFinding{{Check: "kernel", Severity: "warning", Summary: "发现内核错误日志", Detail: resp.Output}},
		}
	case "services":
		var units []struct {
			Name        string `json:"name"`
			ActiveState string `json:"active_state"`
		}
		raw, rawErr := json.Marshal(resp.Data["services"])
		if rawErr == nil && json.Unmarshal(raw, &units) == nil && units != nil {
			var failed []string
			var findings []nodeInspectionFinding
			for _, unit := range units {
				if unit.ActiveState == "failed" {
					failed = append(failed, unit.Name)
					findings = append(findings, nodeInspectionFinding{Check: "services", Severity: "warning", Summary: unit.Name + " 服务状态异常", Detail: unit.ActiveState})
				}
			}
			if len(failed) > 0 {
				return inspectionOutcome{message: fmt.Sprintf("%d 个服务，%d 个失败：%s", len(units), len(failed), strings.Join(failed, "、")), findings: findings}
			}
			return inspectionOutcome{message: fmt.Sprintf("%d 个服务，未发现失败状态", len(units))}
		}
	case "disks", "smart":
		var report topology.DiskManagementReport
		raw, rawErr := json.Marshal(resp.Data["disk_management"])
		if rawErr == nil && json.Unmarshal(raw, &report) == nil && len(report.PhysicalDisks) > 0 {
			lines := make([]string, 0, len(report.PhysicalDisks))
			var findings []nodeInspectionFinding
			for _, disk := range report.PhysicalDisks {
				line := strings.TrimSpace(disk.Device + " " + disk.HealthStatus)
				if disk.TempC > 0 {
					line += fmt.Sprintf(" · %d°C", disk.TempC)
				}
				lines = append(lines, line)
				if health := strings.TrimSpace(disk.HealthStatus); health != "" && !strings.EqualFold(health, "OK") && !strings.EqualFold(health, "PASSED") && !strings.EqualFold(health, "HEALTHY") {
					findings = append(findings, nodeInspectionFinding{Check: "disks", Severity: "warning", Summary: disk.Device + " 健康状态异常：" + health})
				}
			}
			return inspectionOutcome{message: strings.Join(lines, "\n"), findings: findings}
		}
	}
	return inspectionOutcome{message: resp.Output}
}
