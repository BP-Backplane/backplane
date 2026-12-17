package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestHostFileCRUDOperations(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	mkResp := handleFSMkdir(ctx, protocol.CommandRequest{
		Action: "fs_mkdir",
		Params: map[string]any{"path": filepath.Join(dir, "sub", "nested")},
	}, nil)
	if !mkResp.OK {
		t.Fatalf("fs_mkdir failed: %s", mkResp.Error)
	}

	targetFile := filepath.Join(dir, "sub", "nested", "hello.txt")
	wrResp := handleFSWrite(ctx, protocol.CommandRequest{
		Action: "fs_write",
		Params: map[string]any{"path": targetFile, "content": "hello backplane\nline2"},
	}, nil)
	if !wrResp.OK {
		t.Fatalf("fs_write failed: %s", wrResp.Error)
	}

	rdResp := handleFSRead(ctx, protocol.CommandRequest{
		Action: "fs_read",
		Params: map[string]any{"path": targetFile},
	}, nil)
	if !rdResp.OK {
		t.Fatalf("fs_read failed: %s", rdResp.Error)
	}
	fr, ok := rdResp.Data["file"].(protocol.FileReadResult)
	if !ok || fr.Content != "hello backplane\nline2" || fr.IsBinary {
		t.Fatalf("unexpected fs_read result: %+v", rdResp.Data["file"])
	}

	renamedFile := filepath.Join(dir, "sub", "nested", "renamed.txt")
	rnResp := handleFSRename(ctx, protocol.CommandRequest{
		Action: "fs_rename",
		Params: map[string]any{"old_path": targetFile, "new_path": renamedFile},
	}, nil)
	if !rnResp.OK {
		t.Fatalf("fs_rename failed: %s", rnResp.Error)
	}

	if runtime.GOOS != "windows" {
		chResp := handleFSSetPerms(ctx, protocol.CommandRequest{
			Action: "fs_set_perms",
			Params: map[string]any{"path": filepath.Join(dir, "sub"), "mode": "0750", "recursive": true},
		}, nil)
		if !chResp.OK {
			t.Fatalf("recursive fs_set_perms failed: %s", chResp.Error)
		}
		info, sErr := os.Stat(renamedFile)
		if sErr != nil || info.Mode().Perm() != 0o750 {
			t.Fatalf("expected recursive chmod 0750 on %s, got mode=%v err=%v", renamedFile, info, sErr)
		}

		idResp := handleFSIdentities(ctx, protocol.CommandRequest{Action: "fs_identities"}, nil)
		if !idResp.OK {
			t.Fatalf("fs_identities failed: %s", idResp.Error)
		}
	}

	lsResp := handleFSList(ctx, protocol.CommandRequest{
		Action: "fs_list",
		Params: map[string]any{"path": filepath.Join(dir, "sub", "nested")},
	}, nil)
	if !lsResp.OK {
		t.Fatalf("fs_list failed: %s", lsResp.Error)
	}
	fl, ok := lsResp.Data["result"].(protocol.FileListResult)
	if !ok || len(fl.Entries) != 1 || fl.Entries[0].Name != "renamed.txt" {
		t.Fatalf("unexpected fs_list result: %+v", lsResp.Data["result"])
	}

	// Binary detection test
	binFile := filepath.Join(dir, "bin.dat")
	_ = os.WriteFile(binFile, []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02}, 0o644)
	binResp := handleFSRead(ctx, protocol.CommandRequest{
		Action: "fs_read",
		Params: map[string]any{"path": binFile},
	}, nil)
	if !binResp.OK {
		t.Fatalf("binary fs_read failed: %s", binResp.Error)
	}
	bRes := binResp.Data["file"].(protocol.FileReadResult)
	if !bRes.IsBinary {
		t.Fatalf("expected binary file flagged as IsBinary=true: %+v", bRes)
	}

	// Arbitrary delete (including directories) must work cleanly without forbidden-path blocks.
	delResp := handleFSDelete(ctx, protocol.CommandRequest{
		Action: "fs_delete",
		Params: map[string]any{"path": filepath.Join(dir, "sub")},
	}, nil)
	if !delResp.OK {
		t.Fatalf("fs_delete failed: %s", delResp.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub")); !os.IsNotExist(err) {
		t.Fatalf("expected sub directory removed, got err=%v", err)
	}
}

func TestStreamingUploadAndDownloadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	destPath := filepath.Join(dir, "large-payload.bin")

	// Construct > 1 MiB multi-chunk payload across 5 chunks.
	payload := bytes.Repeat([]byte("BACKPLANE-STREAM-TEST-0123456789ABCDEF-"), 30000)

	c := &Client{}

	// 1. Test chunked upload stream
	agentConn, clientConn := net.Pipe()
	reqFrame, _ := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       destPath,
		Size:       int64(len(payload)),
	})
	go func() {
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStream(context.Background(), agentConn, reqFrame)
	}()

	readyFrame, err := protocol.ReadFrame(clientConn)
	if err != nil || readyFrame.Type != protocol.FrameAck {
		t.Fatalf("expected FrameAck ready, got frame=%+v err=%v", readyFrame, err)
	}
	for off := 0; off < len(payload); off += protocol.StreamChunkSize {
		end := off + protocol.StreamChunkSize
		if end > len(payload) {
			end = len(payload)
		}
		if err := protocol.WriteStreamChunk(clientConn, payload[off:end]); err != nil {
			t.Fatalf("WriteStreamChunk: %v", err)
		}
	}
	if err := protocol.WriteStreamChunk(clientConn, nil); err != nil {
		t.Fatalf("WriteStreamChunk EOF: %v", err)
	}
	doneFrame, err := protocol.ReadFrame(clientConn)
	if err != nil || doneFrame.Type != protocol.FrameAck {
		t.Fatalf("expected final FrameAck, got frame=%+v err=%v", doneFrame, err)
	}
	_ = clientConn.Close()

	// 2. Test download stream
	dlAgentConn, dlClientConn := net.Pipe()
	dlReqFrame, _ := protocol.NewFrame(protocol.FrameFileDownload, 2, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       destPath,
	})
	go func() {
		defer func() { _ = dlAgentConn.Close() }()
		c.handleFileDownloadStream(context.Background(), dlAgentConn, dlReqFrame)
	}()

	metaFrame, err := protocol.ReadFrame(dlClientConn)
	if err != nil || metaFrame.Type != protocol.FrameAck {
		t.Fatalf("expected download FrameAck meta, got frame=%+v err=%v", metaFrame, err)
	}
	var meta protocol.FileStreamMeta
	if err := json.Unmarshal(metaFrame.Payload, &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.Size != int64(len(payload)) || meta.Name != "large-payload.bin" {
		t.Fatalf("unexpected download meta: %+v", meta)
	}
	gotBytes, err := io.ReadAll(dlClientConn)
	if err != nil {
		t.Fatalf("read download stream: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded payload mismatch: got %d bytes want %d bytes", len(gotBytes), len(payload))
	}
}

// uploadChunked 通过 net.Pipe 模拟 Master->Agent 流式上传，写入 payload 后发送 EOF 哨兵。
// 返回最终 FrameAck（写入成功）或 FrameError。
func uploadChunked(t *testing.T, destPath string, payload []byte, size int64) *protocol.Frame {
	t.Helper()
	c := &Client{}
	agentConn, clientConn := net.Pipe()
	reqFrame, err := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       destPath,
		Size:       size,
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStream(context.Background(), agentConn, reqFrame)
	}()

	readyFrame, rErr := protocol.ReadFrame(clientConn)
	if rErr != nil || readyFrame.Type != protocol.FrameAck {
		t.Fatalf("expected FrameAck ready, got frame=%+v err=%v", readyFrame, rErr)
	}
	for off := 0; off < len(payload); off += protocol.StreamChunkSize {
		end := off + protocol.StreamChunkSize
		if end > len(payload) {
			end = len(payload)
		}
		if err := protocol.WriteStreamChunk(clientConn, payload[off:end]); err != nil {
			t.Fatalf("WriteStreamChunk: %v", err)
		}
	}
	if err := protocol.WriteStreamChunk(clientConn, nil); err != nil {
		t.Fatalf("WriteStreamChunk EOF: %v", err)
	}
	frame, fErr := protocol.ReadFrame(clientConn)
	if fErr != nil {
		t.Fatalf("read final frame: %v", fErr)
	}
	_ = clientConn.Close()
	<-agentDone
	return frame
}

func TestStreamingUploadAtomicAtomicRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "atomic.bin")
	payload := bytes.Repeat([]byte("X"), protocol.StreamChunkSize*2+1234)

	// 1. 新文件上传：成功，内容完整，无残留临时文件。
	frame := uploadChunked(t, target, payload, int64(len(payload)))
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected success ack for new file, got %+v", frame)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("new file content mismatch: got %d want %d bytes", len(got), len(payload))
	}
	assertNoTmpFiles(t, dir)

	// 2. 覆盖已有文件：成功，内容替换，无临时文件。
	overwritePayload := []byte("OVERWRITTEN-CONTENT")
	frame = uploadChunked(t, target, overwritePayload, int64(len(overwritePayload)))
	if frame.Type != protocol.FrameAck {
		t.Fatalf("expected success ack for overwrite, got %+v", frame)
	}
	got, err = os.ReadFile(target)
	if err != nil || !bytes.Equal(got, overwritePayload) {
		t.Fatalf("overwrite content mismatch: got %q err=%v", got, err)
	}
	assertNoTmpFiles(t, dir)
}

func TestStreamingUploadFailurePreservesExistingFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "keepme.bin")
	original := bytes.Repeat([]byte("ORIGINAL"), 5000)
	if err := os.WriteFile(target, original, 0o644); err != nil {
		t.Fatalf("write original: %v", err)
	}

	// 模拟流中途断开：先写入部分块，然后关闭连接（无 EOF 哨兵），触发读错误。
	c := &Client{}
	agentConn, clientConn := net.Pipe()
	reqFrame, _ := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       target,
		Size:       int64(len(original) + 999),
	})
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStream(context.Background(), agentConn, reqFrame)
	}()

	readyFrame, rErr := protocol.ReadFrame(clientConn)
	if rErr != nil || readyFrame.Type != protocol.FrameAck {
		t.Fatalf("expected ready ack, got %+v err=%v", readyFrame, rErr)
	}
	// 写入一个块后直接断开，不发送 EOF 哨兵。
	if err := protocol.WriteStreamChunk(clientConn, bytes.Repeat([]byte("JUNK"), 100)); err != nil {
		t.Fatalf("write partial chunk: %v", err)
	}
	_ = clientConn.Close()
	<-agentDone

	// 原文件必须完整保留。
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target after failure: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("original file truncated/modified after failed upload: got %d want %d bytes", len(got), len(original))
	}
	// 临时文件必须被清理。
	assertNoTmpFiles(t, dir)
}

func TestStreamingUploadFailureOnNewTargetLeavesNoPartialFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "brandnew.bin")

	c := &Client{}
	agentConn, clientConn := net.Pipe()
	reqFrame, _ := protocol.NewFrame(protocol.FrameFileUpload, 1, protocol.FileStreamRequest{
		TargetType: protocol.TargetHost,
		Path:       target,
		Size:       int64(protocol.StreamChunkSize * 4),
	})
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		defer func() { _ = agentConn.Close() }()
		c.handleFileUploadStream(context.Background(), agentConn, reqFrame)
	}()

	readyFrame, rErr := protocol.ReadFrame(clientConn)
	if rErr != nil || readyFrame.Type != protocol.FrameAck {
		t.Fatalf("expected ready ack, got %+v err=%v", readyFrame, rErr)
	}
	if err := protocol.WriteStreamChunk(clientConn, bytes.Repeat([]byte("Z"), protocol.StreamChunkSize)); err != nil {
		t.Fatalf("write chunk: %v", err)
	}
	_ = clientConn.Close()
	<-agentDone

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected no partial target file, got err=%v", err)
	}
	assertNoTmpFiles(t, dir)
}

func assertNoTmpFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" || strings.Contains(e.Name(), "-*.tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestWindowsPermissionHelpers(t *testing.T) {
	if got := classifyWinMask(winMaskFull); got != "full" {
		t.Fatalf("classifyWinMask full = %q", got)
	}
	if got := classifyWinMask(winGenericAll); got != "full" {
		t.Fatalf("classifyWinMask GENERIC_ALL = %q", got)
	}
	if got := classifyWinMask(winMaskModify); got != "modify" {
		t.Fatalf("classifyWinMask modify = %q", got)
	}
	if got := classifyWinMask(winMaskReadExec); got != "read_exec" {
		t.Fatalf("classifyWinMask read_exec = %q", got)
	}
	if got := classifyWinMask(winMaskRead); got != "read" {
		t.Fatalf("classifyWinMask read = %q", got)
	}
	if got := classifyWinMask(winMaskWrite); got != "write" {
		t.Fatalf("classifyWinMask write = %q", got)
	}
	if got := classifyWinMask(0x00010000); got != "custom" {
		t.Fatalf("classifyWinMask custom = %q", got)
	}

	if resolveWinRightsMask("custom", 0x1234) != 0x1234 {
		t.Fatalf("expected custom mask preserved")
	}
	if resolveWinInheritanceFlags("subfolders_files", false) != 0 {
		t.Fatalf("non-directory must force 0 inheritance flags")
	}
	if resolveWinInheritanceFlags("subfolders_files", true) != uint32(winAceObjInherit|winAceConInherit) {
		t.Fatalf("directory subfolders_files flags mismatch")
	}

	// Inherited entries stripped, explicit Deny ordered before Allow
	ordered := canonicalWinACEs([]protocol.WindowsACE{
		{Principal: `BUILTIN\Users`, Type: "allow", Rights: "read_exec", Inherited: true},
		{Principal: `DESKTOP\Alice`, Type: "allow", Rights: "modify"},
		{Principal: `DESKTOP\Bob`, Type: "deny", Rights: "write"},
		{Principal: "", Type: "allow", Rights: "full"},
	})
	if len(ordered) != 2 || ordered[0].Type != "deny" || ordered[0].Principal != `DESKTOP\Bob` || ordered[1].Type != "allow" {
		t.Fatalf("unexpected canonical ACE ordering: %+v", ordered)
	}

	mode, badge := formatWinModeAndAttrs(winAttrReadOnly|winAttrHidden|winAttrArchive, true, false)
	if mode != "darh-" || badge != "RHA" {
		t.Fatalf("formatWinModeAndAttrs = (%q, %q), want (darh-, RHA)", mode, badge)
	}
	attrs := decodeWinAttrs(winAttrReadOnly | winAttrSystem)
	if !attrs.ReadOnly || attrs.Hidden || !attrs.System || attrs.Archive {
		t.Fatalf("decodeWinAttrs mismatch: %+v", attrs)
	}
	next := applyWinAttrBits(0x00000010, protocol.WindowsFileAttributes{ReadOnly: true, Archive: true})
	if next != (0x00000010 | winAttrReadOnly | winAttrArchive) {
		t.Fatalf("applyWinAttrBits failed to preserve non-DOS flags: 0x%x", next)
	}
}

func TestWindowsDefaultSafePaths(t *testing.T) {
	systemProfile := `C:\Windows\system32\config\systemprofile`
	if got := defaultWindowsFSPath(systemProfile, `C:\Windows`); got != "/" {
		t.Fatalf("expected virtual drive root '/' for systemprofile, got %q", got)
	}
	if got := defaultWindowsTerminalWorkDir(systemProfile, `C:\Windows`, "C:"); got != `C:\` {
		t.Fatalf("expected C:\\ for systemprofile terminal, got %q", got)
	}
	if got := defaultWindowsFSPath(`C:\Users\Wentao`, `C:\Windows`); got != `C:\Users\Wentao` {
		t.Fatalf("expected normal user home preserved in FS, got %q", got)
	}
	if got := defaultWindowsTerminalWorkDir(`C:\Users\Wentao`, `C:\Windows`, "D:"); got != `C:\Users\Wentao` {
		t.Fatalf("expected normal user home preserved in terminal, got %q", got)
	}
	if got := defaultWindowsTerminalWorkDir(`C:\Windows\ServiceProfiles\LocalService`, `C:\Windows`, "E:"); got != `E:\` {
		t.Fatalf("expected E:\\ for service profile, got %q", got)
	}
}

func TestWindowsShellSelection(t *testing.T) {
	fakeLookPath := func(name string) (string, error) {
		switch name {
		case "pwsh.exe":
			return `C:\Program Files\PowerShell\7\pwsh.exe`, nil
		case "powershell.exe":
			return `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, nil
		case "cmd.exe":
			return `C:\Windows\System32\cmd.exe`, nil
		default:
			return "", os.ErrNotExist
		}
	}
	cmdOut := selectWindowsHostShellCommand("cmd", fakeLookPath)
	if cmdOut != `"C:\Windows\System32\cmd.exe" /k chcp 65001>nul` {
		t.Fatalf("unexpected cmd shell command: %q", cmdOut)
	}
	psOut := selectWindowsHostShellCommand("powershell", fakeLookPath)
	if psOut != `"C:\Program Files\PowerShell\7\pwsh.exe" -NoLogo` {
		t.Fatalf("unexpected powershell command: %q", psOut)
	}
	legacyOut := selectWindowsHostShellCommand("powershell.exe", fakeLookPath)
	if legacyOut != `"C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe" -NoLogo` {
		t.Fatalf("unexpected powershell.exe command: %q", legacyOut)
	}
}
