package master

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Event represents a real-time control plane state change pushed to Web UI clients.
type Event struct {
	Type      string `json:"type"`
	NodeID    string `json:"node_id,omitempty"`
	Timestamp int64  `json:"timestamp"`
	Payload   any    `json:"payload,omitempty"`
}

// EventBroadcaster fans out control-plane events to subscribed WebSocket clients.
type EventBroadcaster struct {
	mu      sync.RWMutex
	clients map[chan []byte]struct{}
}

// NewEventBroadcaster creates a new EventBroadcaster.
func NewEventBroadcaster() *EventBroadcaster {
	return &EventBroadcaster{
		clients: make(map[chan []byte]struct{}),
	}
}

// Publish broadcasts an event to all connected UI subscribers without blocking.
func (b *EventBroadcaster) Publish(evtType, nodeID string, payload any) {
	if b == nil {
		return
	}
	b.mu.RLock()
	if len(b.clients) == 0 {
		b.mu.RUnlock()
		return
	}
	b.mu.RUnlock()

	raw, err := json.Marshal(Event{
		Type:      evtType,
		NodeID:    nodeID,
		Timestamp: time.Now().UTC().UnixMilli(),
		Payload:   payload,
	})
	if err != nil {
		return
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	for ch := range b.clients {
		select {
		case ch <- raw:
		default:
			// Drop slow consumer frame to protect hub throughput.
		}
	}
}

func (b *EventBroadcaster) subscribe() chan []byte {
	ch := make(chan []byte, 64)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *EventBroadcaster) unsubscribe(ch chan []byte) {
	b.mu.Lock()
	delete(b.clients, ch)
	close(ch)
	b.mu.Unlock()
}

func (s *Server) handleWSEvents(w http.ResponseWriter, r *http.Request) {
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()
	ws.SetReadLimit(64 * 1024)

	// PAT 作用域：受限令牌（policy != nil）订阅时携带请求级 scope，
	// 事件按 node_id 过滤——作用域外节点的事件直接丢弃；无 node_id 的
	// 集群级事件（如 master 启动）对受限令牌同样丢弃（无法过滤即不泄露）。
	scope := requestPATScope(r)

	ch := s.events.subscribe()
	defer s.events.unsubscribe(ch)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-done:
			return
		case <-r.Context().Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if scope.active() && !wsEventInScope(s, msg, scope) {
				continue
			}
			_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := ws.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-pingTicker.C:
			_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// wsEventInScope 判断一帧已序列化的事件是否在受限令牌作用域内：
// 解析事件的 node_id（空 = 集群级事件，受限令牌一律丢弃）；命中 node_ids
// 或节点实时分组（scopeNodeAllowed 同口径）才放行。解析失败按越权处理。
// P1-01：appliance/BMC 事件按目标设备的归属节点作用域判定（payload.owner_node_id
// 由发布端按 Host.BMC.IP 精确匹配解析），而非执行探测的代理节点——代理节点
// 与 BMC 归属节点可以不同；归属无法解析（手工探测 IP 等）时 fail-closed 丢弃。
func wsEventInScope(s *Server, msg []byte, scope tokenPolicyScope) bool {
	var evt Event
	if err := json.Unmarshal(msg, &evt); err != nil {
		return false
	}
	if evt.NodeID == "" {
		return false
	}
	if evt.Type == "appliance_updated" {
		owner := ""
		if payload, ok := evt.Payload.(map[string]any); ok {
			if v, ok := payload["owner_node_id"].(string); ok {
				owner = strings.TrimSpace(v)
			}
		}
		if owner == "" {
			return false
		}
		return scopeNodeAllowed(s, owner, scope)
	}
	return scopeNodeAllowed(s, evt.NodeID, scope)
}
