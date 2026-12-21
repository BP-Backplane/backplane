package master

// 告警中心（Alert Center）Master 端持久化存储：规则 / 事件历史 / Webhook 目标三块数据。
//
// 持久化模式与 webservicesTargetStore 保持一致（写盘统一走 atomic_file.go 的 writeFileAtomic）：
//   - 落盘文件 alerts_rules.json / alerts_history.json / alerts_webhooks.json（均 0600），
//     临时文件写后原子 rename；
//   - 全部读写由 AlertStore.mu（RWMutex）互斥保护；写路径持锁落盘、落盘失败回滚内存快照；
//   - DataDir 为空时纯内存运行（单测友好），不落盘。
//
// 安全红线：Webhook 的 Secret/SigningSecret 只能通过 ListWebhooksInternal/GetWebhookInternal
// 暴露给 Master 内部投递器；任何 HTTP 读路径必须使用 ListWebhookViews/GetWebhookView 的脱敏视图，
// 严禁把明文 secret 序列化回前端。更新已有 Webhook 时 Secret/SigningSecret 为空串表示
// 「留空不覆盖」，保留旧密文（防误清凭据，与 webservices_targets 语义一致）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// alertEventsMax 事件历史上限：超限裁剪时优先保留 firing 事件（裁剪最旧的 resolved/acked），
// 避免长期运行节点的历史把仍活跃的告警挤出持久化文件。
const alertEventsMax = 1000

// ErrAlertStoreClosed 表示 AlertStore 已 Close：此后任何写操作均返回此错误，绝不静默丢数据。
var ErrAlertStoreClosed = errors.New("alert store 已关闭")

// AlertStore 管理告警规则、事件历史与 Webhook 目标的持久化与内存状态。
type AlertStore struct {
	mu sync.RWMutex

	closed bool // Close() 后置 true；之后所有写操作拒绝并返回 ErrAlertStoreClosed

	rulesPath    string // DataDir 为空时为空串（纯内存模式）
	historyPath  string
	webhooksPath string

	rules    []AlertRule
	events   []AlertEvent // 按触发时间先后追加；读取时按需排序
	webhooks []WebhookTarget

	// deliveryStates 为事件 ID → 通知投递聚合状态（pending/suppressed/delivered/failed）
	// 的派生映射，由通知发件箱（alert_notification_outbox）在状态迁移时写回；
	// 仅内存态（发件箱文件自身持久化，重启后重建），ListEvents 序列化时填充到事件副本。
	deliveryStates map[string]string

	persistRulesFn    func([]AlertRule) error
	persistEventsFn   func([]AlertEvent) error
	persistWebhooksFn func([]WebhookTarget) error
}

// newAlertStore 构造 AlertStore；dataDir 非空时确保目录存在（0700）并加载三个持久化文件，
// 文件缺失/为空视为空数据，解析失败仅告警不阻断启动。规则文件缺失/为空时种入内置默认规则
// （只在缺失时种入，绝不覆盖用户已修改的规则；升级时经 mergeMissingBuiltinAlertRules 补齐）。
func newAlertStore(dataDir string) (*AlertStore, error) {
	st := &AlertStore{deliveryStates: make(map[string]string)}
	// 无论是否落盘，规则缺失时都种入内置默认规则（纯内存模式与单测保持一致语义）。
	st.rules = alertDefaultRules()
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("创建告警数据目录失败: %w", err)
		}
		st.rulesPath = filepath.Join(dataDir, "alerts_rules.json")
		st.historyPath = filepath.Join(dataDir, "alerts_history.json")
		st.webhooksPath = filepath.Join(dataDir, "alerts_webhooks.json")
		if err := st.loadRules(); err != nil {
			return nil, err
		}
		st.loadEvents()
		st.loadWebhooks()
	}
	return st, nil
}

// alertDefaultRules 返回内置规则。新增硬件规则由运维按需启用。
// 阈值/时长为保守默认值，用户可在规则管理页修改。
func alertDefaultRules() []AlertRule {
	return []AlertRule{
		{ID: "ar_node_offline", Name: "节点离线", Enabled: true, Type: AlertTypeNodeOffline, Severity: SeverityCritical, DurationSec: 120},
		{ID: "ar_cpu_high", Name: "CPU 使用率过高", Enabled: true, Type: AlertTypeCPUHigh, Severity: SeverityWarning, Threshold: 90, DurationSec: 300},
		{ID: "ar_mem_high", Name: "内存使用率过高", Enabled: true, Type: AlertTypeMemHigh, Severity: SeverityWarning, Threshold: 90, DurationSec: 300},
		{ID: "ar_temp_high", Name: "温度过高", Enabled: true, Type: AlertTypeTempHigh, Severity: SeverityCritical, Threshold: 85, DurationSec: 120},
		{ID: "ar_raid_degraded", Name: "RAID 降级", Enabled: true, Type: AlertTypeRAIDDegraded, Severity: SeverityCritical, DurationSec: 0},
		{ID: "ar_kernel_alert", Name: "内核异常日志", Enabled: true, Type: AlertTypeKernelAlert, Severity: SeverityCritical, DurationSec: 0},
		{ID: "ar_disk_io_saturation", Name: "磁盘 IO 饱和", Enabled: true, Type: AlertTypeDiskIOSaturation, Severity: SeverityWarning, Threshold: 95, DurationSec: 180},
		{ID: "ar_smart_bad_sector", Name: "S.M.A.R.T. 坏道或介质错误", Type: AlertTypeSMARTBadSector, Severity: SeverityCritical, Threshold: 1},
		{ID: "ar_disk_temp_high", Name: "物理硬盘过温", Type: AlertTypeDiskTempHigh, Severity: SeverityWarning, Threshold: 60},
		{ID: "ar_kernel_mce", Name: "CPU Machine Check 异常", Type: AlertTypeKernelMCE, Severity: SeverityCritical},
		{ID: "ar_kernel_pcie_aer", Name: "PCIe AER 错误", Type: AlertTypeKernelPCIEAER, Severity: SeverityWarning},
		// S1 AI 规则：默认禁用（运维按集群流量启用），阈值/窗口为保守默认。
		{ID: "ar_ai_error_rate_high", Name: "AI 网关错误率过高", Type: AlertTypeAIErrorRateHigh, Severity: SeverityWarning, Threshold: 5, Window: "5m", MinRequests: 20, DurationSec: 60, CooldownSec: 600},
		{ID: "ar_ai_regression", Name: "AI 推理性能回归", Type: AlertTypeAIRegression, Severity: SeverityWarning, Window: "1h", DurationSec: 120, CooldownSec: 1800},
	}
}

// mergeMissingBuiltinAlertRules 把 defaults 中 ID 不在 existing 的规则追加进去
// （JSON 与 SQL 初始化共用的合并语义）：用户已修改/已存在的规则一律保留，
// 仅补齐缺失的内置规则（含 S1 AI 规则），保证旧安装升级后新规则自动种入。
func mergeMissingBuiltinAlertRules(existing, defaults []AlertRule) []AlertRule {
	ids := make(map[string]bool, len(existing))
	for _, r := range existing {
		ids[r.ID] = true
	}
	out := existing
	for _, r := range defaults {
		if !ids[r.ID] {
			out = append(out, r)
		}
	}
	return out
}

// loadRules 加载规则文件；文件不存在/为空时种入默认规则并落盘（幂等初始化）。
// 已有规则保留用户设置，经 mergeMissingBuiltinAlertRules 仅追加缺失的内置规则。
func (st *AlertStore) loadRules() error {
	raw, err := os.ReadFile(st.rulesPath)
	if err == nil && len(raw) > 0 {
		var saved []AlertRule
		if err := json.Unmarshal(raw, &saved); err != nil {
			fmt.Printf("warning: failed to parse %s: %v\n", st.rulesPath, err)
			return nil
		}
		st.rules = saved
		st.rules = mergeMissingBuiltinAlertRules(st.rules, alertDefaultRules())
		if len(st.rules) != len(saved) {
			return st.persistRulesLocked()
		}
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取告警规则文件失败: %w", err)
	}
	// 文件缺失或为空：种入默认规则。
	st.rules = alertDefaultRules()
	return st.persistRulesLocked()
}

// loadEvents 加载事件历史；文件缺失/为空/解析失败均视为空历史（不阻断启动）。
// 读文件失败时区分 os.ErrNotExist（文件确实不存在，静默空历史）与其他错误（打印告警，避免静默吞掉）。
func (st *AlertStore) loadEvents() {
	raw, err := os.ReadFile(st.historyPath)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("warning: failed to read %s: %v\n", st.historyPath, err)
		}
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved []AlertEvent
	if err := json.Unmarshal(raw, &saved); err != nil {
		fmt.Printf("warning: failed to parse %s: %v\n", st.historyPath, err)
		return
	}
	st.events = saved
}

// loadWebhooks 加载 Webhook 配置；文件缺失/为空/解析失败均视为空列表（不阻断启动）。
// 读文件失败时区分 os.ErrNotExist（静默空列表）与其他错误（打印告警）。
func (st *AlertStore) loadWebhooks() {
	raw, err := os.ReadFile(st.webhooksPath)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("warning: failed to read %s: %v\n", st.webhooksPath, err)
		}
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved []WebhookTarget
	if err := json.Unmarshal(raw, &saved); err != nil {
		fmt.Printf("warning: failed to parse %s: %v\n", st.webhooksPath, err)
		return
	}
	st.webhooks = saved
}

// persistRulesLocked 序列化当前规则并落盘。调用方必须已持有 st.mu 写锁。
func (st *AlertStore) persistRulesLocked() error {
	if st.persistRulesFn != nil {
		return st.persistRulesFn(st.rules)
	}
	if st.rulesPath == "" {
		return nil
	}
	data, err := json.MarshalIndent(st.rules, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化告警规则失败: %w", err)
	}
	return writeFileAtomic(st.rulesPath, data)
}

// persistEventsLocked 序列化当前事件历史并落盘。调用方必须已持有 st.mu 写锁。
func (st *AlertStore) persistEventsLocked() error {
	if st.persistEventsFn != nil {
		return st.persistEventsFn(st.events)
	}
	if st.historyPath == "" {
		return nil
	}
	data, err := json.MarshalIndent(st.events, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化告警事件历史失败: %w", err)
	}
	return writeFileAtomic(st.historyPath, data)
}

// persistWebhooksLocked 序列化当前 Webhook 配置并落盘。调用方必须已持有 st.mu 写锁。
func (st *AlertStore) persistWebhooksLocked() error {
	if st.persistWebhooksFn != nil {
		return st.persistWebhooksFn(st.webhooks)
	}
	if st.webhooksPath == "" {
		return nil
	}
	data, err := json.MarshalIndent(st.webhooks, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 Webhook 配置失败: %w", err)
	}
	return writeFileAtomic(st.webhooksPath, data)
}

// ---------------- 规则 ----------------

// ListRules 返回全部规则的副本。
func (st *AlertStore) ListRules() []AlertRule {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]AlertRule, len(st.rules))
	copy(out, st.rules)
	return out
}

// GetRule 按 ID 查找规则；返回副本。
func (st *AlertStore) GetRule(id string) (AlertRule, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	for _, r := range st.rules {
		if r.ID == id {
			return r, true
		}
	}
	return AlertRule{}, false
}

// alertValidateSeverity 校验严重级别是否为三个合法常量之一。
func alertValidateSeverity(sev string) error {
	switch sev {
	case SeverityInfo, SeverityWarning, SeverityCritical:
		return nil
	}
	return fmt.Errorf("非法的告警级别 %q（合法值: info/warning/critical）", sev)
}

// alertValidateAIFields 校验 AI 规则专属字段（仅对两类 AI 规则生效）：
//   - 错误率：threshold 有限且 >0、≤100；window ∈ 1m/5m/15m/30m/1h；
//   - 回归：window 与回归 API 一致（30m/1h/6h/24h/7d）；metric ∈ 可行动指标集或空；
//   - 两者：min_requests 正整数且有界；service_id 去空白后长度有界。
func alertValidateAIFields(rule AlertRule) error {
	const maxMinRequests = 1000000
	const maxServiceIDLen = 128
	if rule.MinRequests < 0 || rule.MinRequests > maxMinRequests {
		return fmt.Errorf("min_requests 须为 0–%d 的整数", maxMinRequests)
	}
	if len(rule.ServiceID) > maxServiceIDLen {
		return fmt.Errorf("service_id 过长（上限 %d 字符）", maxServiceIDLen)
	}
	switch rule.Type {
	case AlertTypeAIErrorRateHigh:
		if !(rule.Threshold > 0 && rule.Threshold <= 100) {
			return fmt.Errorf("错误率阈值须为 (0, 100] 的数值")
		}
		switch rule.Window {
		case "1m", "5m", "15m", "30m", "1h":
		default:
			return fmt.Errorf("错误率窗口仅支持 1m/5m/15m/30m/1h")
		}
	case AlertTypeAIRegression:
		switch rule.Window {
		case "30m", "1h", "6h", "24h", "7d":
		default:
			return fmt.Errorf("回归窗口仅支持 30m/1h/6h/24h/7d")
		}
		switch rule.Metric {
		case "", "ttft", "tpot", "throughput", "queue", "preemption", "cache_hit", "telemetry":
		default:
			return fmt.Errorf("回归指标仅支持 ttft/tpot/throughput/queue/preemption/cache_hit/telemetry 或留空")
		}
	}
	return nil
}

// UpsertRule 新增或更新一条规则：
//   - 校验必填：Name 非空、Type 必须为支持的 AlertType、Severity 必须为 info|warning|critical；
//   - AI 规则额外校验 window/min_requests/metric/service_id（见 alertValidateAIFields）；
//   - ID 为空时自动生成（ar_ 前缀 + 随机后缀）；
//   - ID 命中已有规则时整条替换（含 Enabled/Threshold 等全部字段）。
//
// 持久化失败时回滚内存到变更前状态。
func (st *AlertStore) UpsertRule(rule AlertRule) (AlertRule, error) {
	if rule.Name == "" {
		return AlertRule{}, fmt.Errorf("告警规则名称不能为空")
	}
	switch rule.Type {
	case AlertTypeNodeOffline, AlertTypeCPUHigh, AlertTypeMemHigh, AlertTypeTempHigh,
		AlertTypeRAIDDegraded, AlertTypeKernelAlert, AlertTypeDiskIOSaturation,
		AlertTypeSMARTBadSector, AlertTypeDiskTempHigh, AlertTypeKernelMCE, AlertTypeKernelPCIEAER,
		AlertTypeAIErrorRateHigh, AlertTypeAIRegression:
	default:
		return AlertRule{}, fmt.Errorf("非法的告警类型 %q", rule.Type)
	}
	if err := alertValidateSeverity(rule.Severity); err != nil {
		return AlertRule{}, err
	}
	rule.ServiceID = strings.TrimSpace(rule.ServiceID)
	if rule.Type == AlertTypeAIErrorRateHigh || rule.Type == AlertTypeAIRegression {
		if err := alertValidateAIFields(rule); err != nil {
			return AlertRule{}, err
		}
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertRule{}, ErrAlertStoreClosed
	}

	// 快照旧状态供持久化失败回滚（红线：落盘失败绝不留存新数据）。
	snapshot := make([]AlertRule, len(st.rules))
	copy(snapshot, st.rules)

	if rule.ID == "" {
		suffix, err := randomHex(6)
		if err != nil {
			return AlertRule{}, fmt.Errorf("分配规则 ID 失败: %w", err)
		}
		rule.ID = "ar_" + suffix
		st.rules = append(st.rules, rule)
	} else {
		idx := -1
		for i := range st.rules {
			if st.rules[i].ID == rule.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			st.rules = append(st.rules, rule)
		} else {
			st.rules[idx] = rule // 整条替换
		}
	}

	if err := st.persistRulesLocked(); err != nil {
		st.rules = snapshot
		return AlertRule{}, err
	}
	return rule, nil
}

// ---------------- 事件历史 ----------------

// cloneAlertEvent 返回事件深副本：ResolvedAtUnix/AckedAtUnix 是指针字段，
// 浅拷贝会让副本与内部状态共享同一指针，外部改动会污染内部快照，必须重新分配。
// AIServices/AIMetricTriggers 与内部状态共享底层数组/映射（与既有 AIServices
// 浅拷贝语义一致：调用方只读消费，触发/刷新路径整体替换而非原地修改）。
func cloneAlertEvent(e AlertEvent) AlertEvent {
	out := e
	if e.ResolvedAtUnix != nil {
		v := *e.ResolvedAtUnix
		out.ResolvedAtUnix = &v
	}
	if e.AckedAtUnix != nil {
		v := *e.AckedAtUnix
		out.AckedAtUnix = &v
	}
	return out
}

// cloneAlertEvents 返回事件列表深副本（用于持久化失败回滚快照与对外返回）。
func cloneAlertEvents(list []AlertEvent) []AlertEvent {
	if list == nil {
		return nil
	}
	out := make([]AlertEvent, len(list))
	for i, e := range list {
		out[i] = cloneAlertEvent(e)
	}
	return out
}

// TriggerEvent 触发一条告警事件（同 (RuleID, NodeID) 去重）：
//   - 若已存在相同 (RuleID, NodeID) 且状态为 firing/acked 的未决事件（视为同一活跃 breach），
//     不新建，仅刷新其 Detail/Title/Hostname/Severity 与 TriggeredAtUnix
//     （第二个返回值 false 表示去重；acked 事件保持 acked 状态不退回 firing）；
//   - 否则新建 firing 事件（第二个返回值 true）。
//
// 持久化时机：新增/去重刷新/超限裁剪均立即同步落盘。事件量级有 alertEventsMax
// （1000）上限，全量重写成本可接受，可靠性优先（旧版「未满上限延迟落盘」会在
// 进程异常退出时丢失新触发事件，已移除）。落盘失败时回滚内存到变更前状态。
func (st *AlertStore) TriggerEvent(rule AlertRule, nodeID, hostname, title, detail string, now int64) (AlertEvent, bool, error) {
	return st.triggerEvent(rule, nodeID, hostname, title, detail, nil, nil, nil, now)
}

// TriggerEventWithSilence 与 TriggerEvent 语义一致，额外支持把静默标记与命中窗口
// 信息随事件在同一次 store 操作中原子持久化（P1：事件与其 silenced/silence_id/
// silence_name 元数据不允许分两次落盘，否则持久化失败会留下「未静默的 firing 事件」
// 或触发多余投递）：
//   - silence 非 nil：新建事件直接携带静默标记与窗口信息；去重路径同样刷新标记；
//   - silence 为 nil：新建事件不带标记；去重路径保留既有标记（不清除，
//     标记清除由 UnsilenceEventIfFiring 在窗口过期补发路径完成）。
func (st *AlertStore) TriggerEventWithSilence(rule AlertRule, nodeID, hostname, title, detail string, silence *AlertSilenceWindow, now int64) (AlertEvent, bool, error) {
	return st.triggerEvent(rule, nodeID, hostname, title, detail, silence, nil, nil, now)
}

// TriggerEventWithSilenceAndServices 在 TriggerEventWithSilence 基础上携带受影响
// AI 服务身份列表（S1 AI 告警）：新建事件写入 AIServices，去重刷新路径在非空时
// 同步更新。多服务恢复证据与重启 rehydrate 依赖该列表。metricTriggers（R21-P1-01）
// 为全指标回归规则的受影响服务触发指标，随事件 AIMetricTriggers 同路径持久化。
func (st *AlertStore) TriggerEventWithSilenceAndServices(rule AlertRule, nodeID, hostname, title, detail string, silence *AlertSilenceWindow, services []string, metricTriggers map[string][]string, now int64) (AlertEvent, bool, error) {
	return st.triggerEvent(rule, nodeID, hostname, title, detail, silence, services, metricTriggers, now)
}

// triggerEvent 两个 Trigger 入口的共享实现，调用方持有 st.mu 写锁前进入。
func (st *AlertStore) triggerEvent(rule AlertRule, nodeID, hostname, title, detail string, silence *AlertSilenceWindow, services []string, metricTriggers map[string][]string, now int64) (AlertEvent, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertEvent{}, false, ErrAlertStoreClosed
	}

	snapshot := cloneAlertEvents(st.events)

	// 去重：同 (rule, node) 的 firing/acked 事件视为同一活跃告警。
	for i := range st.events {
		e := &st.events[i]
		if e.RuleID == rule.ID && e.NodeID == nodeID && (e.Status == AlertStatusFiring || e.Status == AlertStatusAcked) {
			e.Detail = detail
			e.Title = title
			e.Hostname = hostname
			e.Severity = rule.Severity
			e.RuleType = rule.Type
			e.TriggeredAtUnix = now
			// P1-01（R2）：调用方（评估器活跃刷新）传入跨刷新合并后的完整受影响
			// 身份集合（未恢复旧身份 + 新超阈身份）；store 直接整体替换（含清空：
			// 恢复路径增量移除后可能全部恢复）。R3-P1-01：同步写入身份格式版本，
			// 且仅在全部身份均为稳定 key 时标记当前版本（R5）：混合集合中仍有
			// 未解析遗留显示名时保持版本 0，再次重启 rehydrate 仍标记 affectedLegacy
			// 并继续重试解析尚未出现的身份，防止部分迁移被误判为已完成。
			e.AIServices = append([]string(nil), services...)
			if len(services) > 0 && aiAllStableIdentities(nodeID, services) {
				e.AIServicesVer = aiAIServicesIdentityVer
			} else {
				e.AIServicesVer = 0
			}
			// R21-P1-01：触发指标随受影响集合同步整体替换（与 AIServices 同口径）。
			if len(metricTriggers) > 0 {
				e.AIMetricTriggers = make(map[string][]string, len(metricTriggers))
				for k, ms := range metricTriggers {
					e.AIMetricTriggers[k] = append([]string(nil), ms...)
				}
			} else {
				e.AIMetricTriggers = nil
			}
			if silence != nil {
				e.Silenced = true
				e.SilenceID = silence.ID
				e.SilenceName = silence.Name
			}
			out := cloneAlertEvent(*e)
			if err := st.persistEventsLocked(); err != nil {
				st.events = snapshot
				return AlertEvent{}, false, err
			}
			return out, false, nil
		}
	}

	suffix, err := randomHex(6)
	if err != nil {
		return AlertEvent{}, false, fmt.Errorf("分配事件 ID 失败: %w", err)
	}
	ev := AlertEvent{
		ID:              "ae_" + suffix,
		RuleID:          rule.ID,
		RuleType:        rule.Type,
		NodeID:          nodeID,
		Hostname:        hostname,
		Severity:        rule.Severity,
		Title:           title,
		Detail:          detail,
		Status:          AlertStatusFiring,
		TriggeredAtUnix: now,
	}
	if len(services) > 0 {
		ev.AIServices = append([]string(nil), services...)
		// R3-P1-01（R5）：与去重刷新路径同口径，仅全部身份为稳定 key 时标记
		// 当前版本；混有遗留显示名时保持版本 0 待后续迁移。
		if aiAllStableIdentities(nodeID, services) {
			ev.AIServicesVer = aiAIServicesIdentityVer
		}
	}
	// R21-P1-01：全指标回归规则的触发指标身份随事件持久化。
	if len(metricTriggers) > 0 {
		ev.AIMetricTriggers = make(map[string][]string, len(metricTriggers))
		for k, ms := range metricTriggers {
			ev.AIMetricTriggers[k] = append([]string(nil), ms...)
		}
	}
	if silence != nil {
		ev.Silenced = true
		ev.SilenceID = silence.ID
		ev.SilenceName = silence.Name
	}
	st.events = append(st.events, ev)

	// 超限：裁剪优先保留 firing（删最旧 resolved/acked）。
	if len(st.events) > alertEventsMax {
		st.trimEventsLocked()
	}
	if err := st.persistEventsLocked(); err != nil {
		st.events = snapshot
		return AlertEvent{}, false, err
	}
	// 落盘成功：返回内部最新事件的副本（若因裁剪被删则返回空副本 + isNew=false，调用方可安全忽略）。
	for i := len(st.events) - 1; i >= 0; i-- {
		if st.events[i].ID == ev.ID {
			return cloneAlertEvent(st.events[i]), true, nil
		}
	}
	return AlertEvent{}, false, nil
}

// UnsilenceEventIfFiring 条件清除指定事件的静默标记（维护窗口过期补发路径专用）：
// 在 store 锁内复查事件当前状态，仅当仍为 firing 时清除标记并落盘（P1：防止
// ListEvents 与标记清除之间事件被并发 ack/resolve 后仍补发触发通知）。
//   - 事件存在且 firing：清除标记，返回清除后的事件副本与 true；
//   - 事件不存在或已 acked/resolved：返回零值事件与 false（幂等，不报错）；
//   - 落盘失败：回滚内存并返回错误（调用方收到错误时绝不广播/投递，
//     下一 tick 事件仍带标记且无生效窗口，会自动重试补发）。
func (st *AlertStore) UnsilenceEventIfFiring(id string) (AlertEvent, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertEvent{}, false, ErrAlertStoreClosed
	}

	snapshot := cloneAlertEvents(st.events)
	for i := range st.events {
		if st.events[i].ID != id {
			continue
		}
		if st.events[i].Status != AlertStatusFiring {
			return AlertEvent{}, false, nil
		}
		st.events[i].Silenced = false
		st.events[i].SilenceID = ""
		st.events[i].SilenceName = ""
		out := cloneAlertEvent(st.events[i])
		if err := st.persistEventsLocked(); err != nil {
			st.events = snapshot
			return AlertEvent{}, false, err
		}
		return out, true, nil
	}
	return AlertEvent{}, false, nil
}

// SetEventDeliveryState 写回事件的通知投递聚合状态（发件箱状态迁移时调用，仅内存态）。
// state 为空串时清除该事件的聚合状态。
func (st *AlertStore) SetEventDeliveryState(eventID, state string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deliveryStates == nil {
		st.deliveryStates = make(map[string]string)
	}
	if state == "" {
		delete(st.deliveryStates, eventID)
		return
	}
	st.deliveryStates[eventID] = state
}

// MarkEventSilenced 将指定 ID 事件的静默标记与命中窗口信息写入并落盘（维护窗口维护）。
// 事件不存在时返回明确错误。silenced=false 时同步清空 SilenceID/SilenceName。
func (st *AlertStore) MarkEventSilenced(id string, silenced bool, silenceID, silenceName string) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return ErrAlertStoreClosed
	}

	snapshot := cloneAlertEvents(st.events)
	found := false
	for i := range st.events {
		if st.events[i].ID == id {
			st.events[i].Silenced = silenced
			st.events[i].SilenceID = silenceID
			st.events[i].SilenceName = silenceName
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("告警事件 %s 不存在", id)
	}
	if err := st.persistEventsLocked(); err != nil {
		st.events = snapshot
		return err
	}
	return nil
}

// Close 置 closed 标记并将事件历史全量落盘；之后所有写操作返回 ErrAlertStoreClosed。
// 重复调用安全（幂等：仍会再落盘一次）。
func (st *AlertStore) Close() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	return st.persistEventsLocked()
}

// trimEventsLocked 保证事件数不超过 alertEventsMax（仅在插入导致超限时调用）：
// 裁剪策略 = 优先保留全部 firing 事件，先按 triggered_at_unix 从旧到新删除 resolved/acked；
// 若全量都是 firing（极端情况：持续告警永不恢复）非 firing 不够删，则只能再删最旧的 firing。
// 调用方必须已持有 st.mu 写锁。
func (st *AlertStore) trimEventsLocked() {
	if len(st.events) <= alertEventsMax {
		return
	}
	over := len(st.events) - alertEventsMax
	// 收集非 firing 事件按触发时间升序（旧事件在前），逐个删除直到回到上限。
	nonFiring := make([]int, 0, len(st.events))
	for i, e := range st.events {
		if e.Status != AlertStatusFiring {
			nonFiring = append(nonFiring, i)
		}
	}
	sort.Slice(nonFiring, func(a, b int) bool {
		return st.events[nonFiring[a]].TriggeredAtUnix < st.events[nonFiring[b]].TriggeredAtUnix
	})
	drop := make(map[int]bool, over)
	if len(nonFiring) >= over {
		for _, i := range nonFiring[:over] {
			drop[i] = true
		}
	} else {
		// 极端情况：非 firing 不够删——剩余配额再删最旧的 firing。
		for _, i := range nonFiring {
			drop[i] = true
		}
		firing := make([]int, 0, len(st.events))
		for i, e := range st.events {
			if e.Status == AlertStatusFiring {
				firing = append(firing, i)
			}
		}
		sort.Slice(firing, func(a, b int) bool {
			return st.events[firing[a]].TriggeredAtUnix < st.events[firing[b]].TriggeredAtUnix
		})
		for _, i := range firing[:over-len(nonFiring)] {
			drop[i] = true
		}
	}
	next := make([]AlertEvent, 0, alertEventsMax)
	for i, e := range st.events {
		if !drop[i] {
			next = append(next, e)
		}
	}
	st.events = next
}

// ResolveByRuleNode 将 (ruleID, nodeID) 匹配的 firing/acked 事件置为 resolved 并记录 resolved_at_unix。
// 无匹配未决事件时返回 nil（幂等语义：重复 resolve 不报错，调用方可安全重试）。
// 内部复用 resolveLocked；store 已关闭时返回 ErrAlertStoreClosed。
func (st *AlertStore) ResolveByRuleNode(ruleID, nodeID string) error {
	_, _, err := st.resolveLocked(ruleID, nodeID)
	return err
}

// ResolveRuleNodeEvent 解析关闭 (ruleID, nodeID) 匹配的 firing/acked 事件并返回被 resolve 的事件副本：
// 无匹配未决事件时返回零值事件、false、nil（幂等）；供 HTTP 层/评估器精确返回变更事件。
// store 已关闭时返回 ErrAlertStoreClosed。
func (st *AlertStore) ResolveRuleNodeEvent(ruleID, nodeID string) (AlertEvent, bool, error) {
	return st.resolveLocked(ruleID, nodeID)
}

// resolveLocked 两个 Resolve 入口的共享实现：匹配 firing/acked 未决事件，统一置 resolved。
// acked 事件保留已有的 AckedAtUnix（确认记录不丢失），同时补记 ResolvedAtUnix。
func (st *AlertStore) resolveLocked(ruleID, nodeID string) (AlertEvent, bool, error) {
	now := time.Now().Unix()
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertEvent{}, false, ErrAlertStoreClosed
	}

	snapshot := cloneAlertEvents(st.events)
	var out AlertEvent
	found := false
	for i := range st.events {
		e := &st.events[i]
		if e.RuleID == ruleID && e.NodeID == nodeID && (e.Status == AlertStatusFiring || e.Status == AlertStatusAcked) {
			e.Status = AlertStatusResolved
			t := now
			e.ResolvedAtUnix = &t
			out = cloneAlertEvent(*e)
			found = true
		}
	}
	if !found {
		return AlertEvent{}, false, nil
	}
	if err := st.persistEventsLocked(); err != nil {
		st.events = snapshot
		return AlertEvent{}, false, err
	}
	return out, true, nil
}

// AckEvent 将指定 ID 的 firing 事件置为 acked 并记录 acked_at_unix；
// 事件不存在或已非 firing 状态时返回明确错误。内部复用 ackLocked。
func (st *AlertStore) AckEvent(id string) error {
	_, err := st.ackLocked(id)
	return err
}

// AckAndGetEvent 确认并返回被 ack 的事件副本；事件不存在/已非 firing 返回明确错误；
// store 已关闭返回 ErrAlertStoreClosed。供 HTTP 层精确返回变更事件。
func (st *AlertStore) AckAndGetEvent(id string) (AlertEvent, error) {
	return st.ackLocked(id)
}

// ackLocked 两个 Ack 入口的共享实现。
func (st *AlertStore) ackLocked(id string) (AlertEvent, error) {
	now := time.Now().Unix()
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertEvent{}, ErrAlertStoreClosed
	}

	snapshot := cloneAlertEvents(st.events)
	for i := range st.events {
		e := &st.events[i]
		if e.ID == id {
			if e.Status != AlertStatusFiring {
				return AlertEvent{}, fmt.Errorf("事件 %s 当前状态为 %q，仅 firing 状态可确认", id, e.Status)
			}
			e.Status = AlertStatusAcked
			t := now
			e.AckedAtUnix = &t
			out := cloneAlertEvent(*e)
			if err := st.persistEventsLocked(); err != nil {
				st.events = snapshot
				return AlertEvent{}, err
			}
			return out, nil
		}
	}
	return AlertEvent{}, fmt.Errorf("告警事件 %s 不存在", id)
}

// ListEvents 返回事件列表副本：statusFilter 为空返回全部，否则按状态精确过滤；
// 结果按 triggered_at_unix 倒序（最新在前）。
// 第二返回值 firing_count 定义为「过滤结果中状态为 firing 的事件数」
// （statusFilter 为空即全部 firing 数；指定其他状态过滤时 firing_count 为 0）。
func (st *AlertStore) ListEvents(statusFilter string) ([]AlertEvent, int) {
	st.mu.RLock()
	defer st.mu.RUnlock()

	var out []AlertEvent
	firingCount := 0
	for _, e := range st.events {
		if statusFilter != "" && e.Status != statusFilter {
			continue
		}
		if e.Status == AlertStatusFiring {
			firingCount++
		}
		out = append(out, cloneAlertEvent(e))
	}
	// 触发时间倒序（稳定排序：同刻事件保持内部追加顺序）。
	sort.SliceStable(out, func(i, j int) bool { return out[i].TriggeredAtUnix > out[j].TriggeredAtUnix })
	// 填充发件箱派生的投递聚合状态（派生内存态，不影响事件历史持久化）。
	for i := range out {
		out[i].DeliveryState = st.deliveryStates[out[i].ID]
	}
	return out, firingCount
}

// DeleteNodeEvents 删除 nodeID 的全部事件（节点级联删除场景），返回删除数量；
// store 已关闭时返回 0 且事件不变（调用方可通过日志/监控感知，绝不静默删内存不落盘）。
func (st *AlertStore) DeleteNodeEvents(nodeID string) int {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return 0
	}
	snapshot := cloneAlertEvents(st.events)
	next := make([]AlertEvent, 0, len(st.events))
	deleted := 0
	for _, e := range st.events {
		if e.NodeID == nodeID {
			deleted++
			continue
		}
		next = append(next, e)
	}
	if err := st.persistEventsLocked(); err != nil {
		st.events = snapshot
		return 0
	}
	st.events = next
	return deleted
}

// ---------------- Webhook 目标 ----------------

// ListWebhooksInternal 返回含完整密文字段的 Webhook 副本。
// 安全红线：仅供 Master 内部告警投递器使用，严禁被 HTTP 层直接序列化返回。
func (st *AlertStore) ListWebhooksInternal() []WebhookTarget {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return cloneWebhookList(st.webhooks)
}

// GetWebhookInternal 按 ID 查找 Webhook 的完整配置（含密文）。
// 安全红线：仅供 Master 内部投递器使用，严禁被 HTTP 层直接序列化返回。
func (st *AlertStore) GetWebhookInternal(id string) (WebhookTarget, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	for _, t := range st.webhooks {
		if t.ID == id {
			return cloneWebhook(t), true
		}
	}
	return WebhookTarget{}, false
}

// ListWebhookViews 返回脱敏视图列表（只含 HasSecret/HasSigningSecret，绝不含明文 secret）。
func (st *AlertStore) ListWebhookViews() []WebhookTargetView {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]WebhookTargetView, 0, len(st.webhooks))
	for _, t := range st.webhooks {
		out = append(out, alertWebhookToView(t))
	}
	return out
}

// GetWebhookView 按 ID 返回脱敏视图。
func (st *AlertStore) GetWebhookView(id string) (WebhookTargetView, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	for _, t := range st.webhooks {
		if t.ID == id {
			return alertWebhookToView(t), true
		}
	}
	return WebhookTargetView{}, false
}

// alertWebhookToView 构造脱敏视图：只保留 HasSecret/HasSigningSecret 布尔标记，
// 绝不携带明文 Secret/SigningSecret（红线：HTTP 层只允许序列化本视图）。
func alertWebhookToView(t WebhookTarget) WebhookTargetView {
	return WebhookTargetView{
		ID:               t.ID,
		Name:             t.Name,
		Kind:             t.Kind,
		URL:              t.URL,
		Email:            t.Email,
		Enabled:          t.Enabled,
		Events:           cloneStringSlice(t.Events),
		HasSecret:        t.Secret != "",
		HasSigningSecret: t.SigningSecret != "",
	}
}

// cloneWebhook 返回 Webhook 深副本（Events 切片必须重新分配，避免外部改动内部状态）。
func cloneWebhook(t WebhookTarget) WebhookTarget {
	out := t
	out.Events = cloneStringSlice(t.Events)
	return out
}

// cloneWebhookList 返回 Webhook 列表深副本。
func cloneWebhookList(list []WebhookTarget) []WebhookTarget {
	if list == nil {
		return nil
	}
	out := make([]WebhookTarget, len(list))
	for i, t := range list {
		out[i] = cloneWebhook(t)
	}
	return out
}

// cloneStringSlice 返回字符串切片深副本。
func cloneStringSlice(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

// UpsertWebhook 新增或更新 Webhook 配置，返回脱敏视图：
//   - 校验：Name 非空，按渠道类型校验 URL 或收件地址；
//   - ID 为空时自动生成（wh_ 前缀 + 随机后缀）；
//   - 更新已有记录时 Secret/SigningSecret 为空串则保留原密文（留空不覆盖，防误清凭据）。
//
// 持久化失败时回滚内存到变更前状态。
func (st *AlertStore) UpsertWebhook(target WebhookTarget) (WebhookTargetView, error) {
	switch target.Kind {
	case WebhookKindGeneric, WebhookKindFeishu, WebhookKindDingtalk, WebhookKindSlack, WebhookKindWeCom:
		if !alertURLIsHTTP(target.URL) {
			return WebhookTargetView{}, fmt.Errorf("Webhook URL 必须为 http/https 地址") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
		}
		target.Email = ""
	case WebhookKindEmail:
		if !validAlertMailbox(target.Email) {
			return WebhookTargetView{}, fmt.Errorf("请输入一个有效的收件邮箱地址")
		}
		target.URL, target.Secret, target.SigningSecret = "", "", ""
	default:
		return WebhookTargetView{}, fmt.Errorf("非法的 Webhook 类型 %q", target.Kind)
	}
	if target.Name == "" {
		return WebhookTargetView{}, fmt.Errorf("Webhook 名称不能为空") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return WebhookTargetView{}, ErrAlertStoreClosed
	}

	// 快照旧状态供持久化失败回滚（红线：落盘失败绝不留存新数据）。
	snapshot := cloneWebhookList(st.webhooks)

	if target.ID == "" {
		suffix, err := randomHex(6)
		if err != nil {
			return WebhookTargetView{}, fmt.Errorf("分配 Webhook ID 失败: %w", err)
		}
		target.ID = "wh_" + suffix
		st.webhooks = append(st.webhooks, target)
	} else {
		idx := -1
		for i := range st.webhooks {
			if st.webhooks[i].ID == target.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			st.webhooks = append(st.webhooks, target)
		} else {
			// 留空不覆盖：Secret/SigningSecret 为空串时保留已存密文。
			prev := st.webhooks[idx]
			if target.Kind != WebhookKindEmail && target.Secret == "" {
				target.Secret = prev.Secret
			}
			if target.Kind != WebhookKindEmail && target.SigningSecret == "" {
				target.SigningSecret = prev.SigningSecret
			}
			st.webhooks[idx] = target
		}
	}

	if err := st.persistWebhooksLocked(); err != nil {
		st.webhooks = snapshot
		return WebhookTargetView{}, err
	}
	view := alertWebhookToView(target)
	return view, nil
}

// alertURLIsHTTP 校验 URL 为 http/https 前缀（简单前缀校验即可，
// 投递器在真正发起请求时还应拒绝非 http(s) scheme 与内网地址由上层策略负责）。
func alertURLIsHTTP(u string) bool {
	const http = "http://"
	const https = "https://"
	return len(u) >= len(http) && u[:len(http)] == http ||
		len(u) >= len(https) && u[:len(https)] == https
}

// DeleteWebhook 删除指定 ID 的 Webhook 配置；ID 不存在时返回明确错误。
func (st *AlertStore) DeleteWebhook(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return ErrAlertStoreClosed
	}

	snapshot := cloneWebhookList(st.webhooks)
	idx := -1
	for i := range st.webhooks {
		if st.webhooks[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("Webhook %s 不存在", id) //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	next := make([]WebhookTarget, 0, len(st.webhooks)-1)
	for i, t := range st.webhooks {
		if i != idx {
			next = append(next, t)
		}
	}
	st.webhooks = next
	if err := st.persistWebhooksLocked(); err != nil {
		st.webhooks = snapshot
		return err
	}
	return nil
}
