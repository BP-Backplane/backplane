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
	// persistFn / nowFn 测试注入点。
	persistFn func([]OutboxDelivery) error
	nowFn     func() int64
}

// newAlertNotificationOutbox 构造发件箱；dataDir 非空时确保目录存在并加载持久化文件
// （文件缺失/为空/解析失败均视为空记录，不阻断启动）。加载后重建全部事件的聚合状态。
func newAlertNotificationOutbox(dataDir string, alerts *AlertStore) *AlertNotificationOutbox {
	ob := &AlertNotificationOutbox{
		index:  make(map[string]int),
		alerts: alerts,
		nowFn:  func() int64 { return time.Now().Unix() },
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
// 持久化失败时回滚内存并返回错误。
func (ob *AlertNotificationOutbox) Ensure(ev AlertEvent, target WebhookTarget) (OutboxDelivery, bool, error) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return OutboxDelivery{}, false, ErrAlertNotificationOutboxClosed
	}
	key := outboxKey(ev.ID, target.ID, ev.Status)
	now := ob.nowFn()
	if i, ok := ob.index[key]; ok {
		rec := ob.records[i]
		if !ev.Silenced && rec.State == OutboxDeliverySuppressed {
			snapshot := ob.records
			rec.State = OutboxDeliveryPending
			rec.NextAttemptAtUnix = now
			rec.UpdatedAtUnix = now
			rec.Event = cloneAlertEvent(ev)
			if err := ob.persistLocked(); err != nil {
				ob.records = snapshot
				return OutboxDelivery{}, false, err
			}
			ob.records[i] = rec // 写回内存记录（persistLocked 序列化的是 ob.records）
			ob.recalcAggLocked(ev.ID)
			return rec, true, nil
		}
		return rec, false, nil
	}

	snapshot := ob.records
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

// MarkDelivered 标记投递成功（终态）。
func (ob *AlertNotificationOutbox) MarkDelivered(id string) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
		return
	}
	now := ob.nowFn()
	rec.State = OutboxDeliveryDelivered
	rec.Attempts = 0
	rec.LastError = ""
	rec.NextAttemptAtUnix = 0
	rec.UpdatedAtUnix = now
	_ = ob.persistLocked()
	ob.recalcAggLocked(rec.EventID)
}

// MarkFailed 记录一次投递失败：attempts+1 并写 LastError；未达上限保持 pending
// 并按指数退避置下次尝试时间（由 PumpDue 重新入队），达到上限置 failed 终态。
func (ob *AlertNotificationOutbox) MarkFailed(id string, errMsg string) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return
	}
	rec, ok := ob.findByIDLocked(id)
	if !ok {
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
	_ = ob.persistLocked()
	ob.recalcAggLocked(rec.EventID)
}

// PumpDue 扫描退避时间已到的 pending 记录，逐个经 fn 重新入队（fn 收到记录与
// 当前目标配置）。目标已被删除的记录直接置 failed。调用方（dispatcher）负责
// 实际入队；入队失败（队列满）不消耗 attempts，下一轮扫描自动重试。
func (ob *AlertNotificationOutbox) PumpDue(now time.Time, fn func(rec OutboxDelivery, target WebhookTarget)) {
	ob.mu.Lock()
	if ob.closed {
		ob.mu.Unlock()
		return
	}
	var due []OutboxDelivery
	nowTS := now.Unix()
	for _, rec := range ob.records {
		if rec.State == OutboxDeliveryPending && rec.NextAttemptAtUnix <= nowTS {
			due = append(due, rec)
		}
	}
	ob.mu.Unlock()
	for _, rec := range due {
		target, ok := ob.lookupTarget(rec.TargetID)
		if !ok {
			ob.MarkFailed(rec.ID, "Webhook 目标已删除")
			continue
		}
		fn(rec, target)
	}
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
	rank := map[string]int{OutboxDeliveryFailed: 3, OutboxDeliveryPending: 2, OutboxDeliveryDelivered: 1, OutboxDeliverySuppressed: 0}
	for _, rec := range ob.records {
		if rec.EventID != eventID {
			continue
		}
		if r, ok := rank[rec.State]; !ok || r > rank[agg] {
			agg = rec.State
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
// UpdatedAtUnix 升序）；全为非终态时裁剪最旧记录。调用方必须已持有 ob.mu 写锁。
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
}

// Close 置 closed 标记并落盘；之后写操作拒绝。重复调用安全。
func (ob *AlertNotificationOutbox) Close() error {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	ob.closed = true
	return ob.persistLocked()
}

// ErrAlertNotificationOutboxClosed 表示发件箱已 Close：此后 Ensure 拒绝写入。
var ErrAlertNotificationOutboxClosed = fmt.Errorf("通知发件箱已关闭")
