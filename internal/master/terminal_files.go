package master

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func (s *Server) handleNodeTerminalWS(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}

	targetType := protocol.ExecTargetType(strings.TrimSpace(r.URL.Query().Get("target_type")))
	if targetType == "" {
		targetType = protocol.TargetHost
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("target_id"))
	shell := strings.TrimSpace(r.URL.Query().Get("shell"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	if cols <= 0 {
		cols = 100
	}
	if rows <= 0 {
		rows = 30
	}

	stream, err := s.hub.OpenStream(nodeID)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	openFrame, err := protocol.NewFrame(protocol.FrameTerminalOpen, uint64(time.Now().UnixNano()), protocol.TerminalOpenRequest{
		TargetType: targetType,
		TargetID:   targetID,
		Cols:       cols,
		Rows:       rows,
		Shell:      shell,
	})
	if err != nil {
		_ = stream.Close()
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := protocol.WriteFrame(stream, openFrame); err != nil {
		_ = stream.Close()
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("初始化终端通道失败: %v", err))
		return
	}

	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = stream.Close()
		return
	}

	var closeOnce sync.Once
	closeAll := func() {
		closeOnce.Do(func() {
			_ = ws.Close()
			_ = stream.Close()
		})
	}
	defer closeAll()
	stop := context.AfterFunc(r.Context(), closeAll)
	defer stop()
	s.auditRecord(r, AuditCategoryOperations, "terminal_open", nodeID, targetID, AuditStatusSuccess, "打开节点终端", nil)

	var wsWriteMu sync.Mutex
	writeWS := func(msgType int, data []byte) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return ws.WriteMessage(msgType, data)
	}

	// Agent Yamux -> Browser WebSocket
	go func() {
		defer closeAll()
		gotAnyPacket := false
		for {
			tag, payload, rErr := protocol.ReadTerminalPacket(stream)
			if rErr != nil {
				if !gotAnyPacket {
					errText, _ := json.Marshal(map[string]string{
						"type":    "error",
						"message": "节点拒绝或提前关闭了终端通道（若该节点为旧版 bp-agent，请先升级到最新 Agent 后重连）",
					})
					_ = writeWS(websocket.TextMessage, errText)
				}
				return
			}
			gotAnyPacket = true
			switch tag {
			case protocol.TermMsgData:
				if len(payload) > 0 {
					if wErr := writeWS(websocket.BinaryMessage, payload); wErr != nil {
						return
					}
				}
			case protocol.TermMsgError:
				errText, _ := json.Marshal(map[string]string{
					"type":    "error",
					"message": string(payload),
				})
				_ = writeWS(websocket.TextMessage, errText)
				return
			}
		}
	}()

	// Browser WebSocket -> Agent Yamux
	for {
		msgType, data, rErr := ws.ReadMessage()
		if rErr != nil {
			break
		}
		if msgType == websocket.BinaryMessage {
			if len(data) > 0 {
				if wErr := protocol.WriteTerminalPacket(stream, protocol.TermMsgData, data); wErr != nil {
					break
				}
			}
			continue
		}
		if msgType == websocket.TextMessage {
			var ctrl struct {
				Type string `json:"type"`
				Data string `json:"data"`
				Cols int    `json:"cols"`
				Rows int    `json:"rows"`
			}
			if len(data) > 0 && data[0] == '{' && json.Unmarshal(data, &ctrl) == nil && ctrl.Type != "" {
				switch ctrl.Type {
				case "resize":
					if wErr := protocol.WriteTerminalResize(stream, ctrl.Cols, ctrl.Rows); wErr != nil {
						return
					}
					continue
				case "input":
					if len(ctrl.Data) > 0 {
						if wErr := protocol.WriteTerminalPacket(stream, protocol.TermMsgData, []byte(ctrl.Data)); wErr != nil {
							return
						}
					}
					continue
				}
			}
			if len(data) > 0 {
				if wErr := protocol.WriteTerminalPacket(stream, protocol.TermMsgData, data); wErr != nil {
					break
				}
			}
		}
	}
}

func (s *Server) handleNodeFileDownload(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}

	targetType := protocol.ExecTargetType(strings.TrimSpace(r.URL.Query().Get("target_type")))
	if targetType == "" {
		targetType = protocol.TargetHost
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("target_id"))
	filePath := strings.TrimSpace(r.URL.Query().Get("path"))
	if filePath == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少下载文件路径")
		return
	}

	stream, err := s.hub.OpenStream(nodeID)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = stream.Close() }()

	_ = stream.SetDeadline(time.Now().Add(15 * time.Second))
	reqFrame, err := protocol.NewFrame(protocol.FrameFileDownload, uint64(time.Now().UnixNano()), protocol.FileStreamRequest{
		TargetType: targetType,
		TargetID:   targetID,
		Path:       filePath,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := protocol.WriteFrame(stream, reqFrame); err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	metaFrame, err := protocol.ReadFrame(stream)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("读取文件头失败: %v", err))
		return
	}
	if metaFrame.Type == protocol.FrameError {
		writeJSONError(w, http.StatusBadRequest, metaFrame.Error)
		return
	}
	if metaFrame.Type != protocol.FrameAck {
		writeJSONError(w, http.StatusBadGateway, "节点返回了非预期的响应帧")
		return
	}

	var meta protocol.FileStreamMeta
	if len(metaFrame.Payload) > 0 {
		_ = json.Unmarshal(metaFrame.Payload, &meta)
	}
	if meta.Name == "" {
		meta.Name = path.Base(strings.ReplaceAll(filePath, "\\", "/"))
	}

	// Clear handshake deadline for unlimited-size streaming download.
	_ = stream.SetDeadline(time.Time{})

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`,
		sanitizeASCIIFilename(meta.Name), url.PathEscape(meta.Name)))
	if meta.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
	}
	w.WriteHeader(http.StatusOK)

	buf := make([]byte, protocol.StreamChunkSize)
	_, _ = io.CopyBuffer(w, stream, buf)
}

func (s *Server) handleNodeFileUpload(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("id")
	if _, ok := s.store.GetNode(nodeID); !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}

	targetType := protocol.ExecTargetType(strings.TrimSpace(r.URL.Query().Get("target_type")))
	if targetType == "" {
		targetType = protocol.TargetHost
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("target_id"))
	destPath := strings.TrimSpace(r.URL.Query().Get("path"))
	dirPath := strings.TrimSpace(r.URL.Query().Get("dir"))

	var srcReader io.Reader = r.Body
	var expectedSize int64 = -1
	if r.ContentLength >= 0 {
		expectedSize = r.ContentLength
	}

	contentType := r.Header.Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(contentType), "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("解析 multipart 上传流失败: %v", err))
			return
		}
		var filePart io.Reader
		for {
			part, pErr := mr.NextPart()
			if pErr == io.EOF {
				break
			}
			if pErr != nil {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("读取上传分片失败: %v", pErr))
				return
			}
			if part.FormName() == "file" {
				if destPath == "" && part.FileName() != "" {
					if dirPath != "" {
						sep := "/"
						if strings.Contains(dirPath, `\`) {
							sep = `\`
						}
						destPath = strings.TrimRight(dirPath, `/\`) + sep + part.FileName()
					} else {
						destPath = "/" + part.FileName()
					}
				}
				// 以实际 file part 的长度为准：multipart 整体 ContentLength 含边界与其他
				// 分片，直接沿用会让 Agent 端大小校验误拒。part 头部声明了
				// Content-Length 时使用它，否则用 -1（未知长度），由 P1-03 的
				// 显式结束哨兵保证完整性。
				expectedSize = -1
				if clHeader := strings.TrimSpace(part.Header.Get("Content-Length")); clHeader != "" {
					if partSize, pErr := strconv.ParseInt(clHeader, 10, 64); pErr == nil && partSize >= 0 {
						expectedSize = partSize
					}
				}
				filePart = part
				break
			}
			_ = part.Close()
		}
		if filePart == nil {
			writeJSONError(w, http.StatusBadRequest, "multipart 请求中未找到 file 字段")
			return
		}
		srcReader = filePart
	}

	if destPath == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少目标文件路径 (path)")
		return
	}

	stream, err := s.hub.OpenStream(nodeID)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = stream.Close() }()

	_ = stream.SetDeadline(time.Now().Add(15 * time.Second))
	reqFrame, err := protocol.NewFrame(protocol.FrameFileUpload, uint64(time.Now().UnixNano()), protocol.FileStreamRequest{
		TargetType: targetType,
		TargetID:   targetID,
		Path:       destPath,
		Size:       expectedSize,
		Overwrite:  true,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := protocol.WriteFrame(stream, reqFrame); err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}

	readyFrame, err := protocol.ReadFrame(stream)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("等待节点确认上传失败: %v", err))
		return
	}
	if readyFrame.Type == protocol.FrameError {
		writeJSONError(w, http.StatusBadRequest, readyFrame.Error)
		return
	}
	if readyFrame.Type != protocol.FrameAck {
		writeJSONError(w, http.StatusBadGateway, "节点拒绝了上传握手")
		return
	}

	// Clear handshake deadline so arbitrarily large uploads complete without artificial timeouts.
	_ = stream.SetDeadline(time.Time{})

	buf := make([]byte, protocol.StreamChunkSize)
	for {
		n, rErr := srcReader.Read(buf)
		if n > 0 {
			if wErr := protocol.WriteStreamChunk(stream, buf[:n]); wErr != nil {
				writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("向节点写入文件块失败: %v", wErr))
				return
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("读取上传请求体失败: %v", rErr))
			return
		}
	}

	if wErr := protocol.WriteStreamChunk(stream, nil); wErr != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("发送上传结束标志失败: %v", wErr))
		return
	}

	_ = stream.SetReadDeadline(time.Now().Add(30 * time.Second))
	doneFrame, err := protocol.ReadFrame(stream)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("等待节点确认落盘失败: %v", err))
		return
	}
	if doneFrame.Type == protocol.FrameError {
		writeJSONError(w, http.StatusBadRequest, doneFrame.Error)
		return
	}

	var result map[string]any
	if len(doneFrame.Payload) > 0 {
		_ = json.Unmarshal(doneFrame.Payload, &result)
	}
	if result == nil {
		result = map[string]any{}
	}
	result["ok"] = true
	writeJSON(w, http.StatusOK, result)
}

func sanitizeASCIIFilename(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 32 && c < 127 && c != '"' && c != '\\' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "download.bin"
	}
	return out
}
