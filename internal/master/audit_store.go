package master

// 审计日志（Audit Log）Master 端持久化存储：1:1 复刻 AlertStore 的持久化范式
// （RWMutex + closed 标记 + 临时文件原子 rename 落盘 0600（atomic_file.go 的 writeFileAtomic）+ dataDir 为空纯内存）。
//
// 与 AlertStore 的关键语义差异——落盘失败「不回滚内存」：
//   - AlertStore：告警是业务状态，红线「落盘失败绝不留存新数据」，写盘失败必须回滚内存快照；
//   - AuditStore：审计是附加观测数据（丢盘不丢业务）。Record 落盘失败时事件仍保留在内存中
//     （供当次会话查询），通过 logger 打错误日志并返回 error，但调用方（HTTP 层）
//     绝不因审计写盘失败让业务操作失败。
//
// 安全红线：写入前的 Detail 必须经 SanitizeAuditDetail 脱敏（键名黑名单命中即置 <redacted>）；
// 任何 HTTP 读路径直接返回 Query 结果（存的是已脱敏数据，无明文凭据泄露面）。
//
// net_firewall_status action 只读不记审计（契约冻结，见 audit_types.go 文件头）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// auditEventsMax 审计事件上限：append 后统一裁剪，超限从最旧（追加序前端）删除。
const auditEventsMax = 2000

// ErrAuditStoreClosed 表示 AuditStore 已 Close：此后任何写操作均返回此错误。
var ErrAuditStoreClosed = errors.New("audit store 已关闭")

// auditDefaultLogger 包级默认日志输出（未 SetLogger 时使用）；单测可替换。
var auditDefaultLogger = log.Default()

// AuditStore 管理审计事件历史的内存状态与持久化。
type AuditStore struct {
	mu sync.RWMutex

	closed bool // Close() 后置 true；之后所有写操作拒绝并返回 ErrAuditStoreClosed

	eventsPath       string       // dataDir 为空时为空串（纯内存模式）
	events           []AuditEvent // 按追加序存储；查询时按时间倒序
	persistEventsFn  func([]AuditEvent) error
	eventsLoadFailed bool // 加载时 audit_log.json 读取失败或备份失败；置 true 后写入拒绝覆盖目标文件
	// persistedIDs 是已成功落盘的事件 ID 集合（P1-16）：内存中存在但尚未持久化
	// 的事件（落盘失败后保留）绝不因 ID 重复而被当作已交付确认。
	persistedIDs map[string]struct{}

	logger *log.Logger // 写盘失败等 best-effort 错误的日志输出；nil 时用包级默认
}

// newAuditStore 构造 AuditStore；dataDir 非空时确保目录存在（0700）并加载 audit_log.json，
// 文件缺失/为空视为空数据，解析失败仅告警不阻断启动。
//
// 包级 var（与 openSQLDB 同款注入缝）：单测可替换以注入持久化阻塞/失败钩子
// （R7-C 本地回迁 mid-flight 取消测试）。
var newAuditStore = func(dataDir string) (*AuditStore, error) {
	st := &AuditStore{logger: auditDefaultLogger}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("创建审计数据目录失败: %w", err)
		}
		st.eventsPath = filepath.Join(dataDir, "audit_log.json")
		st.loadEvents()
	}
	return st, nil
}

// SetLogger 替换 best-effort 错误日志输出点（单测断言日志被调用用；传 nil 恢复默认）。
func (st *AuditStore) SetLogger(l *log.Logger) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if l == nil {
		l = auditDefaultLogger
	}
	st.logger = l
}

// auditLog 读锁下取当前 logger（调用方须已持锁）。
func (st *AuditStore) auditLog() *log.Logger {
	if st.logger != nil {
		return st.logger
	}
	return auditDefaultLogger
}

// loadEvents 加载事件历史；文件缺失视为空历史（不阻断启动），其他读失败仅告警。
// 读取失败置 eventsLoadFailed=true；JSON 解析失败尽力把原始字节保存为
// <path>.corrupt.<unix>，保存失败同样置 eventsLoadFailed=true，保证原始字节
// 不会被后续写入静默丢失。
func (st *AuditStore) loadEvents() {
	raw, err := os.ReadFile(st.eventsPath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		// 目录占位：无字节可保存，写入方会因 rename 到已有目录自然失败，
		// 不置 eventsLoadFailed；真实读失败（权限/IO）才置位以拒绝覆盖。
		st.auditLog().Printf("warning: failed to read %s: %v", st.eventsPath, err)
		if fi, serr := os.Stat(st.eventsPath); serr == nil && fi.IsDir() {
			return
		}
		st.eventsLoadFailed = true
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved []AuditEvent
	if err := json.Unmarshal(raw, &saved); err != nil {
		st.preserveCorruptFile(st.eventsPath, raw)
		st.auditLog().Printf("warning: failed to parse %s: %v", st.eventsPath, err)
		return
	}
	st.events = saved
	for i := range st.events {
		st.markPersistedIDLocked(st.events[i].ID)
	}
}

// markPersistedIDLocked 标记单个事件 ID 已持久化（调用方持有写锁）。
// P1-16/R5-P2-02：持久化标记按事件增量维护并与保留裁剪同步（裁剪时删除被
// 裁事件的 ID），绝不全量重扫、绝不无界增长。
func (st *AuditStore) markPersistedIDLocked(id string) {
	if st.persistedIDs == nil {
		st.persistedIDs = make(map[string]struct{})
	}
	st.persistedIDs[id] = struct{}{}
}

// preserveCorruptFile 尽力把损坏文件的原始字节保存为 <path>.corrupt.<unix>。
// 保存失败置 eventsLoadFailed=true，让写入方拒绝覆盖目标文件。
func (st *AuditStore) preserveCorruptFile(path string, raw []byte) {
	corruptPath := fmt.Sprintf("%s.corrupt.%d", path, time.Now().Unix())
	if err := os.WriteFile(corruptPath, raw, 0o600); err != nil {
		st.eventsLoadFailed = true
	}
}

// persistEventsLocked 序列化当前事件并原子落盘（临时文件 + rename，0600）。
// 调用方必须已持有 st.mu 写锁。
// 若加载时 audit_log.json 读取失败或备份失败（eventsLoadFailed），拒绝覆盖
// 目标文件，避免静默销毁审计历史。
func (st *AuditStore) persistEventsLocked() error {
	if st.persistEventsFn != nil {
		return st.persistEventsFn(st.events)
	}
	if st.eventsPath == "" {
		return nil
	}
	if st.eventsLoadFailed {
		// P1-16：审计历史无法安全加载时拒绝写入并返回错误——内存追加绝不
		// 产生虚假的持久化确认（FinalAudited 标记随之下游失效）。
		return fmt.Errorf("审计历史加载失败，拒绝覆盖 %s", st.eventsPath)
	}
	data, err := json.MarshalIndent(st.events, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化审计事件失败: %w", err)
	}
	return writeFileAtomic(st.eventsPath, data)
}

// Record 记录一条审计事件：
// WARNING: 落盘失败时返回的 error 调用方必须忽略（best-effort），绝不因此中断业务。
//   - 补 ID（"au_" + randomHex(6)）；TimestampUnix 为 0 时取当前时间；
//   - 携带已存在 ID 的事件视为重复写入，幂等返回 nil（P1-13/P1-16 去重）；
//   - 校验 Category/Status 合法，非法返回 error（不写入）；
//   - 写入后统一裁剪（超 auditEventsMax 从最旧删）；
//   - best-effort 落盘：写盘失败时事件仍保留在内存（与 AlertStore 回滚语义的差异见文件头），
//     打日志报错并返回 error，调用方绝不因它失败。
func (st *AuditStore) Record(ev AuditEvent) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return ErrAuditStoreClosed
	}
	if !auditValidCategory(ev.Category) {
		return fmt.Errorf("非法的审计分类 %q", ev.Category)
	}
	if !auditValidStatus(ev.Status) {
		return fmt.Errorf("非法的审计状态 %q（合法值: success/failed）", ev.Status)
	}

	// 深拷贝入参：外部后续改动 Detail map 不得污染内部状态（红线）。
	out := cloneAuditEvent(ev)
	if out.ID == "" {
		suffix, err := randomHex(6)
		if err != nil {
			return fmt.Errorf("分配审计事件 ID 失败: %w", err)
		}
		out.ID = "au_" + suffix
	}
	if out.TimestampUnix == 0 {
		out.TimestampUnix = time.Now().Unix()
	}

	// P1-13/P1-16：按 ID 去重——携带确定性 ID 的重试/重启对账重复写入幂等，
	// 绝不重复追加同一事件。P1-16：仅已持久化的事件才算重复确认；内存中但
	// 尚未落盘的事件（前次写盘失败保留）必须重试真实持久化，写盘成功后才
	// 确认交付（绝不对未提交事件返回虚假成功）。
	for i := range st.events {
		if st.events[i].ID == out.ID {
			if _, ok := st.persistedIDs[out.ID]; ok {
				return nil
			}
			if err := st.persistEventsLocked(); err != nil {
				st.auditLog().Printf("error: 审计事件 %s 重试落盘失败（仍未持久化）: %v", out.ID, err)
				return err
			}
			st.markPersistedIDLocked(out.ID)
			return nil
		}
	}

	st.events = append(st.events, out)
	// 超限统一裁剪：从追加序最旧开始删，保证最新事件永远在。
	// R5-P2-02：被裁剪事件的持久化 ID 同步删除（索引与保留集合同步，绝不无界增长）。
	if len(st.events) > auditEventsMax {
		removed := st.events[:len(st.events)-auditEventsMax]
		st.events = st.events[len(st.events)-auditEventsMax:]
		for _, e := range removed {
			delete(st.persistedIDs, e.ID)
		}
	}

	if err := st.persistEventsLocked(); err != nil {
		// best-effort：内存保留（不回滚），日志报错，返回 error 但调用方不应失败。
		st.auditLog().Printf("error: 审计事件落盘失败（已保留在内存，不影响业务）: %v", err)
		return err
	}
	st.markPersistedIDLocked(out.ID)
	return nil
}

// Query 按多维过滤查询审计事件：
//   - category/node_id/status/actor/credential_id 精确匹配；since_ts/until_ts 限定时间范围；
//     q 对 Summary、Target、Action 及 Detail 的键与值做大小写不敏感子串匹配；
//   - 结果按 TimestampUnix 倒序（最新在前，同刻稳定保持追加序）；
//   - total 为过滤后总数（分页前）；limit 默认 100，clamp 1..500；offset >= 0，
//     超出总数返回空 events 但 total 正确。
func (st *AuditStore) Query(f AuditQueryFilter) AuditListResponse {
	st.mu.RLock()
	defer st.mu.RUnlock()

	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	q := strings.ToLower(f.Q)

	var filtered []AuditEvent
	for _, e := range st.events {
		if f.Category != "" && string(e.Category) != f.Category {
			continue
		}
		if f.NodeID != "" && e.NodeID != f.NodeID {
			continue
		}
		if f.Status != "" && string(e.Status) != f.Status {
			continue
		}
		if f.Actor != "" && e.Actor != f.Actor {
			continue
		}
		if f.CredentialID != "" && e.CredentialID != f.CredentialID {
			continue
		}
		if f.SinceTS > 0 && e.TimestampUnix < f.SinceTS {
			continue
		}
		if f.UntilTS > 0 && e.TimestampUnix > f.UntilTS {
			continue
		}
		if q != "" && !auditEventMatches(e, q) {
			continue
		}
		filtered = append(filtered, cloneAuditEvent(e))
	}

	// 倒序 + 稳定排序：同刻事件保持追加序（内部按时间升序追加）。
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].TimestampUnix > filtered[j].TimestampUnix
	})

	total := len(filtered)
	if offset >= total {
		return AuditListResponse{Events: []AuditEvent{}, Total: total}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return AuditListResponse{Events: filtered[offset:end], Total: total}
}

// auditEventMatches 判断事件是否命中小写化的 q：Summary/Target/Action/Detail 键与值。
func auditEventMatches(e AuditEvent, lowerQ string) bool {
	if strings.Contains(strings.ToLower(e.Actor), lowerQ) || strings.Contains(strings.ToLower(e.Summary), lowerQ) ||
		strings.Contains(strings.ToLower(e.Target), lowerQ) ||
		strings.Contains(strings.ToLower(e.Action), lowerQ) {
		return true
	}
	for k, v := range e.Detail {
		if strings.Contains(strings.ToLower(k), lowerQ) || strings.Contains(strings.ToLower(v), lowerQ) {
			return true
		}
	}
	return false
}

// Close 置 closed 标记并落盘一次；之后所有写操作返回 ErrAuditStoreClosed。
// 重复调用安全（幂等：仍会再落盘一次）。
func (st *AuditStore) Close() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	if err := st.persistEventsLocked(); err != nil {
		return err
	}
	for i := range st.events {
		st.markPersistedIDLocked(st.events[i].ID)
	}
	return nil
}

// ---------------- 脱敏与深拷贝 ----------------

// auditRedactedKeys 敏感键名黑名单（key 小写后子串匹配）。
var auditRedactedKeys = []string{
	"password", "secret", "signing_secret", "api_key", "apikey",
	"token", "community", "credential", "private_key", "unit_content",
}

const auditRedactedPlaceholder = "<redacted>"

// sanitizeAuditValue 键名小写后命中黑名单子串即返回 "<redacted>"。
// 注意 signing_secret/api_key/private_key 已被更宽的 secret/api_key/private 子串覆盖，
// 黑名单按契约原样保留全部条目以便审计代码可读性（匹配语义为子串包含）。
func sanitizeAuditValue(key, value string) string {
	k := strings.ToLower(key)
	for _, bad := range auditRedactedKeys {
		if strings.Contains(k, bad) {
			return auditRedactedPlaceholder
		}
	}
	return value
}

// SanitizeAuditDetail 返回 Detail map 的脱敏副本（供同包接线在 Record 前调用）：
// 命中黑名单的键值替换为 <redacted>，键名保留原样（仅用于匹配）。
func SanitizeAuditDetail(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = sanitizeAuditValue(k, v)
	}
	return out
}

// cloneAuditEvent 返回事件深副本：Detail 是 map，浅拷贝会让副本与内部状态共享
// 同一底层 map，外部改动会污染内部快照，必须重新分配（红线）。
func cloneAuditEvent(e AuditEvent) AuditEvent {
	out := e
	if e.Detail != nil {
		out.Detail = make(map[string]string, len(e.Detail))
		for k, v := range e.Detail {
			out.Detail[k] = v
		}
	}
	return out
}
