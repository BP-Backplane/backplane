package master

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/internal/topology"
	"github.com/BP-Backplane/backplane/pkg/graph"
	"github.com/BP-Backplane/backplane/pkg/protocol"
)

const hardwareAlertPollInterval = time.Minute

type hardwareAlertSample struct {
	collected int64
	disks     []topology.PhysicalDiskDetail
	logs      []protocol.DmesgEntry
	logsOK    bool
}

func isHardwareAlertRule(ruleType string) bool {
	switch ruleType {
	case AlertTypeSMARTBadSector, AlertTypeDiskTempHigh, AlertTypeKernelMCE, AlertTypeKernelPCIEAER:
		return true
	}
	return false
}

func (ev *AlertEvaluator) runHardwarePoller() {
	defer ev.wg.Done()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-ev.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	ticker := time.NewTicker(hardwareAlertPollInterval)
	defer ticker.Stop()
	for {
		ev.pollHardware(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (ev *AlertEvaluator) pollHardware(ctx context.Context) {
	if ev.store == nil || ev.alerts == nil {
		return
	}
	var wantDisks, wantLogs bool
	for _, rule := range ev.alerts.ListRules() {
		if !rule.Enabled {
			continue
		}
		switch rule.Type {
		case AlertTypeSMARTBadSector, AlertTypeDiskTempHigh:
			wantDisks = true
		case AlertTypeKernelMCE, AlertTypeKernelPCIEAER:
			wantLogs = true
		}
	}
	if !wantDisks && !wantLogs {
		return
	}
	executor := ev.hardwareExecutor()
	if executor == nil {
		return
	}
	slots := make(chan struct{}, 8)
	var pending sync.WaitGroup
	defer pending.Wait()
	for _, node := range ev.store.ListNodes() {
		if node.Status != graph.StatusOnline || node.Host.OS != "linux" || !executor.HasSession(node.ID) {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		pending.Add(1)
		go func(nodeID string) {
			defer pending.Done()
			defer func() { <-slots }()
			sample := hardwareAlertSample{collected: ev.nowFn().Unix()}
			if wantDisks {
				var data struct {
					Report topology.DiskManagementReport `json:"disk_management"`
				}
				if runHardwareAlertCommand(ctx, executor, nodeID, "disk_smart", nil, &data) {
					sample.disks = data.Report.PhysicalDisks
				}
			}
			if wantLogs {
				var data struct {
					Entries []protocol.DmesgEntry `json:"entries"`
				}
				sample.logsOK = runHardwareAlertCommand(ctx, executor, nodeID, "dmesg_logs", map[string]any{"limit": alertKernelLogTail}, &data)
				sample.logs = data.Entries
			}
			ev.mu.Lock()
			defer ev.mu.Unlock()
			if _, exists := ev.store.GetNode(nodeID); exists {
				if ev.hardware == nil {
					ev.hardware = make(map[string]hardwareAlertSample)
				}
				ev.hardware[nodeID] = sample
			}
		}(node.ID)
	}
}

func runHardwareAlertCommand(ctx context.Context, executor CommandExecutor, nodeID, action string, params map[string]any, target any) bool {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	resp, err := executor.ExecuteCommand(ctx, nodeID, protocol.CommandRequest{Action: action, Params: params})
	if err != nil || resp == nil || !resp.OK {
		return false
	}
	raw, err := json.Marshal(resp.Data)
	return err == nil && json.Unmarshal(raw, target) == nil
}

func checkHardwareAlert(rule AlertRule, sample hardwareAlertSample, now int64) alertCheckResult {
	if sample.collected == 0 || now-sample.collected > int64(3*hardwareAlertPollInterval/time.Second) {
		return alertCheckResult{}
	}
	result := alertCheckResult{}
	switch rule.Type {
	case AlertTypeSMARTBadSector, AlertTypeDiskTempHigh:
		for _, disk := range sample.disks {
			if rule.Type == AlertTypeDiskTempHigh {
				if disk.TempC > 0 {
					result.dataOK = true
					if float64(disk.TempC) >= rule.Threshold {
						return alertCheckResult{dataOK: true, breach: true, detail: fmt.Sprintf("%s 温度 %d°C ≥ %.1f°C", disk.Device, disk.TempC, rule.Threshold)}
					}
				}
				continue
			}
			for _, attribute := range disk.Attributes {
				switch attribute.ID {
				case "5", "197", "198", "nvme_media_errors", "scsi_grown_defects":
					result.dataOK = true
					if float64(attribute.RawValue) >= max(1, rule.Threshold) {
						return alertCheckResult{dataOK: true, breach: true, detail: fmt.Sprintf("%s %s: %d", disk.Device, attribute.Label, attribute.RawValue)}
					}
				}
			}
		}
	case AlertTypeKernelMCE, AlertTypeKernelPCIEAER:
		result.dataOK = sample.logsOK
		for i := len(sample.logs) - 1; i >= 0; i-- {
			detail := sample.logs[i].Message
			if matchesHardwareKernelAlert(rule.Type, detail) {
				return alertCheckResult{dataOK: true, breach: true, detail: detail}
			}
		}
	}
	return result
}

func matchesHardwareKernelAlert(ruleType, message string) bool {
	line := strings.ToLower(message)
	if ruleType == AlertTypeKernelMCE {
		return strings.Contains(line, "machine check exception") ||
			strings.Contains(line, "machine check events logged") ||
			strings.Contains(line, "[hardware error]: machine check") ||
			strings.Contains(line, "mce: [hardware error]")
	}
	return (strings.Contains(line, "pcie bus error") || strings.Contains(line, "aer: correct") ||
		strings.Contains(line, "aer: uncorrect") || strings.Contains(line, "aer: multiple") ||
		strings.Contains(line, "aer: fatal")) && !strings.Contains(line, "error reporting enabled")
}
