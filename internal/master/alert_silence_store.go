package master

// alert_silence_store.go — 维护窗口（静默）的持久化存储。
//
// 持久化模式与 AlertStore（alerts_store.go）一致：
//   - 落盘文件 alerts_silences.json（0600，写盘走 atomic_file.go 的 writeFileAtomic）；
//   - 全部读写由 AlertSilenceStore.mu（RWMutex）互斥保护；写路径持锁落盘、
//     落盘失败回滚内存快照；
//   - DataDir 为空时纯内存运行（单测友好），不落盘。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrAlertSilenceStoreClosed 表示 AlertSilenceStore 已 Close：此后任何写操作均返回此错误。
var ErrAlertSilenceStoreClosed = errors.New("alert silence store 已关闭")

// AlertSilenceStore 管理维护窗口/静默记录的持久化与内存状态。
type AlertSilenceStore struct {
	mu sync.RWMutex

	closed bool // Close() 后置 true；之后所有写操作拒绝并返回 ErrAlertSilenceStoreClosed

	path      string // DataDir 为空时为空串（纯内存模式）
	silences  []AlertSilenceWindow
	persistFn func([]AlertSilenceWindow) error
	nowFn     func() int64
}

// newAlertSilenceStore 构造 AlertSilenceStore；dataDir 非空时确保目录存在（0700）
// 并加载持久化文件，文件缺失/为空/解析失败均视为空列表（不阻断启动）。
func newAlertSilenceStore(dataDir string) (*AlertSilenceStore, error) {
	st := &AlertSilenceStore{nowFn: func() int64 { return time.Now().Unix() }}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("创建静默数据目录失败: %w", err)
		}
		st.path = filepath.Join(dataDir, "alerts_silences.json")
		st.load()
	}
	return st, nil
}

// load 加载持久化文件；失败仅打印告警不阻断启动（与 AlertStore.loadWebhooks 语义一致）。
func (st *AlertSilenceStore) load() {
	raw, err := os.ReadFile(st.path)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Printf("warning: failed to read %s: %v\n", st.path, err)
		}
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved []AlertSilenceWindow
	if err := json.Unmarshal(raw, &saved); err != nil {
		fmt.Printf("warning: failed to parse %s: %v\n", st.path, err)
		return
	}
	st.silences = saved
}

// persistLocked 序列化当前静默列表并落盘。调用方必须已持有 st.mu 写锁。
func (st *AlertSilenceStore) persistLocked() error {
	if st.persistFn != nil {
		return st.persistFn(st.silences)
	}
	if st.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(st.silences, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化静默窗口失败: %w", err)
	}
	return writeFileAtomic(st.path, data)
}

// cloneAlertSilenceList 返回静默列表深副本。
func cloneAlertSilenceList(list []AlertSilenceWindow) []AlertSilenceWindow {
	if list == nil {
		return nil
	}
	out := make([]AlertSilenceWindow, len(list))
	for i, s := range list {
		out[i] = s
		out[i].NodeIDs = cloneStringSlice(s.NodeIDs)
		out[i].Groups = cloneStringSlice(s.Groups)
		out[i].RuleTypes = cloneStringSlice(s.RuleTypes)
	}
	return out
}

// ListSilences 返回全部静默记录的副本。
func (st *AlertSilenceStore) ListSilences() []AlertSilenceWindow {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return cloneAlertSilenceList(st.silences)
}

// GetSilence 按 ID 查找静默记录副本；不存在返回 false。
func (st *AlertSilenceStore) GetSilence(id string) (AlertSilenceWindow, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	for _, s := range st.silences {
		if s.ID == id {
			return s, true
		}
	}
	return AlertSilenceWindow{}, false
}

// AddSilence 新增一条静默记录：归一化 + 校验必填项与时间边界；
// ID 为空时自动生成（sil_ 前缀 + 随机后缀），显式传入的 ID 已存在时报错。
// CreatedAtUnix 为 0 时记为当前时间。持久化失败时回滚内存到变更前状态。
func (st *AlertSilenceStore) AddSilence(w AlertSilenceWindow) (AlertSilenceWindow, error) {
	w = normalizeAlertSilence(w)
	if err := validateAlertSilence(w); err != nil {
		return AlertSilenceWindow{}, err
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return AlertSilenceWindow{}, ErrAlertSilenceStoreClosed
	}

	snapshot := cloneAlertSilenceList(st.silences)

	if w.ID == "" {
		suffix, err := randomHex(6)
		if err != nil {
			return AlertSilenceWindow{}, fmt.Errorf("分配静默窗口 ID 失败: %w", err)
		}
		w.ID = "sil_" + suffix
	} else {
		for _, s := range st.silences {
			if s.ID == w.ID {
				return AlertSilenceWindow{}, fmt.Errorf("静默窗口 %s 已存在", w.ID)
			}
		}
	}
	if w.CreatedAtUnix == 0 {
		w.CreatedAtUnix = st.nowFn()
	}
	st.silences = append(st.silences, w)

	if err := st.persistLocked(); err != nil {
		st.silences = snapshot
		return AlertSilenceWindow{}, err
	}
	return w, nil
}

// DeleteSilence 删除指定 ID 的静默记录；ID 不存在时返回明确错误。
func (st *AlertSilenceStore) DeleteSilence(id string) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.closed {
		return ErrAlertSilenceStoreClosed
	}

	snapshot := cloneAlertSilenceList(st.silences)
	idx := -1
	for i := range st.silences {
		if st.silences[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("静默窗口 %s 不存在", id)
	}
	next := make([]AlertSilenceWindow, 0, len(st.silences)-1)
	next = append(next, st.silences[:idx]...)
	next = append(next, st.silences[idx+1:]...)
	st.silences = next
	if err := st.persistLocked(); err != nil {
		st.silences = snapshot
		return err
	}
	return nil
}

// ActiveFor 返回在 now 时刻处于生效状态且命中助手（节点/分组/规则类型 AND 匹配）的全部静默记录副本。
// 周期窗口（recur="weekly"）按 occurrence 展开判定：任一 occurrence 覆盖 now 即生效。
func (st *AlertSilenceStore) ActiveFor(nodeID, group, ruleType string, now int64) []AlertSilenceWindow {
	st.mu.RLock()
	defer st.mu.RUnlock()
	var out []AlertSilenceWindow
	for _, s := range st.silences {
		if alertSilenceActiveAt(s, now) && alertSilenceMatches(s, nodeID, group, ruleType) {
			out = append(out, s)
		}
	}
	return out
}

// Close 置 closed 标记并将静默列表全量落盘；之后所有写操作返回 ErrAlertSilenceStoreClosed。
// 重复调用安全（幂等：仍会再落盘一次）。
func (st *AlertSilenceStore) Close() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	return st.persistLocked()
}
