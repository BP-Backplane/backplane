package master

// Web 服务目标配置（protocol.WebSvcTargetConfig）的 Master 端持久化与脱敏视图。
//
// 持久化模式与 bmc_credentials.json / ai_endpoints 保持一致：
//   - 落盘文件 webservices_targets.json（0600），os.CreateTemp 写临时文件后原子 rename；
//   - 全部读写由 webservicesMu 互斥保护；
//   - DataDir 为空时纯内存运行（单测友好），不落盘。
//
// 安全红线：任何读响应（WebSvcTargetView）与日志都严禁包含明文 Password 或 APIKey。
// 前端约定「留空 = 不覆盖已存凭据」，因此更新时 Password/APIKey 为空串必须保留旧值。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// webservicesTargetStore 管理各节点的 Web 服务目标配置及其凭据（凭据只写不回显）。
type webservicesTargetStore struct {
	mu      sync.Mutex
	filePath string // DataDir 为空时为空串（纯内存模式）
	targets map[string][]protocol.WebSvcTargetConfig
}

func newWebservicesTargetStore(dataDir string) *webservicesTargetStore {
	st := &webservicesTargetStore{targets: make(map[string][]protocol.WebSvcTargetConfig)}
	if dataDir != "" {
		st.filePath = filepath.Join(dataDir, "webservices_targets.json")
		st.load()
	}
	return st
}

// load 从磁盘加载已持久化的目标配置；文件缺失/为空视为空列表，解析失败仅告警不阻断启动。
func (st *webservicesTargetStore) load() {
	raw, err := os.ReadFile(st.filePath)
	if err != nil {
		return
	}
	if len(raw) == 0 {
		return
	}
	var saved map[string][]protocol.WebSvcTargetConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		fmt.Printf("warning: failed to parse %s: %v\n", st.filePath, err)
		return
	}
	if saved != nil {
		st.targets = saved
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
			st.mu.Unlock()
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

	st.mu.Unlock()
	if err := st.persist(); err != nil {
		return protocol.WebSvcTargetConfig{}, err
	}
	return cfg, nil
}

// deleteTarget 删除 nodeID 下指定 targetID；返回是否命中。
func (st *webservicesTargetStore) deleteTarget(nodeID, targetID string) (bool, error) {
	st.mu.Lock()
	list := st.targets[nodeID]
	idx := -1
	for i := range list {
		if list[i].ID == targetID {
			idx = i
			break
		}
	}
	if idx < 0 {
		st.mu.Unlock()
		return false, nil
	}
	next := append(list[:idx:idx], list[idx+1:]...)
	if len(next) == 0 {
		delete(st.targets, nodeID)
	} else {
		st.targets[nodeID] = next
	}
	st.mu.Unlock()
	return true, st.persist()
}

// persist 将当前全部目标配置以 0600 临时文件 + 原子 rename 落盘。
func (st *webservicesTargetStore) persist() error {
	if st.filePath == "" {
		return nil
	}
	st.mu.Lock()
	data, err := json.MarshalIndent(st.targets, "", "  ")
	st.mu.Unlock()
	if err != nil {
		return fmt.Errorf("序列化 Web 服务目标配置失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(st.filePath), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(st.filePath), ".webservices_targets-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // rename 成功后 Remove 返回 ErrNotExist，安全忽略
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, st.filePath)
}

// webSvcTargetToView 构造脱敏读视图：严禁携带明文 Password；
// APIKey 置空（WebSvcTargetView 中 api_key 同为 write-only 语义，永不回显）。
func webSvcTargetToView(cfg protocol.WebSvcTargetConfig) protocol.WebSvcTargetView {
	return protocol.WebSvcTargetView{
		ID:         cfg.ID,
		NodeID:     cfg.NodeID,
		Kind:        cfg.Kind,
		Name:        cfg.Name,
		StatusURL:   cfg.StatusURL,
		SocketPath:  cfg.SocketPath,
		Host:        cfg.Host,
		Port:        cfg.Port,
		Username:    cfg.Username,
		HasPassword: cfg.Password != "" || cfg.APIKey != "",
		Enabled:     cfg.Enabled,
		APIKey:     "", // 永远置空：APIKey 与 Password 同为只写字段，绝不回显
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