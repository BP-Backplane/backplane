package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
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
	// 下载统一走受限根：容器目标在容器 rootfs 描述符内打开，宿主机在绝对路径打开。
	root, vPath, rel, err := resolveFSRoot(ctx, req.TargetType, req.TargetID, req.Path)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	if root.root != nil {
		defer func() { _ = root.root.Close() }()
	}

	f, err := root.OpenFile(rel, os.O_RDONLY, 0)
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
	root, vPath, rel, err := resolveFSRoot(ctx, req.TargetType, req.TargetID, req.Path)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	c.uploadStream(ctx, stream, initial, root, vPath, rel, req.Size)
}

// handleFileUploadStreamWithRoot 使用调用方给定的受限根驱动上传，供测试直接注入 os.Root。
func (c *Client) handleFileUploadStreamWithRoot(ctx context.Context, stream io.ReadWriteCloser, initial *protocol.Frame, root *fsRoot) {
	var req protocol.FileStreamRequest
	if err := json.Unmarshal(initial.Payload, &req); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, "无效的上传请求: "+err.Error())
		return
	}
	p := strings.TrimSpace(req.Path)
	if p == "" {
		sendStreamErrorFrame(stream, initial.Seq, "缺少上传目标路径")
		return
	}
	vPath := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	c.uploadStream(ctx, stream, initial, root, vPath, vPath, req.Size)
}

func (c *Client) uploadStream(ctx context.Context, stream io.ReadWriteCloser, initial *protocol.Frame, root *fsRoot, vPath, rel string, size int64) {
	if root.root != nil {
		defer func() { _ = root.root.Close() }()
	}
	if info, sErr := root.Lstat(rel); sErr == nil {
		if info.IsDir() {
			sendStreamErrorFrame(stream, initial.Seq, "目标路径是同名目录，无法覆盖")
			return
		}
		if !info.Mode().IsRegular() {
			sendStreamErrorFrame(stream, initial.Seq, "目标路径是符号链接或非普通文件，无法原子替换")
			return
		}
	}
	if err := root.MkdirAll(parentOf(root, rel)); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("创建目标目录失败: %v", err))
		return
	}

	// 捕获已存在目标文件的权限/属主/安全元数据，rename 后沿用；
	// 新文件默认 0644（CreateTemp 默认 0600，需显式 Chmod）。
	p, err := beginTargetPreservation(root, rel)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, err.Error())
		return
	}
	tmp, tmpRel, tmpReal, err := createTempReplacement(root, rel)
	if err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("创建目标文件失败: %v", err))
		return
	}
	tmpPath := tmpReal
	defer func() { _ = os.Remove(tmpPath) }()

	readyFrame, _ := protocol.NewFrame(protocol.FrameAck, initial.Seq, nil)
	if err := protocol.WriteFrame(stream, readyFrame); err != nil {
		_ = tmp.Close()
		return
	}

	scratch := make([]byte, protocol.StreamChunkSize)
	var written int64
	var writeErr error
	for {
		chunk, rErr := protocol.ReadStreamChunk(stream, scratch)
		if errors.Is(rErr, protocol.ErrStreamEnd) {
			// 只有显式 0 长度结束哨兵才视为完成。
			break
		}
		if errors.Is(rErr, io.EOF) {
			// 哨兵之前传输层断开：按失败处理，绝不提交。
			writeErr = io.ErrUnexpectedEOF
			break
		}
		if rErr != nil {
			writeErr = rErr
			break
		}
		n, wErr := tmp.Write(chunk)
		written += int64(n)
		if wErr != nil {
			writeErr = wErr
			break
		}
	}

	if writeErr != nil {
		_ = tmp.Close()
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("写入上传流失败: %v", writeErr))
		return
	}
	if size > 0 && written != size {
		_ = tmp.Close()
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("上传大小不匹配: 收到 %d 字节，期望 %d 字节", written, size))
		return
	}
	// 提交前检查取消状态：已取消的上传不得落盘替换。
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = tmp.Close()
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("上传已取消: %v", ctxErr))
		return
	}

	// Lchown 会在部分平台上清掉 setuid/setgid/sticky，先落属主再落权限位。
	if p.apply != nil {
		if err := p.apply(tmpPath); err != nil {
			_ = tmp.Close()
			sendStreamErrorFrame(stream, initial.Seq, err.Error())
			return
		}
	}
	if err := tmp.Chmod(p.mode); err != nil {
		_ = tmp.Close()
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("设置文件权限失败: %v", err))
		return
	}
	if err := tmp.Close(); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("落盘关闭文件失败: %v", err))
		return
	}
	// 用受限根内的相对临时路径 rename，保证容器与宿主机都落在同一根内。
	if err := root.Rename(tmpRel, rel); err != nil {
		sendStreamErrorFrame(stream, initial.Seq, fmt.Sprintf("原子替换目标文件失败: %v", err))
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
