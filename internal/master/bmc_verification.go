package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	// bmcProbeAction 是触发新鲜电源状态缓存查询的 Agent 指令 action。
	bmcProbeAction = "bmc_power_state"
	// bmcTimeout 是每次 bmc_power_state 探测的默认超时。
	bmcTimeout = 20 * time.Second
	// bmcInterval 是验证轮询的默认间隔。
	bmcInterval = 5 * time.Second
	// bmcDeadlockWindow 是操作从派发起进入验证的总超时窗口。
	bmcDeadlockWindow = 120 * time.Second
)

// bmcVerificationManager 负责 BMC 电源操作的 operation tracking：
// POST /api/v1/bmc/power 受理后记录操作，验证循环轮询新鲜 PowerState 直到终态。
// 终态：verified | waiting_agent | timed_out | indeterminate。
// 红线：绝不自动重放/重试破坏性电源指令；派发失败仅记 indeterminate。
type bmcVerificationManager struct {
	srv *Server

	mu    sync.Mutex
	ops   map[string]*bmcOperation // operation_id -> operation
	locks map[string]string        // target IP -> operation_id（验证进行中才持锁）

	rootCtx    context.Context
	rootCancel context.CancelFunc
}

// bmcOperation 表示一次 BMC 电源操作的完整追踪记录。
type bmcOperation struct {
	id        string
	targetIP  string
	operation string
	resetType string
	viaNode   string

	dispatchStatus     string
	verificationStatus string
	dispatchError      string
	verifiedAt         time.Time

	// prePowerState 是派发前 applianceCache 缓存的电源状态，用于 cycle 的"状态变化"判定。
	prePowerState string

	startedAt  time.Time
	deadline   time.Time
	probeCount int
}

// terminal 报告验证状态是否已终态。
func (op *bmcOperation) terminal() bool {
	switch op.verificationStatus {
	case protocol.BmcOperationStatusVerified, protocol.BmcOperationStatusTimedOut,
		protocol.BmcOperationStatusIndeterminate, protocol.BmcOperationStatusWaitingAgent:
		return true
	}
	return false
}

func bmcOperationNewID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("bm_%d", time.Now().UnixNano())
	}
	return "bm_" + hex.EncodeToString(buf)
}

func newBMCPowerVerificationManager(srv *Server) *bmcVerificationManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &bmcVerificationManager{
		srv:        srv,
		ops:        make(map[string]*bmcOperation),
		locks:      make(map[string]string),
		rootCtx:    ctx,
		rootCancel: cancel,
	}
}

// acquire 为目标 IP 申请操作锁。验证进行中返回 conflict=true 与冲突的 operation_id；
// 上一个操作已终态则自动清理锁并放行新操作。
func (m *bmcVerificationManager) acquire(targetIP, operation string) (*bmcOperation, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prevID, held := m.locks[targetIP]; held {
		if prev, ok := m.ops[prevID]; ok && !prev.terminal() {
			return nil, prevID, true
		}
		delete(m.locks, targetIP)
	}
	op := &bmcOperation{
		id:                 bmcOperationNewID(),
		targetIP:           targetIP,
		operation:          operation,
		dispatchStatus:     protocol.BmcDispatchStatusPending,
		verificationStatus: protocol.BmcOperationStatusRequested,
		prePowerState:      m.srv.cachedBmcPowerState(targetIP),
		startedAt:          time.Now(),
	}
	m.ops[op.id] = op
	m.locks[targetIP] = op.id
	return op, "", false
}

// markDispatched 在代理派发成功后记录派发成功，进入 verifying 阶段并开始验证循环。
func (m *bmcVerificationManager) markDispatched(op *bmcOperation, viaID, resetType string) {
	m.mu.Lock()
	op.dispatchStatus = protocol.BmcDispatchStatusDispatched
	op.verificationStatus = protocol.BmcOperationStatusVerifying
	op.viaNode = viaID
	op.resetType = resetType
	op.deadline = time.Now().Add(bmcDeadlockWindow)
	m.mu.Unlock()
	go m.runVerification(op)
}

// markDispatchFailed 记录派发失败：验证状态直接置 indeterminate，绝不重试下发。
func (m *bmcVerificationManager) markDispatchFailed(op *bmcOperation, err error) {
	m.mu.Lock()
	op.dispatchStatus = protocol.BmcDispatchStatusFailed
	op.verificationStatus = protocol.BmcOperationStatusIndeterminate
	if err != nil {
		op.dispatchError = err.Error()
	}
	m.mu.Unlock()
	m.srv.auditBMCPowerOperation(m.bmcReq("power"), op, AuditStatusFailed, "BMC 电源指令派发失败",
		map[string]string{"error_kind": "exec_error"})
}

// get 返回指定 operation_id 的操作快照拷贝。
func (m *bmcVerificationManager) get(id string) (bmcOperation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.ops[id]
	if !ok {
		return bmcOperation{}, false
	}
	return *op, true
}

func (m *bmcVerificationManager) bmcReq(path string) *http.Request {
	req, _ := http.NewRequest(http.MethodGet, "/api/v1/bmc/"+path, nil)
	return req
}

// cancelAll 在 Server.Close 时取消全部验证循环，进行中操作置 timed_out，干净退出。
func (m *bmcVerificationManager) cancelAll() {
	m.rootCancel()
	m.mu.Lock()
	for _, op := range m.ops {
		if op.terminal() {
			continue
		}
		op.verificationStatus = protocol.BmcOperationStatusTimedOut
	}
	m.mu.Unlock()
}

// probeFreshPowerState 经代理节点执行 bmc_power_state，返回一次新鲜 PowerState 观测。
func (m *bmcVerificationManager) probeFreshPowerState(op *bmcOperation) (protocol.BmcPowerStateResult, error) {
	cmdCtx, cancel := context.WithTimeout(m.rootCtx, bmcTimeout)
	defer cancel()
	resp, err := m.srv.executor.ExecuteCommand(cmdCtx, op.viaNode, protocol.CommandRequest{
		Action: bmcProbeAction,
		Params: map[string]any{
			"target_ip": op.targetIP,
		},
	})
	if err != nil {
		return protocol.BmcPowerStateResult{}, err
	}
	if !resp.OK {
		return protocol.BmcPowerStateResult{}, fmt.Errorf("%s", resp.Error)
	}
	data, ok := resp.Data["bmc_power_state"].(map[string]any)
	if !ok {
		return protocol.BmcPowerStateResult{}, fmt.Errorf("bmc_power_state 返回数据格式无效")
	}
	var out protocol.BmcPowerStateResult
	raw, err := json.Marshal(data)
	if err != nil {
		return protocol.BmcPowerStateResult{}, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return protocol.BmcPowerStateResult{}, err
	}
	return out, nil
}

// runVerification 轮询新鲜 PowerState 直到终态。破坏性指令绝不重发。
func (m *bmcVerificationManager) runVerification(op *bmcOperation) {
	for {
		m.mu.Lock()
		status := op.verificationStatus
		m.mu.Unlock()
		if status == protocol.BmcOperationStatusVerified ||
			status == protocol.BmcOperationStatusTimedOut ||
			status == protocol.BmcOperationStatusIndeterminate ||
			status == protocol.BmcOperationStatusWaitingAgent {
			return
		}

		m.mu.Lock()
		op.probeCount++
		m.mu.Unlock()

		state, err := m.probeFreshPowerState(op)
		switch {
		case err != nil:
			// Agent 不识别 bmc_power_state（旧 Agent）：verification_unavailable -> indeterminate。
			if isUnknownBmcProbeAction(err) {
				m.finalizeVerification(op, protocol.BmcOperationStatusIndeterminate, "Agent 不支持 bmc_power_state（verification_unavailable）")
				return
			}
		case m.evaluateVerification(op, state):
			m.finalizeVerification(op, protocol.BmcOperationStatusVerified,
				fmt.Sprintf("新鲜 Redfish PowerState=%s 已验证", state.PowerState))
			return
		}

		m.mu.Lock()
		if op.verificationStatus == protocol.BmcOperationStatusVerifying && time.Now().After(op.deadline) {
			op.verificationStatus = protocol.BmcOperationStatusTimedOut
			m.mu.Unlock()
			m.finalizeVerification(op, protocol.BmcOperationStatusTimedOut, "验证超时（timed_out）")
			return
		}
		m.mu.Unlock()

		select {
		case <-time.After(bmcInterval):
		case <-m.rootCtx.Done():
			return
		}
	}
}

// finalizeVerification 记录验证终态并落审计（dispatch/verify 分两条，用 operation_id 关联）。
func (m *bmcVerificationManager) finalizeVerification(op *bmcOperation, status, summary string) {
	m.mu.Lock()
	op.verificationStatus = status
	if status == protocol.BmcOperationStatusVerified {
		op.verifiedAt = time.Now()
	}
	snapshot := *op
	m.mu.Unlock()

	m.srv.auditBMCPowerOperation(m.bmcReq("power"), &snapshot,
		auditStatusForVerification(status), summary,
		map[string]string{
			"operation_id":        snapshot.id,
			"verification_status": status,
			"reset_type":          snapshot.resetType,
			"via_node":            snapshot.viaNode,
			"probe_count":         fmt.Sprintf("%d", snapshot.probeCount),
		})
}

func auditStatusForVerification(status string) AuditStatus {
	if status == protocol.BmcOperationStatusVerified {
		return AuditStatusSuccess
	}
	return AuditStatusFailed
}

// evaluateVerification 按任务规则判定新鲜观测是否满足电源状态验证。
func (m *bmcVerificationManager) evaluateVerification(op *bmcOperation, state protocol.BmcPowerStateResult) bool {
	switch op.operation {
	case topology.BmcPowerOperationOn:
		return state.PowerState == topology.RedfishPowerStateOn
	case topology.BmcPowerOperationOff:
		return state.PowerState == topology.RedfishPowerStateOff
	case topology.BmcPowerOperationCycle:
		// cycle：观测到 Off->On 变化，或相对派发前缓存有变化，或受控主机启动证据。
		if state.PowerState == topology.RedfishPowerStateOff {
			return false
		}
		if op.prePowerState != "" && !strings.EqualFold(op.prePowerState, state.PowerState) {
			return true
		}
		if m.boundHostRecovered(op) {
			return true
		}
		return false
	}
	return false
}

// cachedBmcPowerState 从 applianceCache 读取缓存电源状态（无则空串）。
func (s *Server) cachedBmcPowerState(targetIP string) string {
	s.applianceMu.RLock()
	defer s.applianceMu.RUnlock()
	cached, ok := s.applianceCache[targetIP]
	if !ok {
		return ""
	}
	rf, ok := cached["redfish"].(map[string]any)
	if !ok {
		return ""
	}
	state, _ := rf["power_state"].(string)
	return strings.TrimSpace(state)
}

// boundHostRecovered 检查 BMC 绑定的受控主机是否出现启动证据：
// 主机在线、心跳新鲜、心跳时间晚于派发、uptime 已重置（< 30 分钟）。
func (m *bmcVerificationManager) boundHostRecovered(op *bmcOperation) bool {
	nodeID := m.srv.boundNodeForBmc(op.targetIP)
	if nodeID == "" {
		return false
	}
	rec, ok := m.srv.store.GetNode(nodeID)
	if !ok {
		return false
	}
	if rec.Status != graph.StatusOnline {
		return false
	}
	now := time.Now().Unix()
	if now-rec.LastSeen.Unix() > 120 {
		return false
	}
	hb := rec.LastHeartbeat
	if hb.TimestampUnix == 0 || hb.UptimeSec == 0 {
		return false
	}
	// 心跳晚于派发时刻，且 uptime 明显重置（小于 30 分钟）视为重启证据。
	return hb.TimestampUnix >= op.startedAt.Unix() && hb.UptimeSec < 1800
}

// boundNodeForBmc 在 store 中查找 BMC IP 绑定的受控节点 ID。
func (s *Server) boundNodeForBmc(bmcIP string) string {
	for _, n := range s.store.ListNodes() {
		if strings.TrimSpace(n.Host.BMC.IP) == bmcIP {
			return n.ID
		}
	}
	return ""
}

// isUnknownBmcProbeAction 判定 Agent 返回"未知指令"类错误（旧 Agent 回退判定）。
func isUnknownBmcProbeAction(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown command") ||
		strings.Contains(msg, "未知指令") ||
		strings.Contains(msg, "unsupported command") ||
		strings.Contains(msg, "no such command")
}
