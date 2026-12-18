package master

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// BMC 电源操作历史持久化（bmc_operation_store.go）：
// 把脱敏后的操作快照落盘到 DataDir/bmc_operations.json，保证 Master 重启后
// GET /api/v1/bmc/operations/{id} 仍可回看操作时间线；进行中的操作在加载时
// 一律置 indeterminate（验证 goroutine 已随进程消失，绝不伪装成仍在验证）。
// 红线：落盘内容零凭据（无 username/password/token 哈希），只保留审计归因
// （actor/auth_method/credential_id/client_ip 均为非秘密元数据）。

// maxBMCOpsPersisted 限制持久化操作历史上限，超出时按 startedAt 丢弃最旧记录。
const maxBMCOpsPersisted = 64

// bmcOperationRecord 是 bmc_operations.json 的单条落盘记录（脱敏快照）。
type bmcOperationRecord struct {
	ID                 string `json:"id"`
	TargetIP           string `json:"target_ip"`
	Operation          string `json:"operation"`
	ResetType          string `json:"reset_type,omitempty"`
	SystemID           string `json:"system_id,omitempty"`
	ViaNode            string `json:"via_node,omitempty"`
	DispatchStatus     string `json:"dispatch_status"`
	DispatchError      string `json:"dispatch_error,omitempty"`
	VerificationStatus string `json:"verification_status"`
	VerifiedAtUnix     int64  `json:"verified_at_unix,omitempty"`
	StartedAtUnix      int64  `json:"started_at_unix"`
	ProbeCount         int    `json:"probe_count"`
	LastPowerState     string `json:"last_power_state,omitempty"`
	LastObservedAtUnix int64  `json:"last_observed_at_unix,omitempty"`
	SawOff             bool   `json:"saw_off,omitempty"`
	PrePowerState      string `json:"pre_power_state,omitempty"`
	AgentRecovery      string `json:"agent_recovery,omitempty"`

	// 审计归因（非秘密元数据）。
	Actor        string `json:"actor,omitempty"`
	AuthMethod   string `json:"auth_method,omitempty"`
	CredentialID string `json:"credential_id,omitempty"`
	ClientIP     string `json:"client_ip,omitempty"`
}

// bmcOperationPersistedFile 是 bmc_operations.json 的顶层结构。
type bmcOperationPersistedFile struct {
	Records []bmcOperationRecord `json:"records"`
}

// bmcOperationStorePath 返回操作历史文件路径；DataDir 为空（单测）时返回空串禁用持久化。
func (s *Server) bmcOperationStorePath() string {
	if s == nil || s.cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(s.cfg.DataDir, "bmc_operations.json")
}

// bmcOperationToRecord 把内存操作转成脱敏落盘记录（不携带任何凭据字段）。
func bmcOperationToRecord(op *bmcOperation) bmcOperationRecord {
	return bmcOperationRecord{
		ID:                 op.id,
		TargetIP:           op.targetIP,
		Operation:          op.operation,
		ResetType:          op.resetType,
		SystemID:           op.systemID,
		ViaNode:            op.viaNode,
		DispatchStatus:     op.dispatchStatus,
		DispatchError:      op.dispatchError,
		VerificationStatus: op.verificationStatus,
		VerifiedAtUnix:     op.verifiedAt.Unix(),
		StartedAtUnix:      op.startedAt.Unix(),
		ProbeCount:         op.probeCount,
		LastPowerState:     op.lastPowerState,
		LastObservedAtUnix: op.lastObservedAt,
		SawOff:             op.sawOff,
		PrePowerState:      op.prePowerState,
		AgentRecovery:      op.agentRecovery,
		Actor:              op.actor,
		AuthMethod:         op.authMethod,
		CredentialID:       op.credentialID,
		ClientIP:           op.clientIP,
	}
}

// bmcOperationFromRecord 把落盘记录还原为内存操作。重启加载的记录没有凭据
// （已终态，无需再探测）；非终态一律由调用方置 indeterminate。
func bmcOperationFromRecord(rec bmcOperationRecord) *bmcOperation {
	op := &bmcOperation{
		id:                 rec.ID,
		targetIP:           rec.TargetIP,
		operation:          rec.Operation,
		resetType:          rec.ResetType,
		systemID:           rec.SystemID,
		viaNode:            rec.ViaNode,
		dispatchStatus:     rec.DispatchStatus,
		dispatchError:      rec.DispatchError,
		verificationStatus: rec.VerificationStatus,
		probeCount:         rec.ProbeCount,
		lastPowerState:     rec.LastPowerState,
		lastObservedAt:     rec.LastObservedAtUnix,
		sawOff:             rec.SawOff,
		prePowerState:      rec.PrePowerState,
		agentRecovery:      rec.AgentRecovery,
		actor:              rec.Actor,
		authMethod:         rec.AuthMethod,
		credentialID:       rec.CredentialID,
		clientIP:           rec.ClientIP,
	}
	if rec.VerifiedAtUnix > 0 {
		op.verifiedAt = time.Unix(rec.VerifiedAtUnix, 0)
	}
	if rec.StartedAtUnix > 0 {
		op.startedAt = time.Unix(rec.StartedAtUnix, 0)
	}
	if op.verificationStatus == "" {
		op.verificationStatus = "indeterminate"
	}
	// 归一化恢复状态：已终态（indeterminate/timed_out/waiting_agent）的操作
	// 没有 worker 再推进恢复追踪，落盘的 waiting 一律收敛为 unavailable，
	// 与 recoveryStatusLocked 的运行时口径一致——绝不保留"终态 + waiting"。
	if op.verificationStatus == "indeterminate" || op.verificationStatus == "timed_out" ||
		op.verificationStatus == "waiting_agent" {
		if op.agentRecovery == "waiting" || op.agentRecovery == "" {
			op.agentRecovery = "unavailable"
		}
	}
	return op
}

// loadBMCOpsRecords 读取并解析 bmc_operations.json。文件不存在返回空；解析失败
// 返回错误由调用方降级（仅记日志，不阻断启动）。
func (s *Server) loadBMCOpsRecords() ([]bmcOperationRecord, error) {
	p := s.bmcOperationStorePath()
	if p == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var f bmcOperationPersistedFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	return f.Records, nil
}

// saveBMCOpsRecordsLocked 把当前全部内存操作（含刚加载的历史）脱敏后落盘。
// 调用方必须持有 m.mu。超过 maxBMCOpsPersisted 时按 startedAt 升序丢弃最旧记录，
// 但绝不淘汰非终态（active）操作——它们可能仍持有目标锁（m.locks），淘汰会
// 使锁指向不存在的操作、放行并发冲突操作。
func (m *bmcVerificationManager) saveBMCOpsRecordsLocked() {
	p := m.srv.bmcOperationStorePath()
	if p == "" {
		return
	}
	records := make([]bmcOperationRecord, 0, len(m.ops))
	for _, op := range m.ops {
		records = append(records, bmcOperationToRecord(op))
	}
	sort.Slice(records, func(i, j int) bool { return records[i].StartedAtUnix < records[j].StartedAtUnix })
	if len(records) > maxBMCOpsPersisted {
		// 按 startedAt 升序淘汰最旧的终态记录；active 操作绝不淘汰
		// （它们可能仍持有 m.locks 中的目标锁）。
		drop := len(records) - maxBMCOpsPersisted
		for _, rec := range records {
			if drop <= 0 {
				break
			}
			op, ok := m.ops[rec.ID]
			if !ok || !op.terminal() {
				continue // active 操作绝不淘汰
			}
			delete(m.ops, rec.ID)
			drop--
		}
		// active 保留可能使总数超过上限：只影响落盘条数，内存操作完整保留。
		records = records[:0]
		for _, op := range m.ops {
			records = append(records, bmcOperationToRecord(op))
		}
		sort.Slice(records, func(i, j int) bool { return records[i].StartedAtUnix < records[j].StartedAtUnix })
	}
	raw, err := json.MarshalIndent(bmcOperationPersistedFile{Records: records}, "", "  ")
	if err != nil {
		return
	}
	if err := writeFileAtomic(p, raw); err != nil {
		m.srv.logger.Printf("warning: 持久化 BMC 操作历史失败: %v", err)
	}
}

// loadBMCOpsHistoryLocked 在首次使用时把持久化历史加载进内存 ops。
// 进行中的操作（非终态）置 indeterminate：Master 重启后验证循环已不存在。
// 调用方必须持有 m.mu 且 loadTried 为 false。
func (m *bmcVerificationManager) loadBMCOpsHistoryLocked() {
	m.loadTried = true
	records, err := m.srv.loadBMCOpsRecords()
	if err != nil {
		m.srv.logger.Printf("warning: 读取 BMC 操作历史失败（忽略）: %v", err)
		return
	}
	for _, rec := range records {
		if rec.ID == "" {
			continue
		}
		if _, dup := m.ops[rec.ID]; dup {
			continue
		}
		op := bmcOperationFromRecord(rec)
		if !op.terminal() {
			op.verificationStatus = "indeterminate"
			op.dispatchError = appendDispatchError(op.dispatchError, "Master 重启，进行中的操作置为 indeterminate")
			// 归一化恢复状态：置 indeterminate 后没有 worker 再推进恢复追踪，
			// waiting 一律收敛为 unavailable，绝不保留 indeterminate + waiting。
			if op.agentRecovery == "waiting" || op.agentRecovery == "" {
				op.agentRecovery = "unavailable"
			}
		}
		m.ops[op.id] = op
		if prevID, held := m.locks[op.targetIP]; held {
			if prev, ok := m.ops[prevID]; ok && prev.terminal() {
				delete(m.locks, op.targetIP)
			}
		}
	}
}

func appendDispatchError(existing, msg string) string {
	if existing == "" {
		return msg
	}
	return existing + "; " + msg
}
