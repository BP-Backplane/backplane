package master

// writeFileAtomic 的覆盖性单测（正常写入 / 空数据清空 / 0600 权限 / 失败不留残留）。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// makeReadOnlyDir 造一个只读目录并在测试结束恢复可写后清理（否则 RemoveAll 失败）。
// 注意：只读权限注入对 root 无效（root 可写只读目录），仅用于非 root 敏感的辅助场景；
// 需要 uid 无关的确定性失败注入请用「目标路径是已存在目录」手法（见
// TestWriteFileAtomicFailureKeepsOriginalAndNoResidue 与 webservices_store_internal_test）。
func makeReadOnlyDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("Chmod 只读失败: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
	})
	return dir
}

func TestWriteFileAtomicNormalWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "target.json")
	data := []byte(`{"hello":"world"}`)

	if err := writeFileAtomic(path, data); err != nil {
		t.Fatalf("writeFileAtomic 失败: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("内容不符: %q != %q", got, data)
	}
	// 目录不存在时自动创建（含父目录）。
	path2 := filepath.Join(dir, "sub", "dir", "target.json")
	if err := writeFileAtomic(path2, data); err != nil {
		t.Fatalf("自动建目录写入失败: %v", err)
	}
	if _, err := os.Stat(path2); err != nil {
		t.Errorf("自动建目录文件不存在: %v", err)
	}
}

func TestWriteFileAtomicEmptyDataClearsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "target.json")
	if err := writeFileAtomic(path, []byte("old content")); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	// 空数据必须照常写入（清空文件语义，与 FileStore.writeBytesAtomic 的跳过语义相反）。
	if err := writeFileAtomic(path, nil); err != nil {
		t.Fatalf("空数据写入失败: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空数据应清空文件，实际残留 %q", got)
	}
}

func TestWriteFileAtomicPerm0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 无 POSIX 权限位")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "target.json")
	if err := writeFileAtomic(path, []byte("x")); err != nil {
		t.Fatalf("writeFileAtomic 失败: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("文件权限 = %o, 期望 0600", perm)
	}
}

func TestWriteFileAtomicOverwriteExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "target.json")
	if err := writeFileAtomic(path, []byte("first")); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	if err := writeFileAtomic(path, []byte("second-longer")); err != nil {
		t.Fatalf("覆盖写入失败: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "second-longer" {
		t.Errorf("覆盖写入内容不符: %q", got)
	}
}

func TestWriteFileAtomicFailureKeepsOriginalAndNoResidue(t *testing.T) {
	// uid 无关的确定性失败注入：目标路径本身是一个已存在目录。
	// MkdirAll(dir)=nil（已存在）→ CreateTemp 成功 → Chmod/Close 成功 →
	// rename(file → 已有目录) 必然失败（ENOTDIR/EISDIR），且与运行身份无关。
	// 失败路径不触碰目标内容，仅验证报错且不留残留临时文件。
	base := t.TempDir()
	blocker := filepath.Join(base, "target.json")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatalf("预置同名目录失败: %v", err)
	}

	if err := writeFileAtomic(blocker, []byte("new data")); err == nil {
		t.Fatal("目标为已有目录时期望 writeFileAtomic 报错，实际成功")
	}

	// 同名目录内容不被破坏（仍为空目录）。
	entries, err := os.ReadDir(blocker)
	if err != nil {
		t.Fatalf("ReadDir 失败: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("目标目录被写入残留: %d 项", len(entries))
	}
	// 父目录无残留 .tmp。
	parent, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("ReadDir 父目录失败: %v", err)
	}
	for _, e := range parent {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("发现残留临时文件: %s", e.Name())
		}
	}
}
