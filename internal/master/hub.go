package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// Hub tracks active Yamux agent sessions and processes control stream messages.
type Hub struct {
	store          Store
	events         *EventBroadcaster
	logger         *log.Logger
	mu             sync.RWMutex
	sessions       map[string]*yamux.Session
	gen            uint64
	reaperReloadCh chan time.Duration
	onConnected    func(nodeID string)
	reaperMidHook  func()
}

// NewHub creates a Hub backed by store and optional EventBroadcaster.
func NewHub(store Store, logger *log.Logger, events ...*EventBroadcaster) *Hub {
	if logger == nil {
		logger = log.Default()
	}
	var eb *EventBroadcaster
	if len(events) > 0 {
		eb = events[0]
	}
	return &Hub{
		store:          store,
		events:         eb,
		logger:         logger,
		sessions:       make(map[string]*yamux.Session),
		reaperReloadCh: make(chan time.Duration, 1),
	}
}

// SetOnConnected registers an optional callback invoked asynchronously after an agent session registers.
func (h *Hub) SetOnConnected(fn func(nodeID string)) {
	h.mu.Lock()
	h.onConnected = fn
	h.mu.Unlock()
}

// OnlineNodeIDs returns node IDs that currently have an active non-closed Yamux session.
func (h *Hub) OnlineNodeIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.sessions))
	for id, s := range h.sessions {
		if s != nil && !s.IsClosed() {
			out = append(out, id)
		}
	}
	return out
}

// SetReaperTimeout updates the live offline reaper timeout immediately.
func (h *Hub) SetReaperTimeout(timeout time.Duration) {
	if timeout <= 0 || h.reaperReloadCh == nil {
		return
	}
	select {
	case <-h.reaperReloadCh:
	default:
	}
	h.reaperReloadCh <- timeout
}

// HasSession reports whether nodeID currently holds a live, non-closed Yamux session.
func (h *Hub) HasSession(nodeID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.sessions[nodeID]
	return s != nil && !s.IsClosed()
}

// CloseSession actively closes any open Yamux session for nodeID and marks the node offline.
func (h *Hub) CloseSession(nodeID string) bool {
	h.mu.Lock()
	session, ok := h.sessions[nodeID]
	if ok {
		delete(h.sessions, nodeID)
	}
	h.mu.Unlock()
	if !ok {
		return false
	}
	if session != nil {
		_ = session.Close()
	}
	_ = h.store.SetNodeStatus(nodeID, graph.StatusOffline)
	h.events.Publish("node_offline", nodeID, nil)
	h.logger.Printf("agent session closed: node_id=%s", nodeID)
	return true
}

// ActiveCount returns the number of currently live (non-closed) Yamux agent sessions.
func (h *Hub) ActiveCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	count := 0
	for _, s := range h.sessions {
		if s != nil && !s.IsClosed() {
			count++
		}
	}
	return count
}

// ServeSession registers session for nodeID and handles incoming streams until disconnect.
func (h *Hub) ServeSession(nodeID string, session *yamux.Session) {
	h.mu.Lock()
	if prev, exists := h.sessions[nodeID]; exists {
		_ = prev.Close()
	}
	h.sessions[nodeID] = session
	h.gen++
	cb := h.onConnected
	h.mu.Unlock()

	_ = h.store.SetNodeStatus(nodeID, graph.StatusOnline)
	h.events.Publish("node_online", nodeID, nil)
	h.logger.Printf("agent connected: node_id=%s", nodeID)
	if cb != nil {
		go cb(nodeID)
	}

	defer func() {
		removed := false
		h.mu.Lock()
		if cur, ok := h.sessions[nodeID]; ok && cur == session {
			delete(h.sessions, nodeID)
			removed = true
		}
		h.mu.Unlock()
		if removed {
			_ = h.store.SetNodeStatus(nodeID, graph.StatusOffline)
			h.events.Publish("node_offline", nodeID, nil)
		}
		_ = session.Close()
		h.logger.Printf("agent disconnected: node_id=%s", nodeID)
	}()

	for {
		stream, err := session.AcceptStream()
		if err != nil {
			if !errors.Is(err, io.EOF) && !session.IsClosed() {
				h.logger.Printf("accept stream error (node_id=%s): %v", nodeID, err)
			}
			return
		}
		go h.handleControlStream(nodeID, stream)
	}
}

func (h *Hub) handleControlStream(nodeID string, stream io.ReadWriteCloser) {
	defer func() { _ = stream.Close() }()

	for {
		frame, err := protocol.ReadFrame(stream)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				h.logger.Printf("read frame error (node_id=%s): %v", nodeID, err)
			}
			return
		}

		switch frame.Type {
		case protocol.FrameHeartbeat:
			var hb protocol.HeartbeatPayload
			if err := json.Unmarshal(frame.Payload, &hb); err != nil {
				h.sendError(stream, frame.Seq, "invalid heartbeat payload")
				continue
			}
			hb.NodeID = nodeID
			if err := h.store.UpdateHeartbeat(nodeID, hb); err != nil {
				h.sendError(stream, frame.Seq, err.Error())
				continue
			}
			h.events.Publish("heartbeat", nodeID, hb)
			h.sendAck(stream, frame.Seq)

		case protocol.FrameHostUpdate:
			var host protocol.HostSummary
			if err := json.Unmarshal(frame.Payload, &host); err != nil {
				h.sendError(stream, frame.Seq, "invalid host_update payload")
				continue
			}
			if err := h.store.UpdateHost(nodeID, host); err != nil {
				h.sendError(stream, frame.Seq, err.Error())
				continue
			}
			h.events.Publish("host_updated", nodeID, host)
			h.sendAck(stream, frame.Seq)

		case protocol.FrameTopologyReport:
			var rep protocol.NodeTopologyReport
			if err := json.Unmarshal(frame.Payload, &rep); err != nil {
				h.sendError(stream, frame.Seq, "invalid topology_report payload")
				continue
			}
			if err := rep.Graph.Validate(); err != nil {
				h.sendError(stream, frame.Seq, "invalid topology graph: "+err.Error())
				continue
			}
			if err := h.store.SaveTopologyReport(nodeID, rep); err != nil {
				h.sendError(stream, frame.Seq, err.Error())
				continue
			}
			h.events.Publish("topology_updated", nodeID, map[string]any{"topology_hash": rep.TopologyHash})
			h.sendAck(stream, frame.Seq)

		default:
			h.sendError(stream, frame.Seq, "unsupported frame type")
		}
	}
}

func (h *Hub) sendAck(w io.Writer, seq uint64) {
	ack, err := protocol.NewFrame(protocol.FrameAck, seq, nil)
	if err == nil {
		_ = protocol.WriteFrame(w, ack)
	}
}

// OpenStream opens a raw bidirectional Yamux stream to an online agent session.
func (h *Hub) OpenStream(nodeID string) (*yamux.Stream, error) {
	h.mu.RLock()
	session := h.sessions[nodeID]
	h.mu.RUnlock()
	if session == nil || session.IsClosed() {
		return nil, errors.New("节点 Agent 离线或连接已断开")
	}
	stream, err := session.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("打开与节点 Agent 的数据流失败: %w", err)
	}
	return stream, nil
}

// ExecuteCommand opens a dedicated Yamux stream to an online agent node and runs a control command.
// 流打开阶段尊重 ctx 取消（P1-12）：OpenStream 在 goroutine 中执行，取消时立即
// 返回并回收迟到的流；deadline 与取消钩子在写入前安装。
func (h *Hub) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.RLock()
	session := h.sessions[nodeID]
	h.mu.RUnlock()
	if session == nil || session.IsClosed() {
		return nil, errors.New("节点 Agent 离线或连接已断开")
	}

	type openOutcome struct {
		stream *yamux.Stream
		err    error
	}
	opened := make(chan openOutcome, 1)
	go func() {
		stream, err := session.OpenStream()
		opened <- openOutcome{stream, err}
	}()
	var stream *yamux.Stream
	select {
	case out := <-opened:
		if out.err != nil {
			return nil, fmt.Errorf("打开与节点 Agent 的指令通道失败: %w", out.err)
		}
		stream = out.stream
	case <-ctx.Done():
		go func() {
			if out := <-opened; out.stream != nil {
				_ = out.stream.Close()
			}
		}()
		return nil, ctx.Err()
	}
	defer func() { _ = stream.Close() }()

	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	} else {
		_ = stream.SetDeadline(time.Now().Add(30 * time.Second))
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	defer stop()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reqFrame, err := protocol.NewFrame(protocol.FrameCommandReq, uint64(time.Now().UnixNano()), req)
	if err != nil {
		return nil, fmt.Errorf("构造远程指令请求失败: %w", err)
	}
	if err := protocol.WriteFrame(stream, reqFrame); err != nil {
		return nil, fmt.Errorf("发送指令到节点失败: %w", err)
	}

	respFrame, err := protocol.ReadFrame(stream)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("等待节点执行指令超时")
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, errors.New("等待节点执行指令超时")
		}
		if errors.Is(err, io.EOF) {
			return nil, errors.New("节点指令连接意外中断")
		}
		return nil, fmt.Errorf("接收节点指令响应失败: %w", err)
	}
	if respFrame.Type == protocol.FrameError {
		return &protocol.CommandResponse{OK: false, Error: respFrame.Error}, nil
	}
	var resp protocol.CommandResponse
	if err := json.Unmarshal(respFrame.Payload, &resp); err != nil {
		return nil, fmt.Errorf("解析节点响应失败: %w", err)
	}
	return &resp, nil
}

func (h *Hub) sendError(w io.Writer, seq uint64, msg string) {
	_ = protocol.WriteFrame(w, &protocol.Frame{
		Type:  protocol.FrameError,
		Seq:   seq,
		Error: msg,
	})
}

// StartReaper periodically marks nodes offline when no heartbeat arrives within timeout.
func (h *Hub) StartReaper(ctx context.Context, timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	calcInterval := func(t time.Duration) time.Duration {
		iv := t / 3
		if iv < 50*time.Millisecond {
			iv = 50 * time.Millisecond
		}
		return iv
	}
	curTimeout := timeout
	ticker := time.NewTicker(calcInterval(curTimeout))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case nextTimeout := <-h.reaperReloadCh:
			if nextTimeout > 0 {
				curTimeout = nextTimeout
				ticker.Reset(calcInterval(curTimeout))
			}
		case <-ticker.C:
			h.reaperSweep(curTimeout)
		}
	}
}

// reaperSweep executes a single reaper pass: marks expired nodes offline and
// closes/unregisters their stale sessions. Safe for concurrent use.
func (h *Hub) reaperSweep(curTimeout time.Duration) []string {
	cutoff := time.Now().UTC().Add(-curTimeout)
	expired := h.store.MarkOfflineIfExpired(cutoff)
	for _, id := range expired {
		var stale *yamux.Session
		h.mu.Lock()
		stale = h.sessions[id]
		gen0 := h.gen
		h.mu.Unlock()
		if h.reaperMidHook != nil {
			h.reaperMidHook()
		}
		h.mu.Lock()
		cur, ok := h.sessions[id]
		act := ok && cur == stale && h.gen == gen0
		if act && stale != nil {
			delete(h.sessions, id)
		}
		h.mu.Unlock()
		if act && stale != nil {
			_ = stale.Close()
		}
		h.logger.Printf("node marked offline (heartbeat timeout): node_id=%s", id)
		if h.events != nil {
			h.events.Publish("node_offline", id, nil)
		}
	}
	return expired
}

// RunReaperOnce performs a single reaper sweep immediately and returns the
// node IDs marked offline.
func (h *Hub) RunReaperOnce(curTimeout time.Duration) []string {
	return h.reaperSweep(curTimeout)
}

// CloseAll terminates all active agent sessions gracefully.
func (h *Hub) CloseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, s := range h.sessions {
		_ = s.Close()
		delete(h.sessions, id)
	}
}
