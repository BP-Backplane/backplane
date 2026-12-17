package master

// Web 服务目标配置（protocol.WebSvcTargetConfig）的 Master 端持久化与脱敏视图。
//
// 持久化模式与 bmc_credentials.json / ai_endpoints 保持一致（写盘统一走 atomic_file.go 的 writeFileAtomic）：
//   - 落盘文件 webservices_targets.json（0600），临时文件写后原子 rename；
//   - 全部读写由 webservicesMu 互斥保护；
//   - DataDir 为空时纯内存运行（单测友好），不落盘。
//
// 安全红线：任何读响应（WebSvcTargetView）与日志都严禁包含明文 Password 或 APIKey。
// 前端约定「留空 = 不覆盖已存凭据」，因此更新时 Password/APIKey 为空串必须保留旧值。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// webservicesTargetStore 管理各节点的 Web 服务目标配置及其凭据（凭据只写不回显）。
type webservicesTargetStore struct {
	mu               sync.Mutex
	filePath         string // DataDir 为空时为空串（纯内存模式）
	targets          map[string][]protocol.WebSvcTargetConfig
	persistTargetsFn func(map[string][]protocol.WebSvcTargetConfig) error
	loadFailed       bool // 加载时 webservices_targets.json 读取失败或备份失败；置 true 后写入拒绝覆盖目标文件
}

func newWebservicesTargetStore(dataDir string) *webservicesTargetStore {
	st := &webservicesTargetStore{targets: make(map[string][]protocol.WebSvcTargetConfig)}
	if dataDir != "" {
		st.filePath = filepath.Join(dataDir, "webservices_targets.json")
		st.load()
	}
	return st
}

// load 从磁盘加载已持久化的目标配置；文件缺失视为空列表，其他读失败仅告警不阻断启动。
// 读取失败置 loadFailed=true；JSON 解析失败尽力把原始字节保存为
// <path>.corrupt.<unix>，保存失败同样置 loadFailed=true，保证原始字节不会被
// 后续写入静默丢失。
func (st *webservicesTargetStore) load() {
	raw, err := os.ReadFile(st.filePath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		st.loadFailed = true
		fmt.Printf("warning: failed to read %s: %v\n", st.filePath, err)
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved map[string][]protocol.WebSvcTargetConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		st.preserveCorruptFile(st.filePath, raw)
		fmt.Printf("warning: failed to parse %s: %v\n", st.filePath, err)
		return
	}
	if saved != nil {
		st.targets = saved
	}
}

// preserveCorruptFile 尽力把损坏文件的原始字节保存为 <path>.corrupt.<unix>。
// 保存失败置 loadFailed=true，让写入方拒绝覆盖目标文件。
func (st *webservicesTargetStore) preserveCorruptFile(path string, raw []byte) {
	corruptPath := fmt.Sprintf("%s.corrupt.%d", path, time.Now().Unix())
	if err := os.WriteFile(corruptPath, raw, 0o600); err != nil {
		st.loadFailed = true
	}
}

// listByNode 返回 nodeID 下全部目标配置的副本（含真实凭据，仅供 Master 内部下发使用）。
func (st *webservicesTargetStore) listByNode(nodeID string) []protocol.WebSvcTargetConfig {
	st.mu.Lock()
	defer st.mu.Unlock()
	src := st.targets[nodeID]
	out := make([]protocol.WebSvcTargetConfig, len(src))
	copy(out, src)
	return out
}

// enabledByNode 返回 nodeID 下已启用（Enabled=true）的目标配置副本。
func (st *webservicesTargetStore) enabledByNode(nodeID string) []protocol.WebSvcTargetConfig {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []protocol.WebSvcTargetConfig
	for _, t := range st.targets[nodeID] {
		if t.Enabled {
			out = append(out, t)
		}
	}
	return out
}

// hasTarget 判断 nodeID 下是否已存在指定 targetID。
func (st *webservicesTargetStore) hasTarget(nodeID, targetID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, t := range st.targets[nodeID] {
		if t.ID == targetID {
			return true
		}
	}
	return false
}

// upsert 新增或更新一条目标配置（调用方须先完成 Kind/Name 等校验）：
//   - 请求未带 ID 时生成稳定唯一 ID（wst_ 前缀 + 随机后缀）；
//   - 更新已有 ID 时 Password/APIKey 为空串则保留已存值（留空不覆盖语义，与前端一致）。
func (st *webservicesTargetStore) upsert(nodeID string, cfg protocol.WebSvcTargetConfig) (protocol.WebSvcTargetConfig, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	// 快照旧状态供持久化失败回滚（红线：落盘失败绝不留存新数据）。
	snapshotList := cloneTargetList(st.targets[nodeID])
	hadNode := len(st.targets[nodeID]) > 0

	cfg.NodeID = nodeID
	existingList := st.targets[nodeID]

	idx := -1
	if cfg.ID != "" {
		for i := range existingList {
			if existingList[i].ID == cfg.ID {
				idx = i
				break
			}
		}
	}
	if cfg.ID == "" || idx < 0 {
		suffix, err := randomHex(6)
		if err != nil {
			return protocol.WebSvcTargetConfig{}, fmt.Errorf("分配目标 ID 失败: %w", err)
		}
		cfg.ID = "wst_" + suffix
		st.targets[nodeID] = append(existingList, cfg)
	} else {
		prev := existingList[idx]
		if cfg.Password == "" {
			cfg.Password = prev.Password
		}
		if cfg.APIKey == "" {
			cfg.APIKey = prev.APIKey
		}
		existingList[idx] = cfg
	}

	// 持锁落盘：persistLocked 失败则回滚内存到变更前状态。
	if err := st.persistLocked(); err != nil {
		if hadNode || len(snapshotList) > 0 {
			st.targets[nodeID] = snapshotList
		} else {
			delete(st.targets, nodeID)
		}
		return protocol.WebSvcTargetConfig{}, err
	}
	return cfg, nil
}

// deleteTarget 删除 nodeID 下指定 targetID；返回是否命中。
func (st *webservicesTargetStore) deleteTarget(nodeID, targetID string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	list := st.targets[nodeID]
	idx := -1
	for i := range list {
		if list[i].ID == targetID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	// 快照旧状态供持久化失败回滚（红线：落盘失败绝不丢失已存数据）。
	snapshotList := cloneTargetList(list)
	next := make([]protocol.WebSvcTargetConfig, 0, len(list)-1)
	for i, t := range list {
		if i != idx {
			next = append(next, t)
		}
	}
	if len(next) == 0 {
		delete(st.targets, nodeID)
	} else {
		st.targets[nodeID] = next
	}
	if err := st.persistLocked(); err != nil {
		st.targets[nodeID] = snapshotList
		return false, err
	}
	return true, nil
}

// deleteNode 删除 nodeID 的全部目标配置（节点删除级联清理场景）；
// 节点无目标也返回 nil（幂等）。锁内快照 → 删键 → persistLocked 失败回滚，与 deleteTarget 风格一致。
func (st *webservicesTargetStore) deleteNode(nodeID string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	list, had := st.targets[nodeID]
	if !had {
		return false, nil
	}
	// 快照旧状态供持久化失败回滚（红线：落盘失败绝不丢失已存数据）。
	snapshotList := cloneTargetList(list)
	delete(st.targets, nodeID)
	if err := st.persistLocked(); err != nil {
		st.targets[nodeID] = snapshotList
		return false, err
	}
	return true, nil
}

// persistLocked 将当前全部目标配置落盘：调用方必须已持有 st.mu（序列化依赖锁内读取 targets）。
// 序列化在锁内完成，写盘 IO 仍在锁内执行以保证「先落盘成功、内存变更才对外可见」的原子语义。
// 若加载时 webservices_targets.json 读取失败或备份失败（loadFailed），拒绝覆盖
// 目标文件，避免静默销毁配置。
func (st *webservicesTargetStore) persistLocked() error {
	if st.persistTargetsFn != nil {
		return st.persistTargetsFn(st.targets)
	}
	if st.filePath == "" {
		return nil
	}
	if st.loadFailed {
		return nil
	}
	data, err := json.MarshalIndent(st.targets, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 Web 服务目标配置失败: %w", err)
	}
	// 保留原 0750 MkdirAll 语义：目录已存在时不生效，首次创建时按 0750 而非
	// writeFileAtomic 内兜底的 0700（运行中目录总是先于本函数存在，行为不变）。
	if err := os.MkdirAll(filepath.Dir(st.filePath), 0o750); err != nil {
		return err
	}
	return writeFileAtomic(st.filePath, data)
}

// cloneTargetList 返回目标列表的深副本（用于持久化失败时的内存回滚快照）。
func cloneTargetList(list []protocol.WebSvcTargetConfig) []protocol.WebSvcTargetConfig {
	if list == nil {
		return nil
	}
	out := make([]protocol.WebSvcTargetConfig, len(list))
	copy(out, list)
	return out
}

// webSvcTargetToView 构造脱敏读视图：严禁携带明文 Password；
// APIKey 置空（WebSvcTargetView 中 api_key 同为 write-only 语义，永不回显）。
//
// HasPassword: cfg.Password != "" || cfg.APIKey != "" —— 判定为真不仅覆盖配置了 Password 的目标，
// 也兼容仅配置了 APIKey 的目标（前端据此显示「已配置凭据」，避免只配 APIKey 时前端误显示未配置）。
// APIKey 在本 View 中恒置空脱敏，永不回显。
func webSvcTargetToView(cfg protocol.WebSvcTargetConfig) protocol.WebSvcTargetView {
	return protocol.WebSvcTargetView{
		ID:          cfg.ID,
		NodeID:      cfg.NodeID,
		Kind:        cfg.Kind,
		Name:        cfg.Name,
		StatusURL:   cfg.StatusURL,
		SocketPath:  cfg.SocketPath,
		Host:        cfg.Host,
		Port:        cfg.Port,
		Username:    cfg.Username,
		HasPassword: cfg.Password != "" || cfg.APIKey != "",
		Enabled:     cfg.Enabled,
		APIKey:      "", // 永远置空：APIKey 与 Password 同为只写字段，绝不回显
	}
}

// findTarget 在 nodeID 下按 ID 查找目标配置副本。
func (st *webservicesTargetStore) findTarget(nodeID, targetID string) (protocol.WebSvcTargetConfig, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, t := range st.targets[nodeID] {
		if t.ID == targetID {
			return t, true
		}
	}
	return protocol.WebSvcTargetConfig{}, false
}
