package protocol

// package_check.go — S3 任务中心：Agent 只读可升级包检查契约（pkg_check_updates）。
//
// 语义冻结：
//   - 只读：绝不安装、绝不改仓库、绝不自动刷新元数据、绝不回退 pkg_update；
//   - 各包管理器使用固定白名单命令（见 internal/agent/pkg_check.go）；
//   - 老 Agent 不识别动作时由 Master 记 per-node unsupported，不中断其他目标。

// ActionPkgCheckUpdates 是只读可升级包检查的 Agent 动作名。
const ActionPkgCheckUpdates = "pkg_check_updates"

// PackageUpdateItem 是一个待升级包的摘要（名称 + 已装/可用版本）。
type PackageUpdateItem struct {
	Name    string `json:"name"`
	Version string `json:"installed_version,omitempty"`
	New     string `json:"new_version,omitempty"`
	Arch    string `json:"arch,omitempty"`
}

// PackageUpdateCheck 是单次只读升级检查的结构化结果。
// CacheAgeSec 仅在包管理器暴露缓存年龄时携带（指针：0 与缺失语义不同）。
//
// 截断语义（P1-15）：Truncated 与 ListTruncated 表达两种不同条件——
//   - Truncated：命令输出溢出被截断，AvailableCount 仅是下界（计数不完整）；
//   - ListTruncated：Packages 列表被裁剪到上限，AvailableCount 是精确计数。
type PackageUpdateCheck struct {
	Manager           string              `json:"manager"`
	Supported         bool                `json:"supported"`
	CheckedAtUnix     int64               `json:"checked_at_unix"`
	AvailableCount    int                 `json:"available_count"`
	Packages          []PackageUpdateItem `json:"packages,omitempty"`
	CacheAgeSec       *int64              `json:"cache_age_sec,omitempty"`
	Truncated         bool                `json:"truncated,omitempty"`
	ListTruncated     bool                `json:"list_truncated,omitempty"`
	UnavailableReason string              `json:"unavailable_reason,omitempty"`
}
