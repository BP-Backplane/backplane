package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func (c *Client) handleFileDownloadStream(ctx context.Context, stream io.ReadWriteCloser, initial *protocol.Frame) {
	var req protocol.FileStreamRequest
	if err := json.Unmarshal(initial.Payload, &req); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, "无效的下载请求: "+err.Error())
		return
	}
	if req.TargetType == "" {
		req.TargetType = protocol.TargetHost
	}
	vPath, rPath, err := resolveFSPath(ctx, req.TargetType, req.TargetID, req.Path)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	if rPath == "" {
		sendStreamErrorFrame(stream, initial.Seq, "无法下载虚拟根目录")
		return
	}

	f, err := os.Open(rPath)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("打开文件失败: %v", err))
		return
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("获取文件信息失败: %v", err))
		return
	}
	if fi.IsDir() {
		sendStreamErrorFrame(stream, initial.Seq, "目标为目录，请进入目录选择文件下载")
		return
	}

	ackFrame, err := protocol.NewFrame(protocol.FrameAck, initial.Seq, protocol.FileStreamMeta{
		Name:        filepath.Base(vPath),
		Size:        fi.Size(),
		ModTimeUnix: fi.ModTime().Unix(),
	})
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	if err := protocol.WriteFrame(stream, ackFrame); err != nil {
		return
	}

	buf := make([]byte, protocol.StreamChunkSize)
	_, _ = io.CopyBuffer(stream, f, buf)
}

func (c *Client) handleFileUploadStream(ctx context.Context, stream io.ReadWriteCloser, initial *protocol.Frame) {
	var req protocol.FileStreamRequest
	if err := json.Unmarshal(initial.Payload, &req); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, "无效的上传请求: "+err.Error())
		return
	}
	if req.TargetType == "" {
		req.TargetType = protocol.TargetHost
	}
	if strings.TrimSpace(req.Path) == "" {
		sendStreamErrorFrame(stream, initial.Seq, "缺少上传目标路径")
		return
	}
	vPath, rPath, err := resolveFSPath(ctx, req.TargetType, req.TargetID, req.Path)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	if rPath == "" {
		sendStreamErrorFrame(stream, initial.Seq, "无法上传至虚拟根目录")
		return
	}
	if info, sErr := os.Stat(rPath); sErr == nil && info.IsDir() {
		sendStreamErrorFrame(stream, initial.Seq, "目标路径是同名目录，无法覆盖")
		return
	}
	if err := os.MkdirAll(filepath.Dir(rPath), 0o755); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("创建目标目录失败: %v", err))
		return
	}

	f, err := os.OpenFile(rPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("创建目标文件失败: %v", err))
		return
	}

	readyFrame, _ := protocol.NewFrame(protocol.FrameAck, initial.Seq, nil)
	if err := protocol.WriteFrame(stream, readyFrame); err != nil {
		_ = f.Close()
		return
	}

	scratch := make([]byte, protocol.StreamChunkSize)
	var written int64
	var writeErr error
	for {
		chunk, rErr := protocol.ReadStreamChunk(stream, scratch)
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			writeErr = rErr
			break
		}
		n, err := f.Write(chunk)
		written += int64(n)
		if err != nil {
			writeErr = err
			break
		}
	}

	if writeErr != nil {
		_ = f.Close()
		_ = os.Remove(rPath)
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("写入上传流失败: %v", writeErr))
		return
	}
	if err := f.Close(); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("落盘关闭文件失败: %v", err))
		return
	}

	doneFrame, _ := protocol.NewFrame(protocol.FrameAck, initial.Seq, map[string]any{
		"path":    vPath,
		"written": written,
	})
	if doneFrame != nil {
		_ = protocol.WriteFrame(stream, doneFrame)
	}
}

func sendStreamErrorFrame(stream io.Writer, seq uint64, msg string) {
	_ = protocol.WriteFrame(stream, &protocol.Frame{
		Type:  protocol.FrameError,
		Seq:   seq,
		Error: msg,
	})
}
