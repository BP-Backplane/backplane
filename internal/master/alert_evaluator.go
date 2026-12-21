package master

// 告警评估引擎：后台周期遍历节点 × 启用规则，根据各规则的实时数据
// 判定是否超阈，维护「持续超阈窗口 / 冷却 / 自动恢复」状态机，
// 触发/恢复时写 AlertStore（事件持久化）、广播 EventBroadcaster 事件并异步 Webhook 投递。
//
// 状态机语义（每 (node, rule) 一份内存态）：
//   - 持续超阈窗口：连续超阈累计达到 duration_sec 才首次 TriggerEvent（duration_sec=0 立即触发）；
//     中途恢复则清除计时不触发；
//   - 冷却窗口 cooldown_sec：活跃事件 resolve/ack 后 cooldown_sec 内「指标仍超阈」时，
//     不再新建 firing 事件（通知抑制），直到冷却期满或指标恢复正常后再次超阈才会重新触发；
//   - 自动恢复：指标恢复正常且存在活跃告警 → ResolveRuleNodeEvent 拿回事件 →
//     Publish("alert_resolved") + DispatchAlert(resolvedEvent)。
//
// 数据不可得语义（无样本/无拓扑/离线节点拉不到指标）：视为「不超阈」，
// 会清除超阈计时；已有活跃告警时仅刷新 Detail 不 resolve（避免误恢复），
// 唯一例外是 node_offline 恢复与 raid_degraded 全 healthy 恢复。
//
// 评估器只读 Store，不写节点状态；tick 核心逻辑抽成纯函数 evaluateNodeLocked 便于单测。

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

const (
	// defaultAlertEvalInterval 默认评估间隔 10s（Start 参数化，便于单测注入）。
	defaultAlertEvalInterval = 10 * time.Second
	// alertMetricLookbackSec 指标类规则回看窗口 300s（取窗口内最新样本判定）。
	alertMetricLookbackSec = 300
	// alertKernelLogTail 内核日志检查取尾部条数。
	alertKernelLogTail = 50
)

// AlertEventPublisher 抽象 EventBroadcaster.Publish，便于单测断言广播事件。
type AlertEventPublisher interface {
	Publish(evtType, nodeID string, payload any)
}

// WebhookAlertDispatcher 抽象 WebhookDispatcher.DispatchAlert，便于单测注入。
// DispatchAlert 返回投递凭据是否已确认持久化（发件箱 Ensure 全部落盘成功）：
// 评估器据此决定补投递待办是否清除（未确认时保留待办，下一轮 tick 重试）。
type WebhookAlertDispatcher interface {
	DispatchAlert(ev AlertEvent) bool
}

// aiIdentityResolver 抽象遗留显示名身份到稳定 history key 的迁移（R3-P1-01）：
// aiAlertEvaluator 实现（查询 history 中同显示名序列）。返回迁移后的身份列表
// 与是否全部解析（存在未解析显示名时 false，调用方保留遗留标记待后续 tick 重试）。
type aiIdentityResolver interface {
	ResolveAIIdentities(nodeID string, names []string) ([]string, bool)
}

// alertRuleState 单节点单规则的评估内存态（全部字段由 AlertEvaluator.mu 保护）。
type alertRuleState struct {
	sinceTS      int64  // 本轮连续超阈起始 unix 秒；0 表示当前未超阈
	activeEvent  bool   // 存在活跃（firing）告警事件
	lastNotifyTS int64  // 上次 TriggerEvent 通知时间（活跃期间去重刷新也更新，冷却基准取活跃窗口的最后通知）
	lastDetail   string // 上次写入事件 Detail（活跃期间仅 Detail 变化才刷新，避免每 tick 写盘）
	// affectedServices 为 S1 AI 告警活跃事件的受影响服务身份（与事件 AIServices
	// 同步：触发/活跃刷新写入，rehydrate 还原）。恢复判定（P1-01）：全部受影响
	// 服务都必须在本轮观测中有新鲜健康证据（alertCheckResult.healthy）才允许
	// 自动 resolve；任一受影响服务消失/证据不足时保持活跃事件。非 AI 规则恒为空。
	affectedServices []string
	// affectedMetrics（R21-P1-01）：受影响服务的触发指标（服务 history key →
	// 指标列表，与事件 AIMetricTriggers 同步：触发/活跃刷新写入，rehydrate 还原）。
	// 全指标规则恢复时触发指标必须持续给出新鲜有效证据，基线滚动不得丢失该要求。
	affectedMetrics map[string][]string
	// affectedLegacy 标记 affectedServices 为遗留显示名身份（R3-P1-01：事件
	// AIServicesVer 低于 aiAIServicesIdentityVer，Round-2 持久化的是显示名而非
	// history key）。经 aiKeyResolver 全部解析为稳定 key 后清除；启动早期历史
	// 不可得时存在未解析显示名则保留标记，后续 tick 重试（R4）。
	affectedLegacy bool
	// needsOutboxReconcile 标记该活跃事件的重启后发件箱补投递待办（P1-05）：
	// rehydrate 重建时置位，runTick 末端 reconcileOutboxLocked 消费（DispatchAlert
	// 补建/迁移投递记录并驱动一次投递）后按发件箱持久化结果清除：投递凭据已持久化
	// （Ensure 落盘成功或事件已有投递记录）才清除；Ensure 落盘失败（内存已回滚）
	// 时保留待办，由下一轮 tick 重试，直到投递凭据真正落盘。重启前已建发件箱记录
	// 的事件同样置位：Ensure 幂等（已有 pending/suppressed 记录不重复入队），
	// suppressed 记录在窗口过期时经 Ensure 迁移为 pending 补发。
	needsOutboxReconcile bool
}

// pendingResolvedReconcile 是 resolved 阶段补投递待办（P1-02）：事件已 resolve 但
// resolved 投递凭据未确认持久化（DispatchAlert 返回 false 且该阶段无投递记录，或
// 重启后 rehydrate 发现近期 resolved 事件缺 resolved 投递记录）时入队。投递键含
// 事件状态阶段（firing/resolved 各自独立投递记录与投递 ID），firing 待办
// （needsOutboxReconcile）不能覆盖 resolved 阶段——旧实现 resolve 时直接清
// firing 待办并忽略 DispatchAlert 失败，resolved 通知随之永久丢失。
// 由 reconcileOutboxLocked 每轮消费：对每个待办的 resolved 事件 DispatchAlert
// 重试（Ensure 幂等补建），投递凭据确认持久化（返回 true 或该阶段已有记录）才
// 出队；待办超龄（resolvedReconcileTTL）出队作废。
type pendingResolvedReconcile struct {
	ev    AlertEvent // resolve 时的 resolved 事件快照（含 ResolvedAtUnix）
	nowTS int64      // 入队时刻（unix 秒），resolvedReconcileTTL 过期判定用
}

// resolvedReconcileTTL resolved 补投递待办的存活上限（24h）：与 rehydrate
// 补查窗口一致，超龄待办出队作废（投递凭据长期建不起来的事件不再无限重试；
// 重启后由 rehydrate 的 24h 窗口重新入队）。
const resolvedReconcileTTL = 24 * time.Hour

// resolvedReconcileKey 是 resolved 补投递待办的去重键（事件 ID）。
type resolvedReconcileKey = string

// AlertEvaluator 后台告警评估器。
type AlertEvaluator struct {
	store  Store
	alerts *AlertStore
	// silences 为维护窗口（静默）存储，可为 nil（纯内存单测或未初始化降级）：
	// 命中生效窗口时事件照常触发/持久化/计数，仅跳过 Webhook/邮件投递并在
	// WS 广播 payload 携带 silenced 标记。
	silences *AlertSilenceStore
	disp     WebhookAlertDispatcher
	bc       AlertEventPublisher
	nowFn    func() time.Time // 时间注入点（单测可控）；默认 time.Now

	mu    sync.Mutex
	state map[string]map[string]*alertRuleState // nodeID -> ruleID -> state

	// pendingResolved 为 resolved 阶段补投递待办（P1-02）：事件 ID -> 待办。
	// 与 firing 待办（alertRuleState.needsOutboxReconcile）分轨：resolved 事件的
	// 活跃内存态已清除，无处承载 firing 待办；投递键含阶段（firing/resolved 独立
	// 记录），两阶段凭据互不替代。由 reconcileOutboxLocked 每轮消费。
	pendingResolved map[resolvedReconcileKey]pendingResolvedReconcile

	hardwareExecutor func() CommandExecutor
	hardware         map[string]hardwareAlertSample // guarded by mu

	// aiProvider 为 S1 AI 告警观测源（initAlertSubsystem 注入；nil 时 AI 规则
	// 判定为数据不可得）。EvaluateNodeAI 在 ev.mu 临界区内被调用，内部自行
	// 获取/释放 AIMonitor 与 history 锁，绝不反向持有 ev.mu。
	aiProvider aiAlertProvider

	// aiKeyResolver 把遗留持久化的显示名身份迁移为稳定 history key（R3-P1-01，
	// 与 aiProvider 同源注入）。rehydrate 标记 affectedLegacy 的身份在首个 AI
	// 评估 tick 迁移；nil 时遗留身份保持原样（恢复证据永不匹配，保守保持 firing）。
	aiKeyResolver aiIdentityResolver

	// afterTickFn 在每轮 runTick 末尾（ev.mu 临界区释放后）调用：单测确定性屏障
	// 注入点——确认本轮 tick 已完整执行 ev.state 读写路径（reconcile/reNotify）
	// 后再启动并发 RemoveNodeState 风暴。生产路径为 nil（零开销）。
	afterTickFn func()

	startOnce sync.Once
	stopOnce  sync.Once
	done      chan struct{}
	reloadCh  chan time.Duration
	wg        sync.WaitGroup
}

// newAlertEvaluator 构造评估器（disp/bc 可为 nil，分别表示不做 Webhook 投递/不广播）。
// 构造时从 AlertStore 重建活跃评估态：store 中持久化的每条 firing 事件对应一个
// (node, rule) 的活跃告警，若不重建，重启后该告警的活跃标记丢失——条件已恢复时
// 永远不会 resolve（事件永久悬挂），条件仍超阈时 fireRuleLocked 去重路径虽不新建事件，
// 却会重复广播/投递初始触发通知。
func newAlertEvaluator(store Store, alerts *AlertStore, disp WebhookAlertDispatcher, bc AlertEventPublisher) *AlertEvaluator {
	ev := &AlertEvaluator{
		store:           store,
		alerts:          alerts,
		disp:            disp,
		bc:              bc,
		nowFn:           time.Now,
		state:           make(map[string]map[string]*alertRuleState),
		pendingResolved: make(map[resolvedReconcileKey]pendingResolvedReconcile),
		done:            make(chan struct{}),
		reloadCh:        make(chan time.Duration, 1),
	}
	if alerts != nil {
		ev.rehydrateFromStoreLocked(alerts)
	}
	return ev
}

// rehydrateFromStoreLocked 用 store 中持久化的 firing 事件重建评估内存态。
// 同一 (rule, node) 理论上至多一条 firing（TriggerEvent 去重），若持久化文件中有
// 历史残留多条，取 TriggeredAtUnix 最新一条。lastNotifyTS 取事件触发时间（冷却基准），
// lastDetail 取事件 Detail（避免活跃期无谓的 Detail 刷新写盘）。
//
// 崩溃安全（P1-05/P1-07/P1-02）：事件落盘与发件箱投递记录分属两个文件，存在
// 「事件已持久化但发件箱无投递记录」的崩溃窗口（触发路径 TriggerEvent 落盘后、
// DispatchAlert 建发件箱记录前；过期补发路径 UnsilenceEventIfFiring 清标落盘后、
// DispatchAlert 前；resolve 路径 ResolveRuleNodeEvent 落盘后、DispatchAlert 建
// resolved 投递记录前）。重启后 rehydrate 置 activeEvent=true，后续 runTick
// 持续超阈走活跃刷新路径，永远不再进 fireRuleLocked——旧实现因此收不到补投递
// （fireRuleLocked 的 store 去重路径形同虚设）。故此处直接置
// needsOutboxReconcile=true：由 runTick 末端的 reconcileOutboxLocked 按当前静默
// 状态 Ensure 补建/迁移投递记录并驱动一次投递。
// lastDetail 取重启前落盘值：活跃期 Detail 变化才刷新，重启瞬间不误触发刷新写盘。
//
// resolved 阶段补查（P1-02）：resolve 落盘与 resolved 投递记录建立同样有崩溃
// 窗口，且 resolve 后事件不再是 firing——仅重建活跃态会永久丢失 resolved 通知。
// 故同时扫描近期（resolvedReconcileTTL 内）resolved 事件：按当前 Webhook 目标
// 逐一核对 resolved 阶段投递凭据（HasDelivery，投递 ID 含阶段与目标，与 firing
// 记录天然区分），全部目标已有记录才视为凭据已建（部分目标缺凭据同样入待办，
// 由 reconcileOutboxLocked 经 DispatchAlert 幂等补建缺失目标的记录）；无凭据的
// 事件入 pendingResolved 待办。
func (ev *AlertEvaluator) rehydrateFromStoreLocked(alerts *AlertStore) {
	events, _ := alerts.ListEvents(AlertStatusFiring)
	for i := len(events) - 1; i >= 0; i-- { // 倒序遍历：时间升序，最新事件最后写入覆盖残留
		e := events[i]
		ns, ok := ev.state[e.NodeID]
		if !ok {
			ns = make(map[string]*alertRuleState)
			ev.state[e.NodeID] = ns
		}
		st := ns[e.RuleID]
		if st == nil {
			st = &alertRuleState{}
			ns[e.RuleID] = st
		}
		st.activeEvent = true
		st.lastNotifyTS = e.TriggeredAtUnix
		st.lastDetail = e.Detail
		st.needsOutboxReconcile = true
		// S1 AI 告警（P1-01）：受影响服务身份随事件持久化，rehydrate 必须还原，
		// 否则重启后「先前受影响服务消失」的恢复证据核对失去基准。
		st.affectedServices = append([]string(nil), e.AIServices...)
		// R21-P1-01：触发指标身份同样还原（全指标规则恢复按触发指标核对）。
		if len(e.AIMetricTriggers) > 0 {
			st.affectedMetrics = make(map[string][]string, len(e.AIMetricTriggers))
			for k, ms := range e.AIMetricTriggers {
				st.affectedMetrics[k] = append([]string(nil), ms...)
			}
		}
		// R3-P1-01：Round-2 遗留事件持久化的是显示名，与 Round-3 的 history key
		// 不可直接比较；标记后由首个 AI 评估 tick 经 aiKeyResolver 迁移。
		st.affectedLegacy = isAIAlertRule(e.RuleType) && len(e.AIServices) > 0 && e.AIServicesVer < aiAIServicesIdentityVer
	}

	// resolved 阶段崩溃窗口补查：近期 resolved 且无 resolved 投递凭据的事件入待办。
	// ListEvents(AlertStatusFiring) 只返回 firing，resolved 事件需单独拉全量历史。
	// 时间基准：优先 ev.nowFn（单测注入的固定时钟）；构造期 rehydrate 先于
	// 注入执行（默认 time.Now），真实重启场景两者一致。24h 窗口对「resolvedAtUnix
	// 显著早于任一基准」的历史残留事件均判定超龄，不产生误补投。
	nowTS := ev.nowFn().Unix()
	if nowTS <= 0 {
		nowTS = time.Now().Unix()
	}
	cutoff := nowTS - int64(resolvedReconcileTTL.Seconds())
	targets := ev.reconcileTargetsLocked()
	allEvents, _ := alerts.ListEvents("")
	for _, e := range allEvents {
		if e.Status != AlertStatusResolved {
			continue
		}
		if e.ResolvedAtUnix != nil && *e.ResolvedAtUnix < cutoff {
			continue // 超龄 resolved 事件：投递凭据缺失窗口已过，不再补投
		}
		// 无 Webhook 目标时无投递凭据可建（DispatchAlert 空转），无需补投。
		if len(targets) == 0 {
			continue
		}
		// 全部目标已有 resolved 凭据才免补投：部分目标缺凭据（事件创建后新增的
		// 目标）同样入待办，由 reconcileOutboxLocked 经 DispatchAlert 幂等补建
		// 缺失目标的记录（已有目标的记录不重复入队）。
		if ev.hasResolvedDeliveryCredentialForAll(e.ID, targets) {
			continue // 全部当前目标的 resolved 投递凭据已建：无需补投
		}
		if ev.pendingResolved == nil {
			ev.pendingResolved = make(map[resolvedReconcileKey]pendingResolvedReconcile)
		}
		ev.pendingResolved[e.ID] = pendingResolvedReconcile{ev: e, nowTS: nowTS}
	}
}

// reconcileTargetsLocked 返回当前 Webhook 目标列表（含密文，投递凭据核对只需
// ID）；alerts 未注入时返回 nil（无目标可核对）。
func (ev *AlertEvaluator) reconcileTargetsLocked() []WebhookTarget {
	if ev.alerts == nil {
		return nil
	}
	return ev.alerts.ListWebhooksInternal()
}

// hasResolvedDeliveryCredentialForAll 报告事件是否为全部当前 Webhook 目标都已有
// resolved 阶段投递凭据（投递 ID = outboxKey(event,target,"resolved") 派生，与
// firing 记录独立）：逐目标经 HasDelivery 核对，任一目标缺凭据返回 false（入待办，
// 由 reconcileOutboxLocked 经 DispatchAlert 幂等补建缺失目标的记录）。目标列表为空
// （store 不可用/无目标）时无凭据可核对，返回 false 保守入待办。发件箱不可查
// （disp 不实现 HasDelivery）时同样保守返回 false。
func (ev *AlertEvaluator) hasResolvedDeliveryCredentialForAll(eventID string, targets []WebhookTarget) bool {
	if len(targets) == 0 {
		return false
	}
	type deliveryOutbox interface{ HasDelivery(string) bool }
	ob, ok := ev.disp.(deliveryOutbox)
	if !ok {
		return false
	}
	for _, t := range targets {
		if !ob.HasDelivery(outboxDeliveryID(outboxKey(eventID, t.ID, AlertStatusResolved))) {
			return false
		}
	}
	return true
}

// enqueueResolvedReconcileLocked 把 resolved 事件的补投递待办入队（按事件 ID
// 去重，刷新入队时刻）。nowTS 为入队时刻（unix 秒）。
func (ev *AlertEvaluator) enqueueResolvedReconcileLocked(e AlertEvent, nowTS int64) {
	if ev.pendingResolved == nil {
		ev.pendingResolved = make(map[resolvedReconcileKey]pendingResolvedReconcile)
	}
	ev.pendingResolved[e.ID] = pendingResolvedReconcile{ev: e, nowTS: nowTS}
}

// SetInterval dynamically updates the background alert evaluation cadence.
func (ev *AlertEvaluator) SetInterval(d time.Duration) {
	if d < 2*time.Second || ev.reloadCh == nil {
		return
	}
	select {
	case <-ev.reloadCh:
	default:
	}
	ev.reloadCh <- d
}

// Start 启动后台评估循环，立即先跑一轮再按 interval 周期执行，直到 Stop()/Close()。
// 重复调用 Start 仅生效一次（startOnce 保护）。
func (ev *AlertEvaluator) Start(interval time.Duration) {
	if interval <= 0 {
		interval = defaultAlertEvalInterval
	}
	ev.startOnce.Do(func() {
		if ev.hardwareExecutor == nil {
			ev.wg.Add(1)
		} else {
			ev.wg.Add(2)
			go ev.runHardwarePoller()
		}
		go ev.loop(interval)
	})
}

func (ev *AlertEvaluator) loop(interval time.Duration) {
	defer ev.wg.Done()
	ev.runTick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ev.done:
			return
		case nextDur := <-ev.reloadCh:
			if nextDur > 0 {
				ticker.Reset(nextDur)
			}
		case <-ticker.C:
			ev.runTick()
		}
	}
}

// Stop 优雅停止评估循环并等待当前 tick 完成（重复调用安全，Close 内部复用）。
func (ev *AlertEvaluator) Stop() {
	ev.stopOnce.Do(func() { close(ev.done) })
	ev.wg.Wait()
}

// Close 停止 goroutine 并将内存中未落盘的事件历史写回磁盘。
func (ev *AlertEvaluator) Close() error {
	ev.Stop()
	if ev.alerts != nil {
		return ev.alerts.Close()
	}
	return nil
}

// RemoveNodeState 清除该节点的评估内存态（供节点删除级联清理调用）。
func (ev *AlertEvaluator) RemoveNodeState(nodeID string) {
	ev.mu.Lock()
	delete(ev.state, nodeID)
	delete(ev.hardware, nodeID)
	ev.mu.Unlock()
}

// runTick 一轮完整评估：全部节点 × 启用规则。
//
// 锁约定（P1-02）：PumpAlertOutbox 扫描在锁外执行（投递器内部自持锁，与 ev.mu
// 无嵌套）；其后 reconcileOutboxLocked / reNotifyExpiredSilencedLocked 在 ev.mu
// 临界区内连续执行——两者读写 ev.state（markFiringReconcileLocked / evalNode），
// 与 RemoveNodeState（节点删除级联，持 ev.mu 删 ev.state）并发，无锁保护时
// -race 直接报 concurrent map read/write。临界区内的 DispatchAlert 非阻塞
// （Ensure 落盘 + 非入队 admission），Publish 为广播通道自持锁，均不与 ev.mu
// 构成锁序环。
func (ev *AlertEvaluator) runTick() {
	if ev.store == nil || ev.alerts == nil {
		return
	}
	now := ev.nowFn()
	rules := ev.alerts.ListRules()
	var enabled []AlertRule
	for _, r := range rules {
		if r.Enabled {
			enabled = append(enabled, r)
		}
	}
	// 规则全停用时不能短路整轮 tick：发件箱重试扫描（PumpDue）、补投递待办
	// （reconcileOutboxLocked）与静默过期补发（reNotifyExpiredSilencedLocked）
	// 与规则启用与否无关——全部规则禁用时待办重试同样必须执行（P1-05）。
	if len(enabled) > 0 {
		for _, node := range ev.store.ListNodes() {
			ev.evalNode(node, enabled, now)
		}
	}
	// 发件箱重试扫描：过期退避时间已到且仍为 pending 的投递重新入队
	// （WebhookDispatcher 实现 PumpAlertOutbox；recorder 等单测 fake 不实现则跳过）。
	if p, ok := ev.disp.(interface{ PumpAlertOutbox(time.Time) }); ok {
		p.PumpAlertOutbox(now)
	}
	// 重启后发件箱补投递（P1-05/P1-02）：rehydrate 重建的活跃事件若在崩溃窗口
	// 丢了发件箱记录（事件已落盘、DispatchAlert 未执行/未完成），以及近期
	// resolved 事件缺 resolved 投递凭据（resolve 落盘后 DispatchAlert 未完成）
	// 与运行期 Ensure 落盘失败留下的待办，此处统一补建投递记录并驱动投递；
	// 静默窗口过期补发同临界区执行（markFiringReconcileLocked 写 ev.state，
	// 必须与 RemoveNodeState 互斥，见上方锁约定）。
	ev.mu.Lock()
	ev.reconcileOutboxLocked(now)
	// 静默窗口过期补发通知：维护期内被静默的 firing 事件，在最后一个匹配窗口
	// 过期后若事件仍在 firing（仍在超阈）恰好补发一次通知；维护期内已恢复的
	// 事件不再补发（失败路径由下次 tick 重试补发）。
	ev.reNotifyExpiredSilencedLocked(now)
	ev.mu.Unlock()
	if ev.afterTickFn != nil {
		ev.afterTickFn()
	}
}

// evalNode 对单节点执行全部启用规则的状态机推进（持 ev.mu）。
func (ev *AlertEvaluator) evalNode(node NodeRecord, rules []AlertRule, now time.Time) {
	ev.mu.Lock()
	defer ev.mu.Unlock()

	nowTS := now.Unix()
	ns, ok := ev.state[node.ID]
	if !ok {
		ns = make(map[string]*alertRuleState)
		ev.state[node.ID] = ns
	}
	for _, rule := range rules {
		st := ns[rule.ID]
		if st == nil {
			st = &alertRuleState{}
			ns[rule.ID] = st
		}
		ev.advanceRuleLocked(node, rule, st, nowTS)
	}
}

// advanceRuleLocked 单规则状态机推进。调用方必须已持有 ev.mu。
//   - check 结果 ok=false：数据不可得（无样本/无拓扑/离线拉不到指标）→ 不超阈也不恢复，仅返回；
//   - check 结果 breach：超阈 → 计时/触发/活跃刷新；
//   - check 结果 recovered（或 ok=false 且 allowRecoverWithoutData）：恢复 → 冷却判定或自动 resolve。
func (ev *AlertEvaluator) advanceRuleLocked(node NodeRecord, rule AlertRule, st *alertRuleState, nowTS int64) {
	hostname := node.Host.Hostname
	// R3-P1-01 / R4：遗留显示名身份（AIServicesVer < aiAIServicesIdentityVer）在
	// AI 评估 tick 迁移为稳定 history key 后再参与恢复证据核对。启动早期历史
	// 可能尚不可得（服务还没进过 history）：只要存在未解析显示名就保留
	// affectedLegacy，后续 tick 重试，不得一次性清除。resolver 未注入时保持原样
	// （永不匹配，保守保持 firing）。
	if isAIAlertRule(rule.Type) && st.affectedLegacy && ev.aiKeyResolver != nil {
		keys, resolved := ev.aiKeyResolver.ResolveAIIdentities(node.ID, st.affectedServices)
		st.affectedServices = keys
		st.affectedLegacy = !resolved
	}
	res := ev.checkRule(rule, node, nowTS)

	if !res.dataOK {
		if !st.activeEvent && !res.recoverWithoutData {
			// AI 规则：数据不可得同样清除进行中的超阈计时，防止被遥测间隙
			// 分隔的无关观测累计满足 duration_sec。
			if isAIAlertRule(rule.Type) {
				st.sinceTS = 0
			}
			return // 数据不可得且无活跃告警：什么都不做
		}
		if res.recoverWithoutData {
			// 特例：node_offline 在节点回到 online 后，指标/拓扑可能为空，但离线告警必须恢复。
			st.sinceTS = 0
			if st.activeEvent {
				ev.resolveActiveLocked(rule, node, st, nowTS)
			}
			return
		}
		// 数据暂时不可得且存在活跃告警：不 resolve（防抖），仅清除超阈计时。
		st.sinceTS = 0
		return
	}

	if res.breach {
		// 活跃期间：刷新事件 Detail（TriggerEvent 去重语义），避免每 tick 无意义写盘。
		if st.activeEvent {
			// P1-01（R2 case 2）：受影响集合跨刷新合并——既有未恢复身份保留，
			// 仅移除本轮已有新鲜健康证据者，再并入新超阈身份。Detail 未变但
			// 受影响集合变化时同样刷新元数据（事件 AIServices 同步）。
			merged := aiMergeAffectedServices(st.affectedServices, res.services, res.healthy)
			// R21-P1-01：触发指标随受影响集合同步跨刷新合并。
			mergedMetrics := aiMergeAffectedMetrics(st.affectedMetrics, res.metricTriggers, st.affectedServices, res.services, res.healthy)
			if (res.detail != "" && res.detail != st.lastDetail) || !aiSameServiceSet(merged, st.affectedServices) || !aiSameTriggerMetricMap(mergedMetrics, st.affectedMetrics) {
				ev.refreshActiveLocked(rule, node, hostname, res, merged, mergedMetrics, nowTS)
			}
			return
		}
		// 超阈累计计时。注意判定用的是「最新样本」，duration>0 时若样本年龄
		// 超出 duration（如离线节点指标停更后的旧高值），不能支撑「持续超阈」：
		// 视为数据过期，清除计时不触发。duration=0 表示立即触发，不启用过期检查。
		if rule.DurationSec > 0 && res.sampleTS > 0 && nowTS-res.sampleTS > int64(rule.DurationSec) {
			st.sinceTS = 0
			return
		}
		if st.sinceTS == 0 {
			st.sinceTS = nowTS
		}
		elapsed := nowTS - st.sinceTS
		// 冷却：活跃窗口结束后 cooldown 内指标仍超阈则抑制重新触发。
		if rule.CooldownSec > 0 && st.lastNotifyTS > 0 {
			if nowTS-st.lastNotifyTS < int64(rule.CooldownSec) {
				return
			}
		}
		if elapsed >= int64(rule.DurationSec) {
			ev.fireRuleLocked(rule, node, hostname, res, st, nowTS)
		}
		return
	}

	// 恢复正常：清除计时；活跃告警走自动 resolve。
	st.sinceTS = 0
	if st.activeEvent {
		// S1 AI 告警（P1-01）：恢复必须有既有受影响服务的新鲜健康证据。
		// 先前受影响服务消失（网关下线/序列退役/流量不足）时，其余健康服务
		// 不能替代其恢复证据：保持活跃事件，直到该服务重新出现并健康，或
		// 人工 ack。非 AI 规则与无受影响身份记录（旧事件）不受影响。
		if isAIAlertRule(rule.Type) {
			// P1-01（R3/R4/R5）：增量恢复持久化——本轮无超阈时，把已有新鲜健康证据
			// 的身份逐个从受影响集移除并同步落盘（事件 AIServices），否则部分
			// 恢复必须等待全部先前受影响服务同时健康才能推进。内存态仅在持久化
			// 成功后前移（R4）：写盘失败时保留原受影响集合，下一轮 tick 重试，
			// 避免重启后增量恢复进度丢失。
			pruned := aiMergeAffectedServices(st.affectedServices, nil, res.healthy)
			prunedMetrics := aiMergeAffectedMetrics(st.affectedMetrics, nil, st.affectedServices, nil, res.healthy)
			if len(pruned) != len(st.affectedServices) && len(pruned) > 0 {
				if ev.refreshActiveLocked(rule, node, hostname, alertCheckResult{detail: st.lastDetail}, pruned, prunedMetrics, nowTS) {
					st.affectedServices = pruned
					st.affectedMetrics = prunedMetrics
				}
			}
			if !aiRecoveryEvidenceComplete(st.affectedServices, res.healthy) {
				return
			}
			// P1-01（R5）：空集终态恢复先提交终态 resolve，持久化成功后才清空内存
			// 受影响身份。写盘失败时保留先前的受影响集合（aiRecoveryEvidenceComplete
			// 对空集恒为 true，若提前清空，后续 A 消失时 B 的健康证据即可在无 A 新
			// 证据的情况下 resolve）：下一轮 tick 必须 A 重新出现并给出新鲜健康
			// 证据才能再次 resolve。
			if len(pruned) == 0 {
				if ev.resolveActiveLocked(rule, node, st, nowTS) {
					st.affectedServices = nil
					st.affectedMetrics = nil
				}
				return
			}
		}
		ev.resolveActiveLocked(rule, node, st, nowTS)
	}
}

// aiRecoveryEvidenceComplete 报告既有活跃 AI 事件的恢复证据是否完整（P1-01）：
// 每个先前受影响服务都必须出现在本轮新鲜健康服务集合（res.healthy）中。
// affected 为空（非 AI 规则/旧事件无身份记录）时恒完整。
func aiRecoveryEvidenceComplete(affected, healthy []string) bool {
	if len(affected) == 0 {
		return true
	}
	set := make(map[string]bool, len(healthy))
	for _, h := range healthy {
		set[h] = true
	}
	for _, a := range affected {
		if !set[a] {
			return false
		}
	}
	return true
}

// aiMergeAffectedServices 合并活跃刷新后的受影响服务集合（P1-01 R2 case 2）：
// 既有 affected 中本轮已有新鲜健康证据（healthy）的身份移除（已恢复），其余
// 身份保留（未恢复），再并入新超阈身份 services（去重，保持既有顺序优先）。
func aiMergeAffectedServices(affected, services, healthy []string) []string {
	healthySet := make(map[string]bool, len(healthy))
	for _, h := range healthy {
		healthySet[h] = true
	}
	out := make([]string, 0, len(affected)+len(services))
	seen := make(map[string]bool, len(affected)+len(services))
	for _, a := range affected {
		if healthySet[a] || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	for _, s := range services {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// aiSameServiceSet 报告两个服务身份集合是否相同（顺序无关，重复忽略）。
func aiSameServiceSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, x := range a {
		set[x] = true
	}
	for _, x := range b {
		if !set[x] {
			return false
		}
	}
	return true
}

// aiMergeAffectedMetrics 合并活跃刷新后的受影响服务触发指标（R21-P1-01）：
// 与 aiMergeAffectedServices 同口径——既有 affected 中本轮已有新鲜健康证据
// （healthy）的身份移除，其余保留既有触发指标；再并入本轮新超阈身份（services）
// 的触发指标（metricTriggers，同身份已有条目时追加去重，保持确定性顺序）。
func aiMergeAffectedMetrics(existing, fresh map[string][]string, affected, services, healthy []string) map[string][]string {
	healthySet := make(map[string]bool, len(healthy))
	for _, h := range healthy {
		healthySet[h] = true
	}
	out := make(map[string][]string, len(affected)+len(services))
	seen := make(map[string]bool, len(affected)+len(services))
	for _, a := range affected {
		if healthySet[a] || seen[a] {
			continue
		}
		seen[a] = true
		if ms := existing[a]; len(ms) > 0 {
			out[a] = append([]string(nil), ms...)
		}
	}
	for _, s := range services {
		if seen[s] {
			if ms := fresh[s]; len(ms) > 0 {
				out[s] = aiMergeStringSlices(out[s], ms)
			}
			continue
		}
		seen[s] = true
		if ms := fresh[s]; len(ms) > 0 {
			out[s] = append([]string(nil), ms...)
		}
	}
	return out
}

// aiMergeStringSlices 合并两个字符串切片（a 顺序优先，b 追加去重）。
func aiMergeStringSlices(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, x := range a {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	for _, x := range b {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// aiSameTriggerMetricMap 报告两个触发指标映射是否相同（服务集合与各自指标
// 列表顺序无关比较）。
func aiSameTriggerMetricMap(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, am := range a {
		bm, ok := b[k]
		if !ok || !aiSameServiceSet(am, bm) {
			return false
		}
	}
	return true
}

// alertCheckResult 单规则判定结果。
type alertCheckResult struct {
	dataOK             bool     // 数据可得且完成判定（false 时无样本/无拓扑）
	breach             bool     // 超阈
	sampleTS           int64    // 判定依据数据的产生时间（unix 秒，用于样本过期判定）；0 = 无时间戳概念
	detail             string   // 触发/刷新事件的详情文本
	recoverWithoutData bool     // 数据不可得但仍视为恢复（仅 node_offline 上线）
	services           []string // S1 AI 规则：受影响服务身份（持久化到事件 AIServices，供恢复证据与 rehydrate）
	healthy            []string // S1 AI 规则恢复路径：本轮全部新鲜健康服务身份（P1-01 恢复证据核对）
	// metricTriggers（R21-P1-01）：ai_regression 全指标规则（Metric==""）下
	// 每个受影响服务的触发指标（服务 history key → 指标列表，确定性），随事件
	// AIMetricTriggers 持久化；rehydrate 还原后恢复证据按触发指标核对。
	metricTriggers map[string][]string
}

// isAIAlertRule 报告规则类型是否为 S1 AI 告警。
func isAIAlertRule(ruleType string) bool {
	switch ruleType {
	case AlertTypeAIErrorRateHigh, AlertTypeAIRegression:
		return true
	}
	return false
}

// checkRule 按规则类型采集实时数据并判定超阈（纯读 Store，无副作用）。
func (ev *AlertEvaluator) checkRule(rule AlertRule, node NodeRecord, nowTS int64) alertCheckResult {
	switch rule.Type {
	case AlertTypeNodeOffline:
		return ev.checkNodeOffline(rule, node, nowTS)
	case AlertTypeCPUHigh:
		return ev.checkMetricThreshold(rule, node, nowTS, func(s HostMetricSample) (float64, string) {
			return s.CPUPct, fmt.Sprintf("CPU 使用率 %.1f%% ≥ 阈值 %.1f%%", s.CPUPct, rule.Threshold)
		})
	case AlertTypeMemHigh:
		return ev.checkMetricThreshold(rule, node, nowTS, func(s HostMetricSample) (float64, string) {
			return s.MemUsedPct, fmt.Sprintf("内存使用率 %.1f%% ≥ 阈值 %.1f%%", s.MemUsedPct, rule.Threshold)
		})
	case AlertTypeTempHigh:
		return ev.checkTempHigh(rule, node, nowTS)
	case AlertTypeRAIDDegraded:
		return ev.checkRAIDDegraded(rule, node, nowTS)
	case AlertTypeKernelAlert:
		return ev.checkKernelAlert(rule, node, nowTS)
	case AlertTypeSMARTBadSector, AlertTypeDiskTempHigh, AlertTypeKernelMCE, AlertTypeKernelPCIEAER:
		if node.Status != graph.StatusOnline {
			return alertCheckResult{}
		}
		return checkHardwareAlert(rule, ev.hardware[node.ID], nowTS)
	case AlertTypeDiskIOSaturation:
		// 磁盘 IO 饱和判定采用 DiskIOPS（IOPS 是饱和的直接度量；bps 受条带/块大小影响，
		// 无设备级基准阈值可参照）。
		return ev.checkMetricThreshold(rule, node, nowTS, func(s HostMetricSample) (float64, string) {
			return s.DiskIOPS, fmt.Sprintf("磁盘 IOPS %.1f ≥ 阈值 %.1f", s.DiskIOPS, rule.Threshold)
		})
	case AlertTypeAIErrorRateHigh, AlertTypeAIRegression:
		// S1 AI 告警：观测源未注入（纯内存单测/降级）或节点离线时数据不可得，
		// 活跃事件保持不恢复。判定在 provider 内完成（自持 monitor/history 锁）。
		if ev.aiProvider == nil || node.Status != graph.StatusOnline {
			return alertCheckResult{}
		}
		res, ok := ev.aiProvider.EvaluateNodeAI(node.ID, []AlertRule{rule}, time.Unix(nowTS, 0))[rule.ID]
		if !ok {
			return alertCheckResult{}
		}
		return res
	default:
		return alertCheckResult{}
	}
}

// checkNodeOffline：离线判定 = Status 为 offline/unreachable，或 LastSeen 距今超 duration_sec
// （duration_sec=0 时仅按 Status）。恢复 = 节点回到 online。
// 节点 online 但其余数据源不可得时 recoverWithoutData=true（离线告警必须能恢复）。
func (ev *AlertEvaluator) checkNodeOffline(rule AlertRule, node NodeRecord, nowTS int64) alertCheckResult {
	offline := node.Status == graph.StatusOffline || node.Status == graph.StatusUnreachable
	if node.Status == graph.StatusOnline && rule.DurationSec > 0 && !node.LastSeen.IsZero() {
		if nowTS-node.LastSeen.Unix() > int64(rule.DurationSec) {
			offline = true
		}
	}
	// 离线判定无样本过期问题：节点离线本身就是持续状态，sampleTS=0 不启用过期检查。
	if offline {
		return alertCheckResult{
			dataOK: true,
			breach: true,
			detail: fmt.Sprintf("节点状态 %q，最后心跳 %s", node.Status, node.LastSeen.Format(time.RFC3339)),
		}
	}
	// 节点在线：离线告警视为恢复（即便指标不可得也应恢复）。
	return alertCheckResult{dataOK: true, recoverWithoutData: true}
}

// checkMetricThreshold：取回看窗口（now-300s）内最新样本，按取值器与阈值比较。无样本 dataOK=false。
func (ev *AlertEvaluator) checkMetricThreshold(rule AlertRule, node NodeRecord, nowTS int64, pick func(HostMetricSample) (float64, string)) alertCheckResult {
	samples := ev.store.GetNodeMetricsHistory(node.ID, nowTS-alertMetricLookbackSec)
	if len(samples) == 0 {
		return alertCheckResult{}
	}
	latest := samples[len(samples)-1]
	val, detail := pick(latest)
	if val >= rule.Threshold {
		return alertCheckResult{dataOK: true, breach: true, sampleTS: latest.TS, detail: detail}
	}
	return alertCheckResult{dataOK: true, sampleTS: latest.TS}
}

// checkTempHigh：最新传感器快照 Temps 最大值与阈值比较（拓扑 kind=="temp" 作回退）。无数据 dataOK=false。
func (ev *AlertEvaluator) checkTempHigh(rule AlertRule, node NodeRecord, _ int64) alertCheckResult {
	maxVal, name := 0.0, ""
	found := false
	hist := ev.store.GetSensorHistory(node.ID)
	if len(hist) > 0 {
		latest := hist[len(hist)-1]
		for _, p := range latest.Temps {
			if !found || p.Value > maxVal {
				maxVal, name, found = p.Value, p.Name, true
			}
		}
	}
	sensorTS := int64(0)
	if len(hist) > 0 {
		sensorTS = hist[len(hist)-1].TimestampUnix
	}
	if !found {
		// 回退：拓扑报告 temp 传感器。
		if rep, ok := ev.store.GetTopologyReport(node.ID); ok {
			for _, sr := range rep.Sensors {
				if sr.Kind == "temp" && (!found || sr.Value > maxVal) {
					maxVal, name, found = sr.Value, sr.Name, true
				}
			}
		}
	}
	if !found {
		return alertCheckResult{}
	}
	if maxVal >= rule.Threshold {
		return alertCheckResult{dataOK: true, breach: true, sampleTS: sensorTS, detail: fmt.Sprintf("传感器 %s 温度 %.1f°C ≥ 阈值 %.1f°C", name, maxVal, rule.Threshold)}
	}
	return alertCheckResult{dataOK: true, sampleTS: sensorTS}
}

// alertRaidBadStateSubstrings RAID 降级「坏态子串」判定集合（小写匹配）。
// 采集端实际产出核实（internal/topology/raid.go）：
//   - mdadm：`mdadm --detail` 的 State 行**原样**填入，可能是整串多状态
//     （如仓库 raid_test.go 真实 fixture："clean, degraded, recovering"、"clean, degraded"）；
//   - btrfs：健康产出 "active"；
//   - lvm-raid：健康 "active"，降级 "degraded"，失效 "inactive"；
//   - zfs：`zpool status` State 列（健康 "ONLINE"，坏态 "DEGRADED"/"FAULT"/"UNAVAIL"/"REMOVED"）；
//   - hwraid(storcli)：VD State 原样（"Optl"/"Optimal"/"Failed"/"Degraded"）。
//
// 因此采用坏态子串判定而非健康白名单整串匹配：健康值集合（active/clean/optimal/
// optimal-online/onln/online/ready/healthy）过于发散且 "active" 与 "inactive" 存在
// 子串包含关系，白名单方向必然误判；坏态方向只需覆盖少数确定词。
// 注：mdadm 健康整串（"clean"）不含任何坏态子串；同步中状态
// （"recovering"/"repairing"）本身不算坏态，仅当与 degraded 等共现（如
// "clean, degraded, recovering" 含 degraded）才判降级。
var alertRaidBadStateSubstrings = []string{
	"degraded", "broken", "failed", "offline", "fault", "crashed",
	"inactive",           // lvm-raid 失效（含 "inactive"，不与 "active" 混淆：子串包含关系反向成立）
	"unavail", "removed", // zfs 坏态 vdev/pool 状态
}

// alertRaidStateIsBad 归一化小写后判定 State 是否含坏态子串。
func alertRaidStateIsBad(state string) bool {
	norm := strings.ToLower(strings.TrimSpace(state))
	for _, bad := range alertRaidBadStateSubstrings {
		if strings.Contains(norm, bad) {
			return true
		}
	}
	return false
}

// checkRAIDDegraded：拓扑报告中任一阵列 State 含坏态子串 / FailedDisks>0 / ActiveDisks<TotalDisks 即超阈。
// 无拓扑 dataOK=false；全部阵列健康即恢复。
func (ev *AlertEvaluator) checkRAIDDegraded(rule AlertRule, node NodeRecord, _ int64) alertCheckResult {
	rep, ok := ev.store.GetTopologyReport(node.ID)
	if !ok {
		return alertCheckResult{}
	}
	var bad []string
	for _, a := range rep.RAIDArrays {
		degraded := alertRaidStateIsBad(a.State) || a.FailedDisks > 0 ||
			(a.TotalDisks > 0 && a.ActiveDisks < a.TotalDisks)
		if degraded {
			bad = append(bad, fmt.Sprintf("%s state=%s active=%d/%d failed=%d",
				a.Device, a.State, a.ActiveDisks, a.TotalDisks, a.FailedDisks))
		}
	}
	// 拓扑类（raid/kernel）反映的是最新持久化报告，无采集时间戳精确度要求，sampleTS=0。
	if len(bad) > 0 {
		return alertCheckResult{dataOK: true, breach: true, detail: "RAID 降级: " + strings.Join(bad, "; ")}
	}
	return alertCheckResult{dataOK: true}
}

// alertKernelBadLevels 内核日志告警级别集合（syslog 严重级 >= err；大小写容错）。
var alertKernelBadLevels = map[string]bool{"emerg": true, "alert": true, "crit": true, "err": true}

// checkKernelAlert：内核日志尾部 50 条含 err 级以上条目，或拓扑 KernelAlerts 非空即超阈。
// 事件去重按 (rule, node) 由 TriggerEvent 保证；日志尾部与拓扑都缺失 dataOK=false。
// 任一数据源存在即为有效观测：日志尾部存在（无论有无异常条目）或拓扑报告存在
// （无论有无 KernelAlerts）都视为已完成判定，健康时正常恢复，不因另一源缺失而悬挂。
func (ev *AlertEvaluator) checkKernelAlert(rule AlertRule, node NodeRecord, _ int64) alertCheckResult {
	hasLogTail := false
	logs := ev.store.GetNodeKernelLogs(node.ID)
	if len(logs) > 0 {
		hasLogTail = true
		if len(logs) > alertKernelLogTail {
			logs = logs[len(logs)-alertKernelLogTail:]
		}
	}
	var bad []string
	for _, e := range logs {
		if alertKernelBadLevels[strings.ToLower(strings.TrimSpace(e.Level))] {
			bad = append(bad, fmt.Sprintf("[%s] %s", e.Level, e.Message))
		}
	}
	rep, hasTopology := ev.store.GetTopologyReport(node.ID)
	var alerts []string
	if hasTopology {
		alerts = rep.KernelAlerts
	}
	if !hasLogTail && !hasTopology {
		return alertCheckResult{}
	}
	if len(bad) == 0 && len(alerts) == 0 {
		return alertCheckResult{dataOK: true}
	}
	var parts []string
	if len(bad) > 0 {
		parts = append(parts, "dmesg 异常: "+bad[len(bad)-1]) // 只展示最末一条，避免事件 Detail 过长
	}
	if len(alerts) > 0 {
		parts = append(parts, "硬件告警: "+strings.Join(alerts, "; "))
	}
	return alertCheckResult{dataOK: true, breach: true, detail: strings.Join(parts, " | ")}
}

// ---------------- 状态机副作用（广播 + Webhook + 持久化） ----------------

// fireRuleLocked 首次触发：静默匹配 → TriggerEventWithSilence（事件与静默元数据
// 原子落盘）→ Publish("alert_triggered") → DispatchAlert。
// TriggerEvent 失败（含 store 已关闭）仅记日志，不更新内存态（下轮重试）。
// 命中生效维护窗口时：事件持久化即携带静默标记（单次 store 操作），WS 广播
// payload 同样携带标记（前端抑制打断式 toast）；DispatchAlert 照常调用，
// 由投递器/发件箱按 silenced 标记落 suppressed 投递记录并跳过实际投递。
//
// 崩溃安全（P1-05/P1-07）：事件落盘与发件箱投递记录分属两个文件，无法单次原子写。
// 崩溃窗口（事件已落盘、发件箱无记录）由本函数自愈：store 去重路径（created=
// false）说明事件已存在，此时照常 DispatchAlert——Ensure 为发件箱补建记录
// （pending/suppressed 按当前静默状态），ClaimByID 按投递 ID 认领保证已存在的
// pending 记录不被重复入队；WS 广播不补发（纯展示通道，重复 toast 无收益）。
func (ev *AlertEvaluator) fireRuleLocked(rule AlertRule, node NodeRecord, hostname string, res alertCheckResult, st *alertRuleState, nowTS int64) {
	title := rule.Name
	if title == "" {
		title = rule.Type
	}
	var window *AlertSilenceWindow
	if w := ev.matchingSilenceLocked(node, rule.Type, nowTS); w != nil {
		window = w
	}
	event, created, err := ev.alerts.TriggerEventWithSilenceAndServices(rule, node.ID, hostname, title, res.detail, window, res.services, res.metricTriggers, nowTS)
	if err != nil {
		fmt.Printf("alert evaluator: 触发事件持久化失败 rule=%s node=%s: %v\n", rule.ID, node.ID, err)
		return
	}
	st.activeEvent = true
	st.lastNotifyTS = nowTS
	st.lastDetail = res.detail
	// S1 AI 告警（P1-01）：记录受影响服务身份供恢复证据核对（与事件 AIServices 同步）。
	st.affectedServices = append([]string(nil), res.services...)
	// R21-P1-01：触发指标身份同步记录（与事件 AIMetricTriggers 同步）。
	st.affectedMetrics = nil
	if len(res.metricTriggers) > 0 {
		st.affectedMetrics = make(map[string][]string, len(res.metricTriggers))
		for k, ms := range res.metricTriggers {
			st.affectedMetrics[k] = append([]string(nil), ms...)
		}
	}
	// 补投递待办按投递凭据落盘结果消费（P1-05）：DispatchAlert 确认发件箱记录
	// 已持久化（返回 true 或事件已有投递记录）才清除；Ensure 落盘失败时保留待办，
	// 由后续 runTick 重试补投递。
	if ev.disp != nil {
		if !ev.disp.DispatchAlert(event) && !ev.outboxHasEvent(event.ID) {
			st.needsOutboxReconcile = true
		} else {
			st.needsOutboxReconcile = false
		}
	}
	if !created {
		// store 已存在同 (rule, node) 的 firing 事件（如重启重建态前的遗留事件）：
		// 初始触发通知可能尚未投递（崩溃恢复路径：事件已落盘但发件箱无记录，
		// 或发件箱记录仍是 suppressed），上方 DispatchAlert 已按当前静默状态
		// 补建投递记录并驱动一次投递（Ensure 幂等 + ClaimByID 按投递 ID 认领
		// 去重，不会重复投递已 pending 的记录，也不连带租走其他到期记录）。
		return
	}
	if ev.bc != nil {
		ev.bc.Publish("alert_triggered", node.ID, event)
	}
}

// matchingSilenceLocked 返回命中助手（节点/分组/规则类型 AND 匹配）且在 nowTS 时刻
// 生效的第一个静默窗口；无命中或未初始化存储时返回 nil。调用方必须已持有 ev.mu。
func (ev *AlertEvaluator) matchingSilenceLocked(node NodeRecord, ruleType string, nowTS int64) *AlertSilenceWindow {
	if ev.silences == nil {
		return nil
	}
	windows := ev.silences.ActiveFor(node.ID, node.Meta.Group, ruleType, nowTS)
	if len(windows) == 0 {
		return nil
	}
	return &windows[0]
}

// reNotifyExpiredSilencedLocked 静默窗口过期补发：维护期内被静默的 firing 事件，
// 若最后一个匹配窗口已过期且事件仍在 firing，恰好补发一次通知（Publish +
// DispatchAlert），并清除持久化的静默标记；已被其他窗口覆盖或维护期内
// 已恢复（resolved）的事件不补发。返回补发事件数。
//
// 条件转换（P1）：标记清除经 UnsilenceEventIfFiring 在 store 锁内完成并复查
// 状态仍为 firing——并发 ack/resolve 的事件不会被补发；持久化失败时不广播/
// 不投递（下一 tick 事件仍带标记且无生效窗口，自动重试，杜绝每 tick 重复通知）。
//
// 补投递待办（P1-02）：静默标记清除已落盘但 DispatchAlert 未确认投递凭据持久化
// （Ensure 落盘失败且发件箱无该事件记录）时，置位 needsOutboxReconcile 保留
// firing 补投递待办——旧实现忽略 DispatchAlert 返回值，suppressed 记录经 Ensure
// 回滚后事件已 unsilenced，后续 tick 的「!e.Silenced continue」直接跳过该事件，
// 通知丢失直到重启。待办由 reconcileOutboxLocked 下一轮 tick 重试。
func (ev *AlertEvaluator) reNotifyExpiredSilencedLocked(now time.Time) int {
	if ev.silences == nil {
		return 0
	}
	events, _ := ev.alerts.ListEvents(AlertStatusFiring)
	nowTS := now.Unix()
	renotified := 0
	for _, e := range events {
		if !e.Silenced {
			continue
		}
		group := ""
		if node, ok := ev.store.GetNode(e.NodeID); ok {
			group = node.Meta.Group
		}
		if len(ev.silences.ActiveFor(e.NodeID, group, e.RuleType, nowTS)) > 0 {
			continue // 仍有覆盖该事件的生效窗口，维持静默。
		}
		updated, cleared, err := ev.alerts.UnsilenceEventIfFiring(e.ID)
		if err != nil {
			fmt.Printf("alert evaluator: 清除静默标记失败 event=%s: %v\n", e.ID, err)
			continue
		}
		if !cleared {
			// 事件已被并发 ack/resolve 或已删除：不再补发触发通知。
			continue
		}
		if ev.bc != nil {
			ev.bc.Publish("alert_triggered", e.NodeID, updated)
		}
		if ev.disp != nil {
			if !ev.disp.DispatchAlert(updated) && !ev.outboxHasEvent(updated.ID) {
				// 投递凭据未落盘：静默标记已清除、本事件不会再被下方循环选中，
				// 必须保留 firing 补投递待办由下一轮 tick 重试。
				ev.markFiringReconcileLocked(updated.NodeID, updated.RuleID)
			}
		}
		renotified++
	}
	return renotified
}

// markFiringReconcileLocked 置位 (nodeID, ruleID) 活跃事件的 firing 补投递待办；
// 无对应活跃内存态时静默跳过（事件已被删除/规则状态不存在，无处承载待办）。
// 读写 ev.state，调用方必须已持有 ev.mu（runTick 临界区，与 RemoveNodeState
// 的 ev.state 删除互斥——无锁并发时 -race 直接报 concurrent map read/write）。
func (ev *AlertEvaluator) markFiringReconcileLocked(nodeID, ruleID string) {
	ns, ok := ev.state[nodeID]
	if !ok {
		return
	}
	st := ns[ruleID]
	if st == nil {
		return
	}
	st.needsOutboxReconcile = true
}

// refreshActiveLocked 活跃期间刷新事件 Detail/标题（TriggerEvent 去重路径）。
// 同时携带当前命中的静默窗口（若有）：维护窗口在活跃期内新建时，事件经去重
// 刷新补上静默标记；未命中时保留既有标记（清除由过期补发路径负责）。
// S1 AI 告警（P1-01）：services 为跨刷新合并后的受影响身份（aiMergeAffected
// Services），同步刷新事件 AIServices 与内存态 affectedServices——旧实现走无
// 服务的 TriggerEventWithSilence，受影响身份在活跃刷新后丢失，恢复证据核对
// 失去最新基准。R21-P1-01：metricTriggers 为跨刷新合并后的触发指标身份，
// 同步刷新事件 AIMetricTriggers 与内存态 affectedMetrics。返回值报告持久化
// 是否成功（P1-01 R4）：失败时内存态不得前移，调用方据此决定是否采用 services。
func (ev *AlertEvaluator) refreshActiveLocked(rule AlertRule, node NodeRecord, hostname string, res alertCheckResult, services []string, metricTriggers map[string][]string, nowTS int64) bool {
	var window *AlertSilenceWindow
	if w := ev.matchingSilenceLocked(node, rule.Type, nowTS); w != nil {
		window = w
	}
	event, _, err := ev.alerts.TriggerEventWithSilenceAndServices(rule, node.ID, hostname, rule.Name, res.detail, window, services, metricTriggers, nowTS)
	if err != nil {
		return false
	}
	st := ev.state[node.ID][rule.ID]
	if st != nil {
		st.lastDetail = res.detail
		if len(services) > 0 {
			st.affectedServices = append([]string(nil), services...)
		}
		if len(metricTriggers) > 0 {
			st.affectedMetrics = make(map[string][]string, len(metricTriggers))
			for k, ms := range metricTriggers {
				st.affectedMetrics[k] = append([]string(nil), ms...)
			}
		}
	}
	_ = event
	return true
}

// resolveActiveLocked 自动恢复：ResolveRuleNodeEvent → Publish("alert_resolved") → DispatchAlert。
// 失败（含无匹配 firing）仅记日志并清除活跃标记，防止状态卡死。
// 返回值报告终态 resolve 是否持久化成功（P1-01 R5）：AI 空集终态恢复据此决定
// 是否清空内存 affectedServices——失败时调用方保留先前受影响集合，下一轮 tick
// 以重新出现的恢复证据重试。
//
// resolved 补投递待办（P1-02）：resolve 落盘后 DispatchAlert 未确认 resolved
// 投递凭据落盘（Ensure 失败且全部当前目标未建齐 resolved 记录）时，事件入
// pendingResolved 待办由 reconcileOutboxLocked 下一轮 tick 重试——旧实现直接
// 忽略 DispatchAlert 返回值且 resolve 后无任何待办承载，resolved 通知随之
// 永久丢失。firing 待办（needsOutboxReconcile）在 resolve 时作废：firing 阶段
// 投递凭据已无意义（事件不再是 firing），resolved 阶段凭据由独立待办跟踪。
func (ev *AlertEvaluator) resolveActiveLocked(rule AlertRule, node NodeRecord, st *alertRuleState, nowTS int64) bool {
	event, found, err := ev.alerts.ResolveRuleNodeEvent(rule.ID, node.ID)
	if err != nil {
		fmt.Printf("alert evaluator: 恢复事件持久化失败 rule=%s node=%s: %v\n", rule.ID, node.ID, err)
		return false
	}
	st.activeEvent = false
	st.needsOutboxReconcile = false // 事件已 resolve：firing 补投递待办作废
	if !found {
		return true // 事件已被人工 ack/删除：无广播与投递必要
	}
	if ev.bc != nil {
		ev.bc.Publish("alert_resolved", node.ID, event)
	}
	if ev.disp != nil {
		if !ev.disp.DispatchAlert(event) && !ev.reconcileResolvedCredentialsConfirmed(event.ID, ev.reconcileTargetsLocked()) {
			// resolved 投递凭据未落盘（部分目标缺凭据同样入待办）：入 resolved
			// 补投递待办，下一轮 tick 重试。
			ev.enqueueResolvedReconcileLocked(event, nowTS)
		}
	}
	return true
}

// reconcileOutboxLocked 重启后发件箱补投递（P1-05/P1-02）：消费两类待办——
//  1. firing 待办（alertRuleState.needsOutboxReconcile，rehydrate/触发/过期补发
//     路径置位）：对每个待办的活跃事件按当前静默状态 DispatchAlert；
//  2. resolved 待办（pendingResolved，resolve 失败路径/rehydrate 补查入队）：
//     对每个待办的 resolved 事件快照 DispatchAlert（Ensure 幂等补建 resolved
//     阶段投递记录）。
//
// WebhookDispatcher 内部 Ensure 幂等补建/迁移投递记录（无记录补 pending；
// suppressed 且窗口已过期迁移 pending 补发；已有记录不重复入队），ClaimByID
// 按投递 ID 认领保证至多一个在途投递尝试。不广播（纯展示通道，重复 toast 无
// 收益）；节点已删除/规则已停用的事件同样补投：事件仍持久化在 store 且 firing
// 状态是事实，误投代价远小于漏投（重启即恢复）。
//
// 待办消费条件（P1-05 持久化失败不丢待办）：仅当投递凭据确认已持久化才清除
// 待办——DispatchAlert 返回 true（全部匹配目标 Ensure 落盘成功），或事件在
// 发件箱已有对应阶段投递记录（firing 待办查 HasEvent；resolved 待办查
// HasEventPhase——firing 记录不能替代 resolved 凭据，投递键含阶段）。
// Ensure 落盘失败时 DispatchAlert 返回 false 且无对应阶段记录：待办保留，由
// 下一轮 runTick 重试，直到投递凭据真正落盘；发件箱不可用（无记录且
// DispatchAlert 未确认）时同样保留待办。firing 事件在 store 中已消失（被
// resolve/ack/删除）时 firing 待办作废；resolved 待办超龄（resolvedReconcileTTL）
// 或事件历史已裁剪时出队作废。
//
// 锁约定：调用方必须已持有 ev.mu（runTick 临界区，与 evalNode/markFiringReconcileLocked
// 同锁）。本函数与 reNotifyExpiredSilencedLocked 在 runTick 的同一 ev.mu 临界区内
// 连续执行——两者读写 ev.state，须与 RemoveNodeState 的 ev.state 删除互斥。
// reconcileOutboxLocked 不再自持锁（runTick 已持锁，重复 Lock 即死锁）。
func (ev *AlertEvaluator) reconcileOutboxLocked(now time.Time) {
	if ev.disp == nil {
		return
	}
	for nodeID, rules := range ev.state {
		for ruleID, st := range rules {
			if !st.needsOutboxReconcile {
				continue
			}
			st.needsOutboxReconcile = false
			events, _ := ev.alerts.ListEvents(AlertStatusFiring)
			var pending *alertRuleState
			for i := range events {
				e := events[i]
				if e.NodeID == nodeID && e.RuleID == ruleID {
					pending = st
					ok := ev.disp.DispatchAlert(e)
					// 投递凭据未确认落盘（Ensure 失败且发件箱无该事件记录）：
					// 保留待办，下一轮 runTick 重试补投递。
					if !ok && !ev.outboxHasEvent(e.ID) {
						st.needsOutboxReconcile = true
					}
					break
				}
			}
			_ = pending // 事件在 store 中已消失（resolve/ack/删除）：待办作废
		}
	}
	ev.reconcileResolvedLocked(now)
}

// reconcileResolvedLocked 消费 resolved 阶段补投递待办（P1-02）：对每个待办
// 的 resolved 事件快照 DispatchAlert（Ensure 按 event|target|resolved 幂等补建
// 投递记录）。义务退役条件（P1-02）：DispatchAlert 返回 true（全部匹配目标
// Ensure 落盘成功），或发件箱已为全部当前 Webhook 目标建齐该事件 resolved
// 阶段投递记录（reconcileResolvedCredentialsConfirmed——部分目标缺凭据时
// HasEventPhase 为 true 也不退役，保留待办下一轮补建缺失目标）。Ensure 落盘
// 失败（返回 false 且凭据未建齐）保留待办下一轮重试；待办超龄
// （resolvedReconcileTTL）出队作废。
// 调用方必须已持有 ev.mu。
func (ev *AlertEvaluator) reconcileResolvedLocked(now time.Time) {
	if len(ev.pendingResolved) == 0 {
		return
	}
	nowTS := now.Unix()
	cutoff := nowTS - int64(resolvedReconcileTTL.Seconds())
	targets := ev.reconcileTargetsLocked()
	for id, pr := range ev.pendingResolved {
		if pr.nowTS < cutoff {
			delete(ev.pendingResolved, id) // 超龄待办作废
			continue
		}
		ok := ev.disp.DispatchAlert(pr.ev)
		// resolved 义务退役：DispatchAlert 确认全部匹配目标落盘成功，或全部
		// 当前目标的 resolved 投递凭据已建齐（含本轮 Ensure 落盘的记录）。
		if ok || ev.reconcileResolvedCredentialsConfirmed(pr.ev.ID, targets) {
			delete(ev.pendingResolved, id)
		}
		// 未确认（部分目标缺凭据/Ensure 失败）：保留待办，下一轮 tick 重试。
	}
}

// reconcileResolvedCredentialsConfirmed 报告事件是否为全部当前 Webhook 目标都
// 已有 resolved 阶段投递凭据（投递 ID 按 outboxDeliveryID(outboxKey(event,
// target, resolved)) 逐目标核对，firing 记录不能替代 resolved 凭据）。目标
// 列表为空（无目标可核对）时退化按阶段查询 HasEventPhase：发件箱已有该事件
// resolved 记录即视为凭据已建（无目标时 DispatchAlert 空转，记录一旦建立
// 即完整）。发件箱不可查（disp 不实现任一查询）时保守返回 false。
func (ev *AlertEvaluator) reconcileResolvedCredentialsConfirmed(eventID string, targets []WebhookTarget) bool {
	if len(targets) == 0 {
		return ev.outboxHasEventPhase(eventID, AlertStatusResolved)
	}
	type deliveryOutbox interface{ HasDelivery(string) bool }
	ob, ok := ev.disp.(deliveryOutbox)
	if !ok {
		return ev.outboxHasEventPhase(eventID, AlertStatusResolved)
	}
	for _, t := range targets {
		if !ob.HasDelivery(outboxDeliveryID(outboxKey(eventID, t.ID, AlertStatusResolved))) {
			return false
		}
	}
	return true
}

// outboxHasEvent 报告发件箱是否存在该事件的投递记录；发件箱不可用（无记录可查）
// 时返回 false——调用方据此保守保留补投递待办。
func (ev *AlertEvaluator) outboxHasEvent(eventID string) bool {
	type eventOutbox interface{ HasEvent(string) bool }
	if ob, ok := ev.disp.(eventOutbox); ok {
		return ob.HasEvent(eventID)
	}
	return false
}

// outboxHasEventPhase 报告发件箱是否存在该事件指定阶段（firing/resolved）的投递
// 记录；发件箱不可用（无记录可查）时返回 false——调用方据此保守保留补投递待办。
// resolved 待办消费必须按阶段判定：事件存在 firing 记录不能证明 resolved 通知
// 已建（投递键含阶段，两阶段记录独立）。
func (ev *AlertEvaluator) outboxHasEventPhase(eventID, phase string) bool {
	type phaseOutbox interface{ HasEventPhase(string, string) bool }
	if ob, ok := ev.disp.(phaseOutbox); ok {
		return ob.HasEventPhase(eventID, phase)
	}
	return false
}

// 编译期断言：真实 EventBroadcaster/WebhookDispatcher 满足抽象接口。
var _ AlertEventPublisher = (*EventBroadcaster)(nil)
var _ WebhookAlertDispatcher = (*WebhookDispatcher)(nil)

// 编译期断言：生产接线（server.go initAlertSubsystem：ev.disp = *WebhookDispatcher）
// 必须满足评估器的发件箱凭据查询接口——否则 outboxHasEventPhase /
// hasResolvedDeliveryCredentialForAll 的可选接口探测在生产恒失败（recorder 等
// fake 不实现则走保守路径），补投递对账形同虚设。
var _ interface{ HasEventPhase(string, string) bool } = (*WebhookDispatcher)(nil)
var _ interface{ HasDelivery(string) bool } = (*WebhookDispatcher)(nil)
