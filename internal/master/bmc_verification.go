package master

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ErrVerifierClosed 表示验证管理器已关闭（Server.Close -> cancelAll）：
// acquire 不再接受新操作，HTTP 层据此回 503（P1-04）。
var ErrVerifierClosed = errors.New("BMC verification manager closed")

const (
	// bmcProbeAction 是触发新鲜电源状态缓存查询的 Agent 指令 action。
	bmcProbeAction = "bmc_power_state"
	// bmcTimeout 是每次 bmc_power_state 探测的默认超时。
	bmcTimeout = 20 * time.Second
	// bmcInterval 是验证轮询的默认间隔。
	bmcInterval = 5 * time.Second
	// bmcDeadlockWindow 是操作从派发起进入验证的总超时窗口。
	bmcDeadlockWindow = 120 * time.Second
	// bmcFreshHeartbeatSec 是受控主机恢复判定要求的心跳新鲜度上限。
	bmcFreshHeartbeatSec = 120
	// bmcRebootedUptimeSec 是受控主机恢复判定的"刚重启"uptime 上限（30 分钟）。
	bmcRebootedUptimeSec = 1800
)

// bmcAttribution 承载原始 HTTP 请求的审计归因元数据（非秘密），使异步验证完成
// 时落审计仍能还原发起人的 actor / auth_method / credential_id / client_ip。
type bmcAttribution struct {
	actor        string
	authMethod   string
	credentialID string
	clientIP     string
	token        *apiToken
}

// attributionFromRequest 从原始请求提取审计归因（与 auditRecord 的取值口径一致）。
func attributionFromRequest(r *http.Request) bmcAttribution {
	att := bmcAttribution{clientIP: extractClientIP(r)}
	att.actor = requestConsoleUser(r).Username
	if cred, ok := r.Context().Value(patCredentialKey{}).(*apiToken); ok && cred != nil {
		att.authMethod = "pat"
		att.credentialID = cred.ID
		att.token = cred
	} else {
		att.authMethod = "cookie"
	}
	return att
}

// bmcVerificationManager 负责 BMC 电源操作的 operation tracking：
// POST /api/v1/bmc/power 受理后记录操作，验证循环轮询新鲜 PowerState 直到终态。
// 终态：verified | waiting_agent | timed_out | indeterminate。
// 红线：绝不自动重放/重试破坏性电源指令；派发失败仅记 indeterminate。
type bmcVerificationManager struct {
	srv *Server

	mu    sync.Mutex
	ops   map[string]*bmcOperation // operation_id -> operation
	locks map[string]string        // target IP -> operation_id（验证进行中才持锁）

	// wg 跟踪全部验证 goroutine，Server.Close 时 join，保证关闭路径无孤儿 goroutine。
	// 红线：wg.Add 必须与 closed 置位一起在 m.mu 内完成（markDispatched），
	// 否则关闭窗口内派发的操作会与 wg.Wait 竞态。
	wg sync.WaitGroup
	// closed 在 cancelAll 时于 m.mu 内置位：置位后 markDispatched 不再派发验证
	// goroutine，杜绝"关闭后新验证循环与 wg.Wait 竞态"的 admission race（P1-04）。
	closed bool
	// loadTried 标记持久化历史是否已加载（NewServer 启动时加载一次；单测零值构造的
	// Server 没有 bmcVerifier，ensureLoadedLocked 的懒加载兜底保留）。
	loadTried bool

	rootCtx    context.Context
	rootCancel context.CancelFunc
}

// bmcOperation 表示一次 BMC 电源操作的完整追踪记录。
type bmcOperation struct {
	id        string
	targetIP  string
	operation string
	resetType string
	systemID  string
	viaNode   string

	// username/password 是派发时解析出的 BMC 凭据，仅在内存中随操作生命周期存活
	// （bmc_power_state 验证探测复用），绝不落盘、绝不进审计 detail。操作到达终态
	// 且不再需要后续探测时立即清空（scrubCredentialsLocked）。
	username string
	password string

	dispatchStatus     string
	verificationStatus string
	dispatchError      string
	verifiedAt         time.Time

	// prePowerState 是派发前 applianceCache 缓存的电源状态，用于 cycle 的"状态变化"判定。
	prePowerState string
	// sawOff 记录验证期间是否观测到过 Off（cycle 的 Off->On 迁移证据）。
	sawOff bool
	// lastPowerState / lastObservedAt 是最近一次通过绑定校验的新鲜观测。
	lastPowerState string
	lastObservedAt int64
	// agentRecovery 是受控主机恢复状态快照：recovered / waiting / unavailable。
	agentRecovery string

	// auditRecorded 保证每个操作至多落一条验证完成审计事件（P2-03）：
	// finalizeVerification 与 finalizeRecovery 共用该闸门，任何一条路径
	// 落过审计后另一条不得重复（守卫在 m.mu 内检查并置位）。
	auditRecorded bool

	// preUptimeSec 是派发时受控主机的心跳 uptime 基线（0 表示派发时无基线）。
	// 恢复判定要求当前 uptime 相对基线明显回落（验证重启发生），
	// 仅"最近启动过"而无基线回落证据的host不得判 recovered。
	preUptimeSec uint64

	// 审计归因（非秘密元数据），验证完成落审计时还原发起人。
	actor        string
	authMethod   string
	credentialID string
	clientIP     string
	token        *apiToken

	startedAt  time.Time
	deadline   time.Time
	probeCount int
}

// terminal 报告验证状态是否已终态。cycle 操作在恢复追踪未收敛（needsRecoveryTracking）
// 时不算终态——目标锁必须保持持有，直到 agent_recovery 收敛（recovered/unavailable）
// 或超时/取消。
// P1-03：agent_recovery 无存活 worker 可收敛（indeterminate/timed_out/waiting_agent）
// 时一律视为终态——否则 cycle 操作在这些状态下因 agentRecovery=waiting 被误判为
// 非终态，bmc_operation_store.go 的有界保留永不淘汰它（m.locks 目标锁被孤儿化）。
func (op *bmcOperation) terminal() bool {
	switch op.verificationStatus {
	case protocol.BmcOperationStatusVerified:
		return !op.needsRecoveryTracking()
	case protocol.BmcOperationStatusTimedOut, protocol.BmcOperationStatusIndeterminate,
		protocol.BmcOperationStatusWaitingAgent:
		// 验证已终结但 agent_recovery 可能仍为 waiting：没有 worker 会继续推进
		// 恢复追踪，必须立即终态化，让锁释放与有界保留正常工作。
		return true
	}
	return false
}

// needsRecoveryTracking 报告该操作是否仍需受控主机恢复追踪（cycle 操作在 Agent
// 未确认恢复前保持 true，即使物理电源迁移已验证）。
func (op *bmcOperation) needsRecoveryTracking() bool {
	return op.operation == topology.BmcPowerOperationCycle &&
		op.agentRecovery != "recovered" && op.agentRecovery != "unavailable"
}

// scrubCredentialsLocked 在调用方持有 m.mu 时清空操作携带的 BMC 凭据，用于操作
// 到达不需要后续探测的终态后立即脱敏（P2：内存中的凭据不留存）。
func (op *bmcOperation) scrubCredentialsLocked() {
	op.username = ""
	op.password = ""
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
	m := &bmcVerificationManager{
		srv:        srv,
		ops:        make(map[string]*bmcOperation),
		locks:      make(map[string]string),
		rootCtx:    ctx,
		rootCancel: cancel,
	}
	// 启动即加载持久化历史：保证"重启后没有任何新 BMC 请求就关闭"的路径也
	// 先把已有历史载入内存，cancelAll 的落盘绝不把 bmc_operations.json 覆盖成 []。
	m.mu.Lock()
	m.loadBMCOpsHistoryLocked()
	m.mu.Unlock()
	return m
}

// ensureLoadedLocked 懒加载持久化历史（调用方须持有 m.mu）。
func (m *bmcVerificationManager) ensureLoadedLocked() {
	if !m.loadTried {
		m.loadBMCOpsHistoryLocked()
	}
}

// acquire 为目标 IP 申请操作锁。验证进行中返回 conflict=true 与冲突的 operation_id；
// 上一个操作已终态则自动清理锁并放行新操作。凭据（已解析的 stored/explicit）随操作
// 在内存中携带，供验证探测 bmc_power_state 认证使用。
// P1-04：Server 关闭中（cancelAll 已置 closed）时拒绝受理新操作（返回
// ErrVerifierClosed），HTTP 层据此回 503——绝不派发任何物理 BMC 指令。
func (m *bmcVerificationManager) acquire(targetIP, operation, username, password string, att bmcAttribution) (*bmcOperation, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, "", false, ErrVerifierClosed
	}
	m.ensureLoadedLocked()
	if prevID, held := m.locks[targetIP]; held {
		if prev, ok := m.ops[prevID]; ok && !prev.terminal() {
			return nil, prevID, true, nil
		}
		delete(m.locks, targetIP)
	}
	op := &bmcOperation{
		id:                 bmcOperationNewID(),
		targetIP:           targetIP,
		operation:          operation,
		username:           username,
		password:           password,
		dispatchStatus:     protocol.BmcDispatchStatusPending,
		verificationStatus: protocol.BmcOperationStatusRequested,
		prePowerState:      m.srv.cachedBmcPowerState(targetIP),
		startedAt:          time.Now(),
		actor:              att.actor,
		authMethod:         att.authMethod,
		credentialID:       att.credentialID,
		clientIP:           att.clientIP,
		token:              att.token,
	}
	m.ops[op.id] = op
	m.locks[targetIP] = op.id
	m.saveBMCOpsRecordsLocked()
	return op, "", false, nil
}

// markDispatched 在代理派发成功后记录派发成功，进入 verifying 阶段并开始验证循环。
// systemID 是 bmc_power 实际派发的 Redfish System 资源 Id，验证探测钉住该 System；
// 派发时解析的凭据快照供探测 goroutine 无锁使用（op 上的字段终态即被清空）。
func (m *bmcVerificationManager) markDispatched(op *bmcOperation, viaID, resetType, systemID string) {
	m.mu.Lock()
	if m.closed {
		// Server 关闭中（cancelAll 已置位）：不再派发验证 goroutine，避免
		// 关闭窗口内新 worker 与 wg.Wait 竞态（P1-04）。操作保持 requested，
		// cancelAll 已将其置 timed_out。
		m.mu.Unlock()
		return
	}
	op.dispatchStatus = protocol.BmcDispatchStatusDispatched
	op.verificationStatus = protocol.BmcOperationStatusVerifying
	op.viaNode = viaID
	op.resetType = resetType
	op.systemID = strings.TrimSpace(systemID)
	op.deadline = time.Now().Add(bmcDeadlockWindow)
	// 派发时刻抓取受控主机 uptime 基线，供重启证据判定（无基线则不得判 recovered）。
	if nodeID := m.srv.boundNodeForBmc(op.targetIP); nodeID != "" {
		if rec, ok := m.srv.store.GetNode(nodeID); ok && rec.Status == graph.StatusOnline {
			op.preUptimeSec = rec.LastHeartbeat.UptimeSec
		}
	}
	username, password := op.username, op.password
	// cycle 操作进入时即开启恢复追踪（waiting：已绑定但重启证据未成立）。
	if op.operation == topology.BmcPowerOperationCycle && op.agentRecovery == "" {
		op.agentRecovery = "waiting"
	}
	// wg.Add 必须在 m.mu 内完成（P1-04 admission race）：cancelAll 置 closed 后
	// 锁内 wg.Wait，若 Add 在锁外，窗口内派发的 goroutine 会与 Wait 竞态。
	m.wg.Add(1)
	m.saveBMCOpsRecordsLocked()
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		m.runVerification(op, username, password)
	}()
}

// markDispatchFailed 记录派发失败：验证状态直接置 indeterminate，绝不重试下发。
func (m *bmcVerificationManager) markDispatchFailed(op *bmcOperation, err error) {
	m.mu.Lock()
	op.dispatchStatus = protocol.BmcDispatchStatusFailed
	op.verificationStatus = protocol.BmcOperationStatusIndeterminate
	if err != nil {
		op.dispatchError = err.Error()
	}
	if op.operation == topology.BmcPowerOperationCycle {
		op.agentRecovery = m.recoveryStatusLocked(op)
	}
	op.scrubCredentialsLocked()
	// P1-03：indeterminate 是终态，目标锁必须立即释放，否则目标被永久锁死 409。
	m.releaseLockForOpLocked(op)
	// P2: auditRecorded 直接作用于权威 op，在调用审计回调前置位，防止后续路径重复落审计。
	m.recordVerificationAuditLocked(op, protocol.BmcOperationStatusIndeterminate,
		fmt.Sprintf("BMC 电源指令派发失败：%v", err))
	m.saveBMCOpsRecordsLocked()
	m.mu.Unlock()
}

// get 返回指定 operation_id 的操作快照拷贝。
func (m *bmcVerificationManager) get(id string) (bmcOperation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureLoadedLocked()
	op, ok := m.ops[id]
	if !ok {
		return bmcOperation{}, false
	}
	return *op, true
}

// attributedRequest 重建携带原始审计归因的合成请求：actor/auth_method/credential_id/
// client_ip 与发起 POST /api/v1/bmc/power 的请求一致，供异步验证完成的审计使用。
func (m *bmcVerificationManager) attributedRequest(op *bmcOperation) *http.Request {
	req, _ := http.NewRequest(http.MethodGet, "/api/v1/bmc/power", nil)
	ctx := context.Background()
	if op.actor != "" {
		ctx = context.WithValue(ctx, consoleUserKey{}, consoleUser{Username: op.actor})
	}
	if op.token != nil {
		ctx = context.WithValue(ctx, patCredentialKey{}, op.token)
	}
	req = req.WithContext(ctx)
	if op.clientIP != "" {
		req.RemoteAddr = op.clientIP
	}
	return req
}

// cancelAll 在 Server.Close 时取消全部验证循环，进行中操作置 timed_out，
// 等待全部验证 goroutine 退出后干净返回。
func (m *bmcVerificationManager) cancelAll() {
	m.mu.Lock()
	m.closed = true
	for _, op := range m.ops {
		if op.terminal() {
			op.scrubCredentialsLocked()
			// 终态操作的锁必须同步清理：m.ops 保留历史，但关闭后 m.locks
			// 不再有任何消费路径，残留会指向已终态操作（孤儿锁）。
			m.releaseLockForOpLocked(op)
			continue
		}
		op.verificationStatus = protocol.BmcOperationStatusTimedOut
		op.agentRecovery = m.recoveryStatusLocked(op)
		op.scrubCredentialsLocked()
		// 进行中操作被置 timed_out（终态）：立即释放其持有的目标锁，
		// 与 worker 退出路径（runVerification 的 deadline/取消分支）一致，
		// 不让 m.locks 残留指向已终态操作的孤儿锁。
		m.releaseLockForOpLocked(op)
	}
	m.saveBMCOpsRecordsLocked()
	m.mu.Unlock()
	m.rootCancel()
	m.wg.Wait()
}

// releaseLockForOpLocked 在操作到达终态后释放其持有的目标锁（调用方须持有 m.mu）。
// 锁只在操作仍指向该 op 时释放（已被后续操作接管则不动）。
func (m *bmcVerificationManager) releaseLockForOpLocked(op *bmcOperation) {
	if prevID, held := m.locks[op.targetIP]; held && prevID == op.id {
		delete(m.locks, op.targetIP)
	}
}

// probeFreshPowerState 经代理节点执行 bmc_power_state，携带派发时解析的凭据与
// 钉住的 Redfish System，返回一次新鲜 PowerState 观测。凭据以参数传入（派发时的
// 快照），不读 op 上的可变字段——op.username/password 终态即被清空。
func (m *bmcVerificationManager) probeFreshPowerState(op *bmcOperation, username, password string) (protocol.BmcPowerStateResult, error) {
	cmdCtx, cancel := context.WithTimeout(m.rootCtx, bmcTimeout)
	defer cancel()
	params := map[string]any{
		"target_ip": op.targetIP,
		"username":  username,
		"password":  password,
	}
	if op.systemID != "" {
		params["system_id"] = op.systemID
	}
	resp, err := m.srv.executor.ExecuteCommand(cmdCtx, op.viaNode, protocol.CommandRequest{
		Action: bmcProbeAction,
		Params: params,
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

// acceptObservation 校验新鲜观测与派发目标/钉住 System/时间窗的绑定关系，
// 通过则更新操作快照中的最近观测。未知（无 PowerState）、目标不符、System 不符、
// 早于派发时刻的陈旧观测一律拒绝。严格绑定（P1-05）：派发钉住了 systemID 时，
// 观测必须自带一致的 System 身份；观测缺失时间戳（ObservedAtUnix=0）说明不是
// 本次验证期间的新鲜读取，一律拒绝。
//
// acceptObservation 与 evaluateVerification 的调用方必须在同一临界区内完成
// "观测接受 + 状态评估"（P1-02：sawOff 写入与后续读取若分锁，验证 goroutine
// 与 cancelAll/GET 会构成数据竞争）。
func (m *bmcVerificationManager) acceptObservation(op *bmcOperation, state *protocol.BmcPowerStateResult) bool {
	if strings.TrimSpace(state.PowerState) == "" {
		return false
	}
	if got := strings.TrimSpace(state.TargetIP); got != "" && got != op.targetIP {
		return false
	}
	if op.systemID != "" {
		gotSys := strings.TrimSpace(state.SystemID)
		if gotSys == "" || gotSys != op.systemID {
			return false
		}
	}
	if state.ObservedAtUnix <= 0 || state.ObservedAtUnix < op.startedAt.Unix()-2 {
		return false
	}
	op.lastPowerState = state.PowerState
	op.lastObservedAt = state.ObservedAtUnix
	return true
}

// runVerification 轮询新鲜 PowerState 直到终态。破坏性指令绝不重发。
// cycle 操作在物理迁移验证（verified）后不退出：继续轮询受控主机恢复证据，
// 直到 agentRecovery 成立（recovered）、绑定丢失（unavailable）或超时取消，
// 期间验证状态保持 verified、agent_recovery 保持 waiting（前端据此继续轮询）。
// username/password 是派发时解析的凭据快照（op 上的字段终态即被清空）。
func (m *bmcVerificationManager) runVerification(op *bmcOperation, username, password string) {
	verified := false
	for {
		m.mu.Lock()
		status := op.verificationStatus
		m.mu.Unlock()
		if status == protocol.BmcOperationStatusTimedOut ||
			status == protocol.BmcOperationStatusIndeterminate ||
			status == protocol.BmcOperationStatusWaitingAgent {
			return
		}

		m.mu.Lock()
		op.probeCount++
		m.mu.Unlock()

		state, err := m.probeFreshPowerState(op, username, password)
		switch {
		case err != nil:
			// Agent 不识别 bmc_power_state（旧 Agent）：verification_unavailable -> indeterminate。
			if isUnknownBmcProbeAction(err) {
				// P2-01：探测返回后、落任何状态前先复查关闭/终态闸门——cancelAll
				// 已把操作置 timed_out 时，迟到的 unsupported-command 探测错误绝不许
				// 把 timed_out 覆盖成 indeterminate（与迟到 verified 观测同口径）。
				m.mu.Lock()
				if m.closed || op.terminal() {
					op.scrubCredentialsLocked()
					m.releaseLockForOpLocked(op)
					m.saveBMCOpsRecordsLocked()
					m.mu.Unlock()
					return
				}
				m.mu.Unlock()
				m.finalizeVerification(op, protocol.BmcOperationStatusIndeterminate, "Agent 不支持 bmc_power_state（verification_unavailable）")
				return
			}
			// P1-03: 探测错误（超时/离线/认证抖动）本应继续轮询直到窗口结束，
			// 但 rootCtx 已取消（Server 关闭）时 worker 必须立即退出——否则
			// bmcTimeout（20s）内每轮探测都失败，cancelAll 的 wg.Wait 被拖住，
			// 凭据也滞留内存。退出前无条件脱敏。
			select {
			case <-m.rootCtx.Done():
				m.mu.Lock()
				op.scrubCredentialsLocked()
				m.mu.Unlock()
				return
			default:
			}
		default:
			// 观测接受 + 迁移评估原子完成（P1-02）：sawOff 的写入与后续读取
			// 必须在同一 m.mu 临界区内，否则验证 goroutine 与 cancelAll/GET
			// 构成数据竞争。finalizeVerificationLocked 在同一临界区内落终态。
			m.mu.Lock()
			// P2-01：探测返回后、落任何状态前先复查关闭/终态闸门——cancelAll
			// 已把操作置 timed_out 并释放锁时，迟到的 verified 观测绝不许
			// 覆盖关闭态（verified + waiting 落盘），只脱敏退出。
			if m.closed || op.terminal() {
				op.scrubCredentialsLocked()
				m.releaseLockForOpLocked(op)
				m.saveBMCOpsRecordsLocked()
				m.mu.Unlock()
				return
			}
			if !verified && m.acceptObservation(op, &state) && m.evaluateVerification(op, &state) {
				m.finalizeVerificationLocked(op, protocol.BmcOperationStatusVerified,
					fmt.Sprintf("新鲜 Redfish PowerState=%s 已验证", state.PowerState))
				verified = true
			}
			m.mu.Unlock()
		}

		m.mu.Lock()
		if op.operation == topology.BmcPowerOperationCycle {
			op.agentRecovery = m.recoveryStatusLocked(op)
		}
		if verified && !op.needsRecoveryTracking() {
			// 物理迁移已验证且无需（或已收敛）恢复追踪：落收敛审计、
			// 释放目标锁、脱敏凭据、持久化后退出。
			// P2-01：仅 m.closed 是关闭态——cancelAll 置 timed_out 时迟到
			// verified 不得经 finalizeRecovery 覆盖关闭态落盘；op.terminal()
			// 不是关闭信号（verified 未收敛时本就为 false，deadline 路径
			// 置 timed_out 后也属正常收敛，不得拦截）。
			if m.closed {
				op.scrubCredentialsLocked()
				m.mu.Unlock()
				return
			}
			m.finalizeRecovery(op, "")
			return
		}
		if time.Now().After(op.deadline) {
			op.verificationStatus = protocol.BmcOperationStatusTimedOut
			op.agentRecovery = m.recoveryStatusLocked(op)
			op.scrubCredentialsLocked()
			// P1-03：worker 退出前必须释放目标锁（终态后锁不再持有）。
			m.releaseLockForOpLocked(op)
			// P2: auditRecorded 直接作用于权威 op，在调用审计回调前置位，防止后续路径重复落审计。
			m.recordVerificationAuditLocked(op, protocol.BmcOperationStatusTimedOut, "验证超时（timed_out）")
			m.saveBMCOpsRecordsLocked()
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()

		select {
		case <-time.After(bmcInterval):
		case <-m.rootCtx.Done():
			// P1-03: worker 退出（取消/超时）无条件脱敏凭据——验证状态可能仍是
			// verifying（cancelAll 已置 timed_out），但凭据不再有任何探测用途。
			// P2-01：取消后复查关闭/终态闸门——已终态（cancelAll 置 timed_out）
			// 则补一次落盘兜底，防止 cancelAll 落盘与 worker 状态写入之间的
			// 时序缺口把旧快照覆盖回 bmc_operations.json。
			m.mu.Lock()
			op.scrubCredentialsLocked()
			if m.closed || op.terminal() {
				m.saveBMCOpsRecordsLocked()
			}
			m.mu.Unlock()
			return
		}
	}
}

// finalizeVerification 记录验证终态、刷新恢复快照、按需脱敏凭据、持久化历史并落审计
// （dispatch/verify 分两条，用 operation_id 关联，归因沿用原始请求）。
// cycle 操作物理迁移 verified 后恢复追踪仍成立时不落审计（恢复收敛时由
// runVerification 经 finalizeRecovery 落"受控主机已恢复"审计），避免重复条目。
// auditRecorded 闸门保证每个操作至多落一条验证完成审计（P2-03）。
// 调用方不得持有 m.mu（内部自行加锁）。
func (m *bmcVerificationManager) finalizeVerification(op *bmcOperation, status, summary string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finalizeVerificationLocked(op, status, summary)
}

// finalizeVerificationLocked 是 finalizeVerification 的锁内实现（调用方须持有 m.mu）。
// 审计调用在 m.mu 临界区内执行：auditBMCPowerOperation 拿 alertCloseMu，而 Server.Close
// 在拿 alertCloseMu 之前已完成 cancelAll+wg.Wait（server.go Close 注释），
// 锁内审计不会与关闭路径构成死锁。
func (m *bmcVerificationManager) finalizeVerificationLocked(op *bmcOperation, status, summary string) {
	op.verificationStatus = status
	if status == protocol.BmcOperationStatusVerified {
		op.verifiedAt = time.Now()
	}
	if op.operation == topology.BmcPowerOperationCycle {
		op.agentRecovery = m.recoveryStatusLocked(op)
	}
	if !op.needsRecoveryTracking() {
		op.scrubCredentialsLocked()
	}
	if status == protocol.BmcOperationStatusVerified && op.needsRecoveryTracking() {
		// cycle 物理迁移已验证但恢复追踪仍成立：不落审计、不释放锁，
		// 恢复收敛时由 finalizeRecovery 落审计。
		m.saveBMCOpsRecordsLocked()
		return
	}
	// 终态且无需恢复追踪：释放目标锁（P1-03——每个 worker 退出路径必须到达
	// 锁释放终态，否则目标被永久锁死 409）。
	m.releaseLockForOpLocked(op)
	// P2: auditRecorded 直接作用于权威 op，在调用审计回调前置位，防止后续路径重复落审计。
	m.recordVerificationAuditLocked(op, status, summary)
	m.saveBMCOpsRecordsLocked()
}

// recordVerificationAuditLocked 落一条验证完成审计事件（P2-03：auditRecorded 闸门
// 保证每个操作至多一条；守卫在调用方持有的 m.mu 内检查并置位）。调用方须持有 m.mu。
// 审计调用在 m.mu 临界区内执行：auditBMCPowerOperation 拿 alertCloseMu，而 Server.Close
// 在拿 alertCloseMu 之前已完成 cancelAll+wg.Wait（server.go Close 注释），
// 锁内审计不会与关闭路径构成死锁。
func (m *bmcVerificationManager) recordVerificationAuditLocked(op *bmcOperation, status, summary string) {
	if op.auditRecorded {
		return
	}
	op.auditRecorded = true
	snapshot := *op
	req := m.attributedRequest(&snapshot)
	detail := map[string]string{
		"operation_id":        snapshot.id,
		"verification_status": status,
		"reset_type":          snapshot.resetType,
		"via_node":            snapshot.viaNode,
		"probe_count":         fmt.Sprintf("%d", snapshot.probeCount),
		"agent_recovery":      snapshot.agentRecovery,
	}
	if status == protocol.BmcOperationStatusIndeterminate && op.dispatchStatus == protocol.BmcDispatchStatusFailed {
		detail["error_kind"] = "exec_error"
	}
	m.srv.auditBMCPowerOperation(req, &snapshot, auditStatusForVerification(status), summary, detail)
}

// finalizeRecovery 在物理迁移验证后落收敛审计并释放目标锁（调用方已持有 m.mu，
// 且 verified==true、恢复追踪已收敛）。cycle 操作的审计摘要区分恢复收敛
// （recovered/unavailable）与无需追踪（on/off、派发时未绑定主机）。
// auditRecorded 闸门保证每个操作至多落一条验证完成审计（P2-03）。
func (m *bmcVerificationManager) finalizeRecovery(op *bmcOperation, summary string) {
	op.scrubCredentialsLocked()
	m.releaseLockForOpLocked(op)
	if summary == "" {
		if op.operation == topology.BmcPowerOperationCycle {
			if op.agentRecovery == "recovered" {
				summary = "cycle 受控主机已恢复（uptime 基线回落确认重启）"
			} else {
				summary = "cycle 受控主机恢复追踪结束（绑定主机未确认恢复）"
			}
		} else {
			summary = fmt.Sprintf("新鲜 Redfish PowerState=%s 已验证", op.lastPowerState)
		}
	}
	// P2: auditRecorded 闸门直接作用于权威 op（m.ops 内），在调用审计回调前置位，
	// 防止 immediate 验证与 recovery 终态化各自落一条重复的 bmc_power_verify。
	m.recordVerificationAuditLocked(op, op.verificationStatus, summary)
	m.saveBMCOpsRecordsLocked()
	// finalizeRecovery 的调用方（runVerification）持有 m.mu 且随后直接 return，
	// 锁必须在此释放（与 finalizeVerificationLocked 的调用方自行解锁不同）。
	m.mu.Unlock()
}

func auditStatusForVerification(status string) AuditStatus {
	if status == protocol.BmcOperationStatusVerified {
		return AuditStatusSuccess
	}
	return AuditStatusFailed
}

// evaluateVerification 按任务规则判定新鲜观测是否满足电源状态验证。
// cycle 追踪物理 Off->On 迁移：只有验证期间新鲜观测到的 Off 才算证据——
// 派发前缓存状态（prePowerState）与已存在的重启证据（preUptimeSec 基线回落）
// 绝不作为物理迁移证据（P1-05）。受控主机重启证据只驱动 agent_recovery 轴。
func (m *bmcVerificationManager) evaluateVerification(op *bmcOperation, state *protocol.BmcPowerStateResult) bool {
	switch op.operation {
	case topology.BmcPowerOperationOn:
		return state.PowerState == topology.RedfishPowerStateOn
	case topology.BmcPowerOperationOff:
		return state.PowerState == topology.RedfishPowerStateOff
	case topology.BmcPowerOperationCycle:
		if state.PowerState == topology.RedfishPowerStateOff {
			op.sawOff = true
			return false
		}
		if state.PowerState != topology.RedfishPowerStateOn {
			return false
		}
		return op.sawOff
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

// hostRebootEvidence 检查 BMC 绑定的受控主机是否存在验证过的重启证据：
// 主机在线、心跳新鲜且晚于派发、uptime 已重置（< 30 分钟）、且相对派发前
// 抓取的 uptime 基线明显回落。未绑定主机、派发时无基线（主机离线/未上报）
// 或仅"最近启动过"而无回落证据的主机一律不判恢复。
func (m *bmcVerificationManager) hostRebootEvidence(op *bmcOperation) bool {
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
	if now-rec.LastSeen.Unix() > bmcFreshHeartbeatSec {
		return false
	}
	hb := rec.LastHeartbeat
	if hb.TimestampUnix == 0 || hb.UptimeSec == 0 {
		return false
	}
	// 心跳必须晚于派发时刻，且 uptime 明显重置。
	if hb.TimestampUnix < op.startedAt.Unix() || hb.UptimeSec >= bmcRebootedUptimeSec {
		return false
	}
	// 验证重启发生：当前 uptime 必须低于派发前基线。
	if op.preUptimeSec == 0 {
		return false
	}
	return hb.UptimeSec < op.preUptimeSec
}

// recoveryStatusLocked 返回 cycle 操作的受控主机恢复状态（调用方须持有 m.mu）：
// recovered（已确认重启证据）/ waiting（已绑定但证据未成立）/ unavailable（未绑定）。
// unavailable 仅在操作已 verified 后出现：物理迁移验证前绑定缺失不代表恢复追踪
// 无法成立（BMC 绑定可能随节点注册在验证窗口内才建立），验证前一律 waiting，
// 由 deadline 兜底收敛，绝不提前终止恢复追踪。
// P1-03：验证状态已到 indeterminate/timed_out/waiting_agent（worker 已退出，无人
// 再推进恢复追踪）时一律收敛为 unavailable——否则 agentRecovery=waiting 会让
// terminal() 误判非终态，目标锁与有界保留全部失效。
func (m *bmcVerificationManager) recoveryStatusLocked(op *bmcOperation) string {
	if op.operation != topology.BmcPowerOperationCycle {
		return ""
	}
	switch op.verificationStatus {
	case protocol.BmcOperationStatusIndeterminate, protocol.BmcOperationStatusTimedOut,
		protocol.BmcOperationStatusWaitingAgent:
		return "unavailable"
	}
	if m.hostRebootEvidence(op) {
		return "recovered"
	}
	if op.verificationStatus == protocol.BmcOperationStatusVerified &&
		m.srv.boundNodeForBmc(op.targetIP) == "" {
		return "unavailable"
	}
	return "waiting"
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

// BmcOperationCredentialForTest 返回指定 BMC 操作的内存凭据快照（username/password），
// 供 master_test 外部测试包断言 worker 退出后的凭据脱敏语义（P1-03）。操作不存在时
// 返回空串。
func (s *Server) BmcOperationCredentialForTest(opID string) (string, string) {
	if s == nil || s.bmcVerifier == nil {
		return "", ""
	}
	s.bmcVerifier.mu.Lock()
	defer s.bmcVerifier.mu.Unlock()
	op, ok := s.bmcVerifier.ops[opID]
	if !ok {
		return "", ""
	}
	return op.username, op.password
}

// isUnknownBmcProbeAction 判定 Agent 返回"未知指令"类错误（旧 Agent 回退判定）。
// "未知的指令动作: xxx" 是当前 Agent 对未注册 action 的实际返回文本。
func isUnknownBmcProbeAction(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown command") ||
		strings.Contains(msg, "未知指令") ||
		strings.Contains(msg, "未知的指令动作") ||
		strings.Contains(msg, "unsupported command") ||
		strings.Contains(msg, "no such command")
}
