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
			if scope.active() {
				// S1：告警帧对受限令牌额外要求 alerts.read 权限（在节点授权之外）。
				if isAlertWSEvent(msg) && !scope.policy.allowsPermission(PermAlertsRead) {
					continue
				}
				// P1-02：作用域判定在净化前的原始帧上进行（appliance 事件的
				// 放行依据是 payload.owner_node_id，顶层 node_id 是可越权的
				// 代理节点）；判定通过后下发净化节点引用后的帧。
				if !wsEventInScope(s, msg, scope) {
					continue
				}
				msg = sanitizeWSFrameForScope(s, msg, scope)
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
// isAlertWSEvent 报告一帧已序列化事件是否为告警生命周期帧（alert_ 前缀：
// alert_triggered / alert_resolved 等）。受限令牌订阅告警帧须额外持有 alerts.read。
func isAlertWSEvent(msg []byte) bool {
	var evt struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(msg, &evt); err != nil {
		return false
	}
	return strings.HasPrefix(evt.Type, "alert_")
}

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

// sanitizeWSFrameForScope 在受限令牌下发前净化一帧已序列化的事件中的节点引用
// （P1-02）：顶层 node_id 与 payload 全部节点引用键（node_id / owner_node_id）
// 落在作用域外时置空——订阅者仍能看到事件类型与授权侧遥测（如 appliance
// data），但不再携带越权节点 ID；作用域内引用原样保留。解析失败的帧原样返回
// （wsEventInScope 会按越权丢弃）。
// P1-02：作用域判定必须在净化之前的原始帧上进行——appliance 事件的放行依据
// 是 payload.owner_node_id（授权归属节点），顶层 node_id 是执行探测的代理节点
// （可越权、净化时置空），若用净化后的帧判定会把「代理节点越权、归属节点
// 作用域内」的可放行帧误杀。
func sanitizeWSFrameForScope(s *Server, msg []byte, scope tokenPolicyScope) []byte {
	var evt Event
	if err := json.Unmarshal(msg, &evt); err != nil {
		return msg
	}
	if evt.NodeID != "" && !scopeNodeAllowed(s, evt.NodeID, scope) {
		evt.NodeID = ""
	}
	if payload, ok := evt.Payload.(map[string]any); ok {
		changed := false
		for _, key := range []string{"node_id", "owner_node_id"} {
			if v, ok := payload[key].(string); ok && v != "" && !scopeNodeAllowed(s, v, scope) {
				payload[key] = ""
				changed = true
			}
		}
		if changed {
			evt.Payload = payload
		}
	}
	raw, err := json.Marshal(evt)
	if err != nil {
		return msg
	}
	return raw
}
