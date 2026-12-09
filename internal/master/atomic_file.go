package master

// 包级共享的原子落盘工具：AlertStore / AuditStore / webservicesTargetStore 三处
// 持久化此前各自维护（或复制）一份「临时文件 + rename」写盘实现，现收口为单一
// writeFileAtomic，行为与旧实现完全一致（外部契约不变）。

import (
	"os"
	"path/filepath"
)

// writeFileAtomic 将 data 原子写入 path：
//   - 自动 MkdirAll 父目录（0700）。调用方（newAlertStore / newAuditStore 等）
//     通常已在构造时按自身语义建好目录；此处仅为兜底，0700 与 alerts/audit 的
//     目录权限语义一致，webservices 侧原 0750 语义见 persistLocked 注释——实际
//     运行中目录总是先于本函数存在，MkdirAll 对已存在目录不生效、不改权限。
//   - 在目标同目录 os.CreateTemp 写临时文件 → Write(data) → Chmod(0o600) → Close
//     → os.Rename 原子覆盖目标（同目录 rename 保证跨文件系统不会发生）。
//   - 出错时清理临时文件（defer os.Remove；rename 成功后 Remove 返回
//     ErrNotExist，安全忽略）。
//
// 语义注意（红线）：len(data)==0 也照常写入——调用方依赖本函数实现「清空文件」
// 语义。这与 FileStore.writeBytesAtomic 不同（后者空数据静默跳过、不触碰目标文件），
// 需要「跳过空写入」的场景请继续用 writeBytesAtomic，勿混用。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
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
	return os.Rename(tmpName, path)
}
