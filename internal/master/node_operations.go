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

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

type nodeOperationResult struct {
	NodeID  string `json:"node_id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func (s *Server) handleGroupInspection(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Group string `json:"group"`
		Check string `json:"check"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeJSONError(w, http.StatusBadRequest, "巡检请求格式无效")
		return
	}
	var action string
	switch request.Check {
	case "services":
		action = "services_snapshot"
	case "disks":
		action = "disk_smart"
	case "kernel":
		action = "dmesg_errors"
	default:
		writeJSONError(w, http.StatusBadRequest, "请选择服务、磁盘或内核日志巡检")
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
	if len(nodes) == 0 {
		writeJSONError(w, http.StatusNotFound, "分组中没有节点")
		return
	}
	success := streamNodeOperations(w, r.Context(), nodes, 6, func(ctx context.Context, node NodeRecord) (string, string) {
		if node.Status != graph.StatusOnline || s.executor == nil || !s.executor.HasSession(node.ID) {
			return "offline", "节点离线"
		}
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		resp, err := s.executor.ExecuteCommand(ctx, node.ID, protocol.CommandRequest{Action: action})
		if err != nil {
			return "failed", err.Error()
		}
		if resp == nil {
			return "failed", "节点未返回巡检结果"
		}
		if !resp.OK {
			return "failed", resp.Error
		}
		return "success", summarizeInspection(request.Check, resp)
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

func streamNodeOperations(w http.ResponseWriter, parent context.Context, nodes []NodeRecord, concurrency int, run func(context.Context, NodeRecord) (string, string)) int {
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
				status, message := run(ctx, node)
				name := strings.TrimSpace(node.Meta.Alias)
				if name == "" {
					name = node.Host.Hostname
				}
				runes := []rune(message)
				if len(runes) > 6000 {
					message = string(runes[:6000]) + "…"
				}
				select {
				case results <- nodeOperationResult{NodeID: node.ID, Name: name, Status: status, Message: message}:
				case <-ctx.Done():
					return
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

func summarizeInspection(check string, resp *protocol.CommandResponse) string {
	if check == "kernel" {
		if strings.TrimSpace(resp.Output) == "" {
			return "近期未发现内核错误"
		}
		return resp.Output
	}
	if check == "services" {
		var units []struct {
			Name        string `json:"name"`
			ActiveState string `json:"active_state"`
		}
		raw, err := json.Marshal(resp.Data["services"])
		if err == nil && json.Unmarshal(raw, &units) == nil && units != nil {
			var failed []string
			for _, unit := range units {
				if unit.ActiveState == "failed" {
					failed = append(failed, unit.Name)
				}
			}
			if len(failed) > 0 {
				return fmt.Sprintf("%d 个服务，%d 个失败：%s", len(units), len(failed), strings.Join(failed, "、"))
			}
			return fmt.Sprintf("%d 个服务，未发现失败状态", len(units))
		}
	}
	if check == "disks" {
		var report topology.DiskManagementReport
		raw, err := json.Marshal(resp.Data["disk_management"])
		if err == nil && json.Unmarshal(raw, &report) == nil && len(report.PhysicalDisks) > 0 {
			lines := make([]string, 0, len(report.PhysicalDisks))
			for _, disk := range report.PhysicalDisks {
				line := strings.TrimSpace(disk.Device + " " + disk.HealthStatus)
				if disk.TempC > 0 {
					line += fmt.Sprintf(" · %d°C", disk.TempC)
				}
				lines = append(lines, line)
			}
			return strings.Join(lines, "\n")
		}
	}
	return resp.Output
}
