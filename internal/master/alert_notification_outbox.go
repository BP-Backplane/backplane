package master

// alert_notification_outbox.go — 持久化通知发件箱（notification outbox）。
//
// 为每个 (事件, Webhook 目标, 事件状态阶段) 组合维护一条投递记录：
//   - 稳定投递 ID：由 key = event_id|target_id|phase 确定性派生（sha256 前 16 hex），
//     同一通知在重试/重启后 ID 不变；
//   - 有界重试 + 指数退避：投递失败 attempts+1，下次尝试时间按
//     base<<（attempts-1）退避（封顶 outboxBackoffMax），attempts 达到
//     outboxMaxAttempts 置为 failed 终态；
//   - 可观测投递状态：pending（待发送）/ suppressed（维护窗口静默）/
//     delivered（已投递）/ failed（投递失败）；每次状态迁移把事件级聚合状态
//     （failed > pending > delivered > suppressed）写回 AlertStore.deliveryStates，
//     ListEvents 序列化时携带 delivery_state 供前端徽标展示；
//   - 重启恢复：记录落盘 alerts_outbox.json（与其他告警存储同模式，写盘走
//     writeFileAtomic，加载失败仅告警不阻断启动），加载后重建事件级聚合状态；
//   - 在途租约（P1-08/P1-06）：ClaimDue 扫描认领到期 pending 记录时写入租约
//     （outboxLeaseTTL），ClaimByID 按投递 ID 原子认领（P1-06：初始触发路径
//     DispatchAlert 只认领自己的投递 ID，不连带把其他到期记录租走 10 分钟），
//     同一记录 ID 在租约有效期内不会被重复认领——初始触发（DispatchAlert）与
//     重试扫描（PumpDue）并发时至多一个在途投递尝试；
//     MarkDelivered/MarkFailed 落终态时释放，进程崩溃后租约自然过期可重领；
//   - 重试驱动：不依赖后台 goroutine，由 AlertEvaluator.runTick 经
//     WebhookDispatcher.PumpAlertOutbox 周期驱动（fake-clock 单测确定性可控）。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// 投递状态常量（与前端 delivery_state 徽标一一对应）。
const (
	OutboxDeliveryPending    = "pending"    // 待发送：已入队或等待退避后重试
	OutboxDeliverySuppressed = "suppressed" // 已静默：维护窗口内被抑制，未实际投递
	OutboxDeliveryDelivered  = "delivered"  // 已投递：最近一次投递成功
	OutboxDeliveryFailed     = "failed"     // 投递失败：重试耗尽或目标已删除
)

const (
	// outboxMaxRecords 发件箱记录上限：超限裁剪最旧的终态记录（delivered/failed/suppressed），
	// 防止长期运行无限膨胀。
	outboxMaxRecords = 2000
	// outboxMaxAttempts 有界重试上限：达到后置为 failed 终态。
	outboxMaxAttempts = 5
	// outboxBackoffBase 首次失败退避基数（30s），按 attempts 指数翻倍。
	outboxBackoffBase = 30 * time.Second
	// outboxBackoffMax 单次退避封顶（4 分钟）。
	outboxBackoffMax = 4 * time.Minute
	// outboxLastErrorMax LastError 截断长度（防止超长错误串撑爆持久化文件）。
	outboxLastErrorMax = 200
	// outboxLeaseTTL 在途投递租约时长：claim 后超过该时长仍未落终态（worker
	// 崩溃/卡死）的记录租约过期，下次扫描可被重新 claim（至多一次并发投递的
	// 兜底窗口；正常路径由 MarkDelivered/MarkFailed 显式释放租约）。
	outboxLeaseTTL = 10 * time.Minute
)

// OutboxDelivery 是一条通知投递记录。
type OutboxDelivery struct {
	ID                string     `json:"id"`
	EventID           string     `json:"event_id"`
	TargetID          string     `json:"target_id"`
	Event             AlertEvent `json:"event"` // 事件快照：重试投递不依赖事件历史是否被裁剪
	State             string     `json:"state"`
	Attempts          int        `json:"attempts"`
	NextAttemptAtUnix int64      `json:"next_attempt_at_unix,omitempty"`
	CreatedAtUnix     int64      `json:"created_at_unix"`
	UpdatedAtUnix     int64      `json:"updated_at_unix"`
	LastError         string     `json:"last_error,omitempty"`
}

// AlertNotificationOutbox 管理通知投递记录的持久化与内存状态。
type AlertNotificationOutbox struct {
	mu      sync.Mutex
	closed  bool
	path    string // DataDir 为空时为空串（纯内存模式）
	records []OutboxDelivery
	index   map[string]int // key(event|target|phase) -> records 下标
	alerts  *AlertStore    // 聚合状态写回目标；nil 时跳过聚合
	// inFlight 在途投递租约表：投递 ID -> 租约到期 unix 秒。ClaimDue 认领到期
	// pending 记录时写入租约（同一记录在租约有效期内不会被重复认领，保证至多
	// 一个并发投递尝试）；MarkDelivered/MarkFailed 落终态时释放；进程崩溃后
	// 租约自然过期（outboxLeaseTTL），记录可被重新认领投递。
	inFlight map[string]int64
	// persistFn / nowFn 测试注入点。
	persistFn func([]OutboxDelivery) error
	nowFn     func() int64
}

// newAlertNotificationOutbox 构造发件箱；dataDir 非空时确保目录存在并加载持久化文件
// （文件缺失/为空/解析失败均视为空记录，不阻断启动）。加载后重建全部事件的聚合状态。
func newAlertNotificationOutbox(dataDir string, alerts *AlertStore) *AlertNotificationOutbox {
	ob := &AlertNotificationOutbox{
		index:    make(map[string]int),
		alerts:   alerts,
		inFlight: make(map[string]int64),
		nowFn:    func() int64 { return time.Now().Unix() },
	}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			fmt.Printf("warning: 创建通知发件箱数据目录失败: %v\n", err)
		}
		ob.path = filepath.Join(dataDir, "alerts_outbox.json")
		ob.load()
	}
	ob.rebuildAggregatesLocked()
	return ob
}

// load 加载持久化记录并重建索引；解析失败仅告警（与 AlertStore.loadEvents 语义一致）。
func (ob *AlertNotificationOutbox) load() {
	raw, err := os.ReadFile(ob.path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("warning: failed to read %s: %v\n", ob.path, err)
		}
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved []OutboxDelivery
	if err := json.Unmarshal(raw, &saved); err != nil {
		fmt.Printf("warning: failed to parse %s: %v\n", ob.path, err)
		return
	}
	for i := range saved {
		ob.index[outboxKey(saved[i].EventID, saved[i].TargetID, saved[i].Event.Status)] = i
	}
	ob.records = saved
}

// persistLocked 序列化当前记录并落盘。调用方必须已持有 ob.mu 写锁。
func (ob *AlertNotificationOutbox) persistLocked() error {
	if ob.persistFn != nil {
		return ob.persistFn(ob.records)
	}
	if ob.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(ob.records, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化通知发件箱失败: %w", err)
	}
	return writeFileAtomic(ob.path, data)
}

// outboxKey 投递记录唯一键：事件 + 目标 + 事件状态阶段（firing/resolved 各自独立投递）。
func outboxKey(eventID, targetID, phase string) string {
	return eventID + "|" + targetID + "|" + phase
}

// outboxDeliveryID 由 key 确定性派生稳定投递 ID（重启/重试后不变）。
func outboxDeliveryID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "out_" + hex.EncodeToString(sum[:])[:16]
}

// outboxBackoffDelay 第 attempts 次失败后的退避时长（attempts 从 1 起）。
func outboxBackoffDelay(attempts int) time.Duration {
	d := outboxBackoffBase
	for i := 1; i < attempts && d < outboxBackoffMax; i++ {
		d *= 2
	}
	if d > outboxBackoffMax {
		d = outboxBackoffMax
	}
	return d
}

// Ensure 确保 (事件, 目标) 组合存在投递记录，返回记录与是否新建/状态发生迁移：
//   - 无记录：新建。事件 silenced 时落 suppressed（不实际投递），否则落 pending
//     并置 NextAttemptAtUnix=now（调用方随即入队）；
//   - 已有 suppressed 记录且事件本次未静默（维护窗口过期补发）：迁移为 pending
//     并立即到期，调用方入队补发；
//   - 其他情况：原样返回（isNew=false，调用方不重复入队）。
//
// 持久化失败时回滚内存并返回错误。suppressed→pending 迁移先把新状态写进内存
// 记录再落盘（persistLocked 序列化的是 ob.records，先改后写才能保证崩溃恢复
// 后读到的是 pending），落盘失败整体回滚快照（含该条记录）。
func (ob *AlertNotificationOutbox) Ensure(ev AlertEvent, target WebhookTarget) (OutboxDelivery, bool, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return OutboxDelivery{}, false, ErrAlertNotificationOutboxClosed
	}
	key := outboxKey(ev.ID, target.ID, ev.Status)
	now := ob.nowFn()
	if i, ok := ob.index[key]; ok {
		if ob.records[i].State != OutboxDeliverySuppressed || ev.Silenced {
			return ob.records[i], false, nil
		}
		// suppressed→pending 补发迁移：快照整表（含本条旧状态），先写内存再落盘，
		// 保证 persistLocked 序列化的磁盘内容与返回的 pending 记录一致。
		snapshot := make([]OutboxDelivery, len(ob.records))
		copy(snapshot, ob.records)
		rec := ob.records[i]
		rec.State = OutboxDeliveryPending
		rec.NextAttemptAtUnix = now
		rec.UpdatedAtUnix = now
		rec.Event = cloneAlertEvent(ev)
		ob.records[i] = rec // 先写回内存：persistLocked 序列化的正是 ob.records
		if err := ob.persistLocked(); err != nil {
			ob.records = snapshot // 落盘失败整体回滚（记录回到 suppressed）
			return OutboxDelivery{}, false, err
		}
		ob.recalcAggLocked(ev.ID)
		return rec, true, nil
	}

	snapshot := make([]OutboxDelivery, len(ob.records))
	copy(snapshot, ob.records)
	indexSnapshot := make(map[string]int, len(ob.index))
	for k, v := range ob.index {
		indexSnapshot[k] = v
	}
	rec := OutboxDelivery{
		ID:            outboxDeliveryID(key),
		EventID:       ev.ID,
		TargetID:      target.ID,
		Event:         cloneAlertEvent(ev),
		CreatedAtUnix: now,
		UpdatedAtUnix: now,
	}
	if ev.Silenced {
		rec.State = OutboxDeliverySuppressed
	} else {
		rec.State = OutboxDeliveryPending
		rec.NextAttemptAtUnix = now
	}
	ob.records = append(ob.records, rec)
	ob.index[key] = len(ob.records) - 1
	if err := ob.persistLocked(); err != nil {
		ob.records = snapshot
		ob.index = indexSnapshot
		return OutboxDelivery{}, false, err
	}
	ob.trimLocked()
	ob.recalcAggLocked(ev.ID)
	return rec, true, nil
}

// MarkDelivered 标记投递成功（终态）并释放在途租约。
func (ob *AlertNotificationOutbox) MarkDelivered(id string) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
		delete(ob.inFlight, id)
		return
	}
	now := ob.nowFn()
	rec.State = OutboxDeliveryDelivered
	rec.Attempts = 0
	rec.LastError = ""
	rec.NextAttemptAtUnix = 0
	rec.UpdatedAtUnix = now
	delete(ob.inFlight, id)
	_ = ob.persistLocked()
	ob.recalcAggLocked(rec.EventID)
}

// MarkFailed 记录一次投递失败：attempts+1 并写 LastError；未达上限保持 pending
// 并按指数退避置下次尝试时间（由 PumpDue 重新认领入队），达到上限置 failed 终态。
// 无论是否达到上限都释放在途租约（pending 退避期间不占租约，到期由下轮扫描认领）。
func (ob *AlertNotificationOutbox) MarkFailed(id string, errMsg string) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
		delete(ob.inFlight, id)
		return
	}
	now := ob.nowFn()
	rec.Attempts++
	if len(errMsg) > outboxLastErrorMax {
		errMsg = errMsg[:outboxLastErrorMax]
	}
	rec.LastError = errMsg
	rec.UpdatedAtUnix = now
	if rec.Attempts >= outboxMaxAttempts {
		rec.State = OutboxDeliveryFailed
		rec.NextAttemptAtUnix = 0
	} else {
		rec.State = OutboxDeliveryPending
		rec.NextAttemptAtUnix = now + int64(outboxBackoffDelay(rec.Attempts).Seconds())
	}
	delete(ob.inFlight, id)
	_ = ob.persistLocked()
	ob.recalcAggLocked(rec.EventID)
}

// HasEvent 报告该事件是否存在投递记录（任意状态：pending/suppressed/delivered/
// failed）。补投递待办（needsOutboxReconcile）消费路径据此判断事件是否已有持久化
// 投递凭据：已有记录说明投递凭据已建，补投待办可安全清除；无记录（含持久化失败
// 回滚）时待办必须保留，由下一轮 tick 重试。
func (ob *AlertNotificationOutbox) HasEvent(eventID string) bool {
	if ob == nil {
		return false
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	for i := range ob.records {
		if ob.records[i].EventID == eventID {
			return true
		}
	}
	return false
}

// HasEventPhase 报告该事件指定阶段（firing/resolved，即 AlertEvent.Status）是否存在
// 投递记录（任意状态）。与 HasEvent（任意阶段）不同：resolved 补投递待办的消费
// 凭据必须按阶段判定——事件存在 firing 记录不能证明 resolved 通知已建，反之亦然
// （投递 ID 由 event|target|phase 派生，两阶段天然独立）。
func (ob *AlertNotificationOutbox) HasEventPhase(eventID, phase string) bool {
	if ob == nil {
		return false
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	for i := range ob.records {
		if ob.records[i].EventID == eventID && ob.records[i].Event.Status == phase {
			return true
		}
	}
	return false
}

// HasDelivery 报告指定投递 ID（outboxDeliveryID 约定：event|target|phase 派生的
// 稳定 ID）的记录是否存在（任意状态）。重启后补查「近期已 resolve 但发件箱无
// resolved 投递记录」的崩溃窗口时按目标逐一核对：至少一个目标已有记录即说明
// resolved 投递凭据已建，无需补投。
func (ob *AlertNotificationOutbox) HasDelivery(id string) bool {
	if ob == nil {
		return false
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	_, ok := ob.findByIDLocked(id)
	return ok
}

// ClaimDue 原子认领退避时间已到的 pending 记录：扫描全部到期记录并逐个写入
// 在途租约（outboxLeaseTTL 内不被重复认领），返回认领到的记录副本。调用方
// 拿到返回值后才实际入队投递；入队失败不消耗 attempts，租约过期后下轮扫描
// 自动重试（至多一次并发投递的兜底）。
func (ob *AlertNotificationOutbox) ClaimDue(now time.Time) []OutboxDelivery {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return nil
	}
	nowTS := now.Unix()
	var claimed []OutboxDelivery
	for i := range ob.records {
		rec := ob.records[i]
		if rec.State != OutboxDeliveryPending || rec.NextAttemptAtUnix > nowTS {
			continue
		}
		if exp, busy := ob.inFlight[rec.ID]; busy && exp > nowTS {
			continue // 租约未过期：已有在途投递尝试，跳过
		}
		ob.inFlight[rec.ID] = nowTS + int64(outboxLeaseTTL.Seconds())
		claimed = append(claimed, rec)
	}
	return claimed
}

// ClaimByID 按投递 ID 原子认领单条 pending 记录（P1-06）：仅当记录存在、
// 状态为 pending、退避时间已到且无未过期在途租约时写入租约并返回记录副本；
// 否则返回 false（记录不存在/非 pending/未到期/已有在途投递）。初始触发
// 路径（DispatchAlert）据此只认领自己的投递 ID，不连带租走其他到期记录。
func (ob *AlertNotificationOutbox) ClaimByID(id string, now time.Time) (OutboxDelivery, bool) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return OutboxDelivery{}, false
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
		return OutboxDelivery{}, false
	}
	nowTS := now.Unix()
	if rec.State != OutboxDeliveryPending || rec.NextAttemptAtUnix > nowTS {
		return OutboxDelivery{}, false
	}
	if exp, busy := ob.inFlight[rec.ID]; busy && exp > nowTS {
		return OutboxDelivery{}, false // 租约未过期：已有在途投递尝试
	}
	ob.inFlight[rec.ID] = nowTS + int64(outboxLeaseTTL.Seconds())
	return *rec, true
}

// PumpDue 扫描退避时间已到的 pending 记录：先经 ClaimDue 原子认领（同一记录
// 至多一个在途投递尝试），再逐个校验目标当前状态后交 fn 入队：
//   - 目标已删除：attempts+1（有界重试语义），耗尽置 failed；
//   - 目标已停用（Enabled=false）或订阅不再匹配该事件：直接置 failed 终态
//     （不消耗重试次数、不再投递——停用/退订是明确的终态意图，避免向已停用
//     目标持续重试）。
//
// 调用方（dispatcher）负责实际入队；入队失败（队列满）不消耗 attempts，
// 租约过期后下一轮扫描自动重试。
func (ob *AlertNotificationOutbox) PumpDue(now time.Time, fn func(rec OutboxDelivery, target WebhookTarget)) {
	for _, rec := range ob.ClaimDue(now) {
		target, ok := ob.lookupTarget(rec.TargetID)
		if !ok {
			ob.MarkFailed(rec.ID, "Webhook 目标已删除")
			continue
		}
		if !target.Enabled {
			ob.terminate(rec.ID, "Webhook 目标已停用")
			continue
		}
		if !webhookMatchesEvent(target, rec.Event) {
			ob.terminate(rec.ID, "Webhook 目标订阅已不再匹配该事件")
			continue
		}
		fn(rec, target)
	}
}

// terminate 把记录置为 failed 终态并释放在途租约（目标停用/退订等明确终态，
// 不消耗重试次数）。
func (ob *AlertNotificationOutbox) terminate(id string, reason string) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
		delete(ob.inFlight, id)
		return
	}
	rec.State = OutboxDeliveryFailed
	rec.NextAttemptAtUnix = 0
	rec.LastError = reason
	rec.UpdatedAtUnix = ob.nowFn()
	delete(ob.inFlight, id)
	_ = ob.persistLocked()
	ob.recalcAggLocked(rec.EventID)
}

// lookupTarget 按 ID 解析当前 Webhook 目标配置（含密文）；不存在返回 false。
func (ob *AlertNotificationOutbox) lookupTarget(targetID string) (WebhookTarget, bool) {
	if ob.alerts == nil {
		return WebhookTarget{}, false
	}
	for _, t := range ob.alerts.ListWebhooksInternal() {
		if t.ID == targetID {
			return t, true
		}
	}
	return WebhookTarget{}, false
}

// findByIDLocked 按投递 ID 查找记录指针。调用方必须已持有 ob.mu 写锁。
func (ob *AlertNotificationOutbox) findByIDLocked(id string) (*OutboxDelivery, bool) {
	for i := range ob.records {
		if ob.records[i].ID == id {
			return &ob.records[i], true
		}
	}
	return nil, false
}

// recalcAggLocked 重算事件级聚合投递状态并写回 AlertStore：
// failed > pending > delivered > suppressed；无记录时清除。
// 调用方必须已持有 ob.mu 写锁。
func (ob *AlertNotificationOutbox) recalcAggLocked(eventID string) {
	if ob.alerts == nil {
		return
	}
	agg := ""
	best := -1
	rank := map[string]int{OutboxDeliveryFailed: 3, OutboxDeliveryPending: 2, OutboxDeliveryDelivered: 1, OutboxDeliverySuppressed: 0}
	for _, rec := range ob.records {
		if rec.EventID != eventID {
			continue
		}
		// suppressed 与「无记录」（best=-1）必须区分：仅当记录状态在 rank 表
		// 中且严格更高才更新聚合，未知状态不参与聚合比较。
		r, ok := rank[rec.State]
		if !ok {
			continue
		}
		if best == -1 || r > best {
			agg = rec.State
			best = r
		}
	}
	ob.alerts.SetEventDeliveryState(eventID, agg)
}

// rebuildAggregatesLocked 加载/重启后重建全部事件的聚合状态。调用方必须已持有 ob.mu（构造期无并发）。
func (ob *AlertNotificationOutbox) rebuildAggregatesLocked() {
	seen := make(map[string]bool)
	for _, rec := range ob.records {
		if seen[rec.EventID] {
			continue
		}
		seen[rec.EventID] = true
		ob.recalcAggLocked(rec.EventID)
	}
}

// trimLocked 记录数超限时裁剪最旧的终态记录（delivered/failed/suppressed，按
// UpdatedAtUnix 升序）；全为非终态时裁剪最旧记录。被裁剪记录的在途租约一并
// 清除。调用方必须已持有 ob.mu 写锁。
func (ob *AlertNotificationOutbox) trimLocked() {
	if len(ob.records) <= outboxMaxRecords {
		return
	}
	drop := map[string]bool{}
	terminal := make([]OutboxDelivery, 0, len(ob.records))
	for _, rec := range ob.records {
		if rec.State != OutboxDeliveryPending && rec.State != OutboxDeliverySuppressed {
			terminal = append(terminal, rec)
		}
	}
	sort.Slice(terminal, func(i, j int) bool { return terminal[i].UpdatedAtUnix < terminal[j].UpdatedAtUnix })
	over := len(ob.records) - outboxMaxRecords
	for _, rec := range terminal[:min(over, len(terminal))] {
		drop[rec.ID] = true
	}
	if len(drop) < over {
		for _, rec := range ob.records {
			if !drop[rec.ID] {
				drop[rec.ID] = true
				if len(drop) >= over {
					break
				}
			}
		}
	}
	next := make([]OutboxDelivery, 0, outboxMaxRecords)
	for _, rec := range ob.records {
		if drop[rec.ID] {
			continue
		}
		next = append(next, rec)
	}
	ob.records = next
	ob.index = make(map[string]int, len(next))
	for i, rec := range ob.records {
		ob.index[outboxKey(rec.EventID, rec.TargetID, rec.Event.Status)] = i
	}
	// 清理被裁剪记录的在途租约，防止租约表随记录裁剪无限增长。
	alive := make(map[string]bool, len(next))
	for _, rec := range next {
		alive[rec.ID] = true
	}
	for id := range ob.inFlight {
		if !alive[id] {
			delete(ob.inFlight, id)
		}
	}
}

// Close 置 closed 标记并落盘；之后写操作拒绝。重复调用安全。
func (ob *AlertNotificationOutbox) Close() error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	ob.closed = true
	ob.inFlight = nil
	return ob.persistLocked()
}

// ErrAlertNotificationOutboxClosed 表示发件箱已 Close：此后 Ensure 拒绝写入。
var ErrAlertNotificationOutboxClosed = fmt.Errorf("通知发件箱已关闭")
