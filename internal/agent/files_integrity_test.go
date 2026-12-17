package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ---------- P1-03：中断的未知大小上传不得覆盖已有文件 ----------

// runUploadStreamWithSteps 在 net.Pipe 上驱动一次上传流：握手后按 steps 依次动作，
// 返回 Agent 的最终响应帧（可能为 FrameError）。
func runUploadStreamWithSteps(t *testing.T, dest string, size int64, ctx context.Context, steps ...func(*testing.T, net.Conn)) *protocol.Frame {
	t.Helper()
	c := &Client{}
	agentConn, clientConn := net.Pipe()
	reqFrame, err := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       dest,
		Size:       size,
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStream(ctx, agentConn, reqFrame)
	}()

	readyFrame, rErr := protocol.ReadFrame(clientConn)
	if rErr != nil {
		_ = clientConn.Close()
		<-agentDone
		return nil
	}
	if readyFrame.Type == protocol.FrameError {
		// Agent 在握手（ready 帧）之前就拒绝了请求。
		_ = clientConn.Close()
		<-agentDone
		return readyFrame
	}
	for _, step := range steps {
		step(t, clientConn)
	}
	frame, fErr := protocol.ReadFrame(clientConn)
	if fErr != nil {
		// 连接在响应帧送达前已关闭：按失败处理，交由调用方校验落盘状态。
		frame = nil
	}
	_ = clientConn.Close()
	<-agentDone
	return frame
}

func writeFullChunk(t *testing.T, conn net.Conn, data []byte) {
	t.Helper()
	if err := protocol.WriteStreamChunk(conn, data); err != nil {
		t.Fatalf("WriteStreamChunk: %v", err)
	}
}

func TestUploadInterruptedMatrixPreservesOriginal(t *testing.T) {
	original := bytes.Repeat([]byte("ORIGINAL-DATA-"), 400)
	chunkA := bytes.Repeat([]byte("A"), 300)

	interrupts := map[string]func(*testing.T, net.Conn){
		// 首块之前断开：读不到任何 chunk 头。
		"before-first-chunk": func(t *testing.T, c net.Conn) { _ = c.Close() },
		// 块之间断开：收到 1 个完整 chunk 后无哨兵。
		"between-chunks": func(t *testing.T, c net.Conn) {
			writeFullChunk(t, c, chunkA)
			_ = c.Close()
		},
		// chunk 内部断开：头声明 4096 字节，body 只到一半。
		"inside-chunk": func(t *testing.T, c net.Conn) {
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], 4096)
			if _, err := c.Write(hdr[:]); err != nil {
				t.Fatalf("write hdr: %v", err)
			}
			if _, err := c.Write(bytes.Repeat([]byte("B"), 2048)); err != nil {
				t.Fatalf("write body: %v", err)
			}
			_ = c.Close()
		},
	}

	for _, size := range []int64{-1, 0, 5000} {
		for name, interrupt := range interrupts {
			t.Run(filepath.Base(name)+"/size="+itoa(size), func(t *testing.T) {
				dir := t.TempDir()
				target := filepath.Join(dir, "keepme.bin")
				if err := os.WriteFile(target, original, 0o644); err != nil {
					t.Fatalf("write original: %v", err)
				}
				frame := runUploadStreamWithSteps(t, target, size, context.Background(), interrupt)
				if frame != nil && frame.Type != protocol.FrameError {
					t.Fatalf("expected FrameError for incomplete transfer (size=%d), got %+v", size, frame)
				}
				got, err := os.ReadFile(target)
				if err != nil {
					t.Fatalf("read target: %v", err)
				}
				if !bytes.Equal(got, original) {
					t.Fatalf("original modified after incomplete upload: got %d bytes", len(got))
				}
				assertNoTmpFiles(t, dir)
			})
		}
	}
}

func itoa(v int64) string {
	if v < 0 {
		return "-" + itoa(-v)
	}
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func TestUploadCancelledContextNotCommitted(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "cancelled.bin")
	original := bytes.Repeat([]byte("KEEP"), 1000)
	if err := os.WriteFile(target, original, 0o644); err != nil {
		t.Fatalf("write original: %v", err)
	}
	payload := bytes.Repeat([]byte("NEW"), 2000)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 提交前已取消

	frame := runUploadStreamWithSteps(t, target, int64(len(payload)), ctx,
		func(t *testing.T, c net.Conn) {
			writeFullChunk(t, c, payload)
			if err := protocol.WriteStreamChunk(c, nil); err != nil {
				t.Fatalf("sentinel: %v", err)
			}
		},
	)
	if frame.Type != protocol.FrameError {
		t.Fatalf("expected FrameError for cancelled upload, got %+v", frame)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("cancelled upload committed: got %d bytes", len(got))
	}
	assertNoTmpFiles(t, dir)
}

// 显式哨兵 + 未知大小（-1）：正常完成，内容精确。
func TestUploadUnknownSizeWithSentinelSucceeds(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "unknown.bin")
	payload := bytes.Repeat([]byte("U"), protocol.StreamChunkSize+777)

	frame := runUploadStreamWithSteps(t, target, -1, context.Background(),
		func(t *testing.T, c net.Conn) {
			for off := 0; off < len(payload); off += protocol.StreamChunkSize {
				end := min(off+protocol.StreamChunkSize, len(payload))
				writeFullChunk(t, c, payload[off:end])
			}
			if err := protocol.WriteStreamChunk(c, nil); err != nil {
				t.Fatalf("sentinel: %v", err)
			}
		},
	)
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected success ack, got %+v", frame)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("content mismatch: got %d bytes err=%v", len(got), err)
	}
	assertNoTmpFiles(t, dir)
}

// ---------- P1-05：原子替换保留权限/属主，拒绝符号链接与特殊文件 ----------

func TestUploadPreservesModeAndOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode/ownership semantics")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "perm.bin")
	original := []byte("OLD")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatalf("write original: %v", err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	if err := os.Chown(target, uid, gid); err != nil {
		t.Fatalf("chown original: %v", err)
	}

	payload := bytes.Repeat([]byte("NEW"), 500)
	frame := runUploadStreamWithSteps(t, target, int64(len(payload)), context.Background(),
		func(t *testing.T, c net.Conn) {
			writeFullChunk(t, c, payload)
			_ = protocol.WriteStreamChunk(c, nil)
		},
	)
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected success ack, got %+v", frame)
	}
	fi, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat target: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode not preserved: %v", fi.Mode().Perm())
	}
	gotUID, gotGID, ok := statUIDGID(fi)
	if ok && (gotUID != uid || gotGID != gid) {
		t.Fatalf("ownership not preserved: got %d:%d want %d:%d", gotUID, gotGID, uid, gid)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, payload) {
		t.Fatalf("content mismatch")
	}
}

func TestUploadRejectsSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "real.bin")
	link := filepath.Join(dir, "link.bin")
	if err := os.WriteFile(real, []byte("SECRET"), 0o644); err != nil {
		t.Fatalf("write real: %v", err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	payload := bytes.Repeat([]byte("X"), 100)
	frame := runUploadStreamWithSteps(t, link, int64(len(payload)), context.Background(),
		func(t *testing.T, c net.Conn) {
			writeFullChunk(t, c, payload)
			_ = protocol.WriteStreamChunk(c, nil)
		},
	)
	if frame.Type != protocol.FrameError {
		t.Fatalf("expected FrameError for symlink target, got %+v", frame)
	}
	li, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat link: %v", err)
	}
	if li.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink was replaced by regular file")
	}
	if lt, _ := os.Readlink(link); lt != real {
		t.Fatalf("link target changed: %q", lt)
	}
	got, _ := os.ReadFile(real)
	if !bytes.Equal(got, []byte("SECRET")) {
		t.Fatalf("symlink target content clobbered: %q", got)
	}
	assertNoTmpFiles(t, dir)
}

func TestUploadRejectsFifoTarget(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("mkfifo")
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.fifo")
	if err := makeFifo(fifo, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	frame := runUploadStreamWithSteps(t, fifo, -1, context.Background(),
		func(t *testing.T, c net.Conn) { _ = c.Close() },
	)
	if frame.Type != protocol.FrameError {
		t.Fatalf("expected FrameError for fifo target, got %+v", frame)
	}
	li, err := os.Lstat(fifo)
	if err != nil {
		t.Fatalf("lstat fifo: %v", err)
	}
	if li.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("fifo replaced: %v", li.Mode())
	}
}

func TestFSWriteAtomicPreservesModeAndValidatesContent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode semantics")
	}
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "editor.txt")
	if err := os.WriteFile(target, []byte("OLD-CONTENT"), 0o640); err != nil {
		t.Fatalf("write original: %v", err)
	}

	// content 缺失 / 非字符串：拒绝，原文件不动。
	missResp := handleFSWrite(ctx, protocol.CommandRequest{
		Action: "fs_write",
		Params: map[string]any{"path": target},
	}, nil)
	if missResp.OK {
		t.Fatal("expected error for missing content")
	}
	numResp := handleFSWrite(ctx, protocol.CommandRequest{
		Action: "fs_write",
		Params: map[string]any{"path": target, "content": 42},
	}, nil)
	if numResp.OK {
		t.Fatal("expected error for non-string content")
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, []byte("OLD-CONTENT")) {
		t.Fatalf("original clobbered by rejected write: %q", got)
	}

	// 正常写入：原子替换 + 权限保留。
	wrResp := handleFSWrite(ctx, protocol.CommandRequest{
		Action: "fs_write",
		Params: map[string]any{"path": target, "content": "NEW-CONTENT"},
	}, nil)
	if !wrResp.OK {
		t.Fatalf("fs_write failed: %s", wrResp.Error)
	}
	fi, err := os.Lstat(target)
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode not preserved: %v err=%v", fi, err)
	}
	got, _ = os.ReadFile(target)
	if !bytes.Equal(got, []byte("NEW-CONTENT")) {
		t.Fatalf("content mismatch: %q", got)
	}
	assertNoTmpFiles(t, dir)
}

// ---------- P1-06：根删除拒绝 / 排他创建 / 容器 root 受限 ----------

func TestFSDeleteRejectsFilesystemRoots(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 根拒绝用纯路径校验（isFilesystemRoot），不触碰真实根路径。
	if !isFilesystemRoot(protocol.TargetHost, "/", "/") {
		t.Fatal("expected / root to be a filesystem root")
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if isFilesystemRoot(protocol.TargetHost, sub, sub) {
		t.Fatalf("expected %s not to be a filesystem root", sub)
	}
	// 容器 rootfs 根同样是文件系统根。
	if !isFilesystemRoot(protocol.TargetDocker, "/", "/") {
		t.Fatal("expected container / root to be a filesystem root")
	}

	if runtime.GOOS == "windows" {
		for _, p := range []string{`C:\`, `D:\`, `\`, `C:`, `\\server\share`} {
			if !isFilesystemRoot(protocol.TargetHost, p, p) {
				t.Fatalf("expected volume root %s to be rejected", p)
			}
		}
	}

	// 普通路径不受影响，执行真实删除。
	okResp := handleFSDelete(ctx, protocol.CommandRequest{
		Action: "fs_delete",
		Params: map[string]any{"path": sub},
	}, nil)
	if !okResp.OK {
		t.Fatalf("normal delete failed: %s", okResp.Error)
	}
}

func TestIsWindowsVolumeRoot(t *testing.T) {
	for _, p := range []string{`C:\`, `c:`, `D:`, `\\?\C:\`, `\\.\D:\`, `Z:\`} {
		if !isWindowsVolumeRoot(p) {
			t.Fatalf("expected volume root: %q", p)
		}
	}
	for _, p := range []string{`C:\Users`, `C:\Users\x`, `\\?\C:\Users`} {
		if isWindowsVolumeRoot(p) {
			t.Fatalf("expected non-root: %q", p)
		}
	}
}

func TestFSCreateExclusiveSingleWriter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "exclusive.txt")

	var wg sync.WaitGroup
	results := make([]protocol.CommandResponse, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = handleFSCreate(ctx, protocol.CommandRequest{
				Action: "fs_create",
				Params: map[string]any{"path": target, "content": "winner"},
			}, nil)
		}(i)
	}
	wg.Wait()

	okCount := 0
	for _, r := range results {
		if r.OK {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly one exclusive-create winner, got %d: %+v", okCount, results)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "winner" {
		t.Fatalf("winner content mismatch: %q err=%v", got, err)
	}

	// 已存在时再次创建：报「已存在」错误。
	again := handleFSCreate(ctx, protocol.CommandRequest{
		Action: "fs_create",
		Params: map[string]any{"path": target},
	}, nil)
	if again.OK {
		t.Fatal("expected already-exists error")
	}
}

// TestFSRootSymlinkConfinement 验证容器式 os.Root 描述符受限：
// 绝对符号链接逃逸与根外路径一律被拒绝，根内相对符号链接正常解析。
func TestFSRootSymlinkConfinement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("os.Root confinement test")
	}
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("HOST-SECRET"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	// 绝对符号链接指向根外。
	if err := os.Symlink(outside, filepath.Join(dir, "esc")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// 根内相对符号链接。
	if err := os.WriteFile(filepath.Join(dir, "inner.txt"), []byte("INNER"), 0o644); err != nil {
		t.Fatalf("write inner: %v", err)
	}
	if err := os.Symlink("inner.txt", filepath.Join(dir, "rel")); err != nil {
		t.Fatalf("symlink rel: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()
	fr := &fsRoot{root: root, base: dir}

	// 根内相对符号链接：可读。
	relFile, err := fr.OpenFile("rel", os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open rel: %v", err)
	}
	relData, rErr := io.ReadAll(relFile)
	_ = relFile.Close()
	if rErr != nil || string(relData) != "INNER" {
		t.Fatalf("relative symlink read failed: %q err=%v", relData, rErr)
	}
	// 绝对符号链接逃逸：拒绝。
	if _, err := fr.Stat("esc/secret.txt"); err == nil {
		t.Fatal("expected escape via absolute symlink to be rejected")
	}
	if _, err := fr.Lstat("esc/secret.txt"); err == nil {
		t.Fatal("expected escape lstat to be rejected")
	}
	// 根外直接路径：拒绝。
	if _, err := fr.Stat("../outside/secret.txt"); err == nil {
		t.Fatal("expected .. escape to be rejected")
	}
}

// TestFSRootContainerRenameRemoveAll 验证容器式 renameat 与递归删除：
// 跨子目录 rename、移入已存在目录、递归 RemoveAll。
func TestFSRootContainerRenameRemoveAll(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("renameat2")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dst", "inner"), 0o755); err != nil {
		t.Fatalf("mkdir dst: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()
	fr := &fsRoot{root: root, base: dir}

	// 跨子目录 rename：src/a.txt -> dst/inner/a.txt
	if err := fr.Rename("src/a.txt", "dst/inner/a.txt"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dst", "inner", "a.txt")); err != nil {
		t.Fatalf("renamed file missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "src", "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("source still exists: %v", err)
	}

	// 递归 RemoveAll
	if err := fr.RemoveAll("dst"); err != nil {
		t.Fatalf("removeall: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "dst")); !os.IsNotExist(err) {
		t.Fatalf("dst still exists: %v", err)
	}
}

// TestFSContainerRootWriteContainer 验证容器式 os.Root 受限根内的普通写入与覆盖：
// 写入随机文件、覆盖、再覆盖，内容精确，无临时文件残留。
func TestFSContainerRootWriteContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("os.Root container test")
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()
	fr := &fsRoot{root: root, base: dir}

	// 普通写入。
	if err := replaceFileAtomic(fr, "data/a.txt", []byte("FIRST")); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "data", "a.txt"))
	if err != nil || string(got) != "FIRST" {
		t.Fatalf("a.txt content mismatch: %q err=%v", got, err)
	}

	// 覆盖。
	if err := replaceFileAtomic(fr, "data/a.txt", []byte("SECOND")); err != nil {
		t.Fatalf("overwrite a.txt: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "data", "a.txt"))
	if string(got) != "SECOND" {
		t.Fatalf("overwrite mismatch: %q", got)
	}

	// 新建子目录文件。
	if err := replaceFileAtomic(fr, "data/sub/b.txt", []byte("NESTED")); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "data", "sub", "b.txt"))
	if string(got) != "NESTED" {
		t.Fatalf("b.txt mismatch: %q", got)
	}
	assertNoTmpFiles(t, dir)
}

// TestFSContainerRootUploadStreamContainer 验证容器式受限根内的流式上传（新建 + 覆盖）。
func TestFSContainerRootUploadStreamContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("os.Root container stream test")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "up.bin")

	payload := bytes.Repeat([]byte("C"), protocol.StreamChunkSize+321)
	frame := uploadChunkedTo(t, dir, "up.bin", payload, int64(len(payload)))
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected ack for new upload, got %+v", frame)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("upload content mismatch: got %d want %d err=%v", len(got), len(payload), err)
	}

	over := []byte("OVERWRITE")
	frame = uploadChunkedTo(t, dir, "up.bin", over, int64(len(over)))
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected ack for overwrite upload, got %+v", frame)
	}
	got, _ = os.ReadFile(target)
	if !bytes.Equal(got, over) {
		t.Fatalf("overwrite mismatch: %q", got)
	}
	assertNoTmpFiles(t, dir)
}

// uploadChunkedTo 在 dir 上打开受限根并驱动一次流式上传，写入 payload 后发送哨兵。
func uploadChunkedTo(t *testing.T, dir, rel string, payload []byte, size int64) *protocol.Frame {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	fr := &fsRoot{root: root, base: dir}
	c := &Client{}
	agentConn, clientConn := net.Pipe()
	reqFrame, err := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetDocker,
		TargetID:   "c1",
		Path:       rel,
		Size:       size,
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStreamWithRoot(context.Background(), agentConn, reqFrame, fr)
	}()

	readyFrame, rErr := protocol.ReadFrame(clientConn)
	if rErr != nil || readyFrame.Type != protocol.FrameAck {
		_ = clientConn.Close()
		<-agentDone
		if rErr != nil {
			t.Fatalf("read ready frame: %v", rErr)
		}
		return readyFrame
	}
	for off := 0; off < len(payload); off += protocol.StreamChunkSize {
		end := min(off+protocol.StreamChunkSize, len(payload))
		if err := protocol.WriteStreamChunk(clientConn, payload[off:end]); err != nil {
			t.Fatalf("WriteStreamChunk: %v", err)
		}
	}
	if err := protocol.WriteStreamChunk(clientConn, nil); err != nil {
		t.Fatalf("sentinel: %v", err)
	}
	frame, fErr := protocol.ReadFrame(clientConn)
	if fErr != nil {
		t.Fatalf("read final frame: %v", fErr)
	}
	_ = clientConn.Close()
	<-agentDone
	return frame
}
