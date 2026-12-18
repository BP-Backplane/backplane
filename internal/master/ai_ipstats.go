package master

// AI 反向代理 per-IP 请求量统计与 L7 转发。
//
// vLLM/SGLang 的 /metrics 没有客户端 IP 维度，因此 per-IP 请求量由 Master 侧实现：
//   - 任意方法的 /api/v1/ai/proxy/{service_id}/{path...} 将请求转发到目标 AI 服务
//     （内存中 manual endpoint 或节点最新 AI 快照里发现的 endpoint），并按调用方 IP 计数。
//   - 计数保存在内存（每服务上限 maxAIIPStatsPerService 条 IP，超出淘汰请求量最小者），
//     并按节流持久化到 DataDir/ai-ip-stats.json（writeFileAtomic 原子落盘，进程重启不丢累计量）。
//   - 用户把客户端 base_url 指向代理即可得到 per-IP 请求归因。
//
// 鉴权：代理路径不带 /api/v1/ 前缀语义冲突，统一走 withConsoleAuth（需登录会话）；
// 代理本身是 L7 转发，不注入额外鉴权（manual endpoint 的 APIKey 由 Rewrite 注入）。

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	maxAIIPStatsPerService = 10000 // 每服务最多保留的 IP 条数（超出按请求量淘汰最小者）
	aiIPStatsFlushEvery    = 50    // 每 N 次记录强制落一次盘
	aiIPStatsPersistEvery  = 30 * time.Second
	aiIPStatsFile          = "ai-ip-stats.json"
)

type aiIPStatEntry struct {
	Requests uint64 `json:"requests"`
	LastSeen int64  `json:"last_seen_unix"`
}

type aiIPStatsFileDoc struct {
	Services map[string]map[string]aiIPStatEntry `json:"services"` // serviceID -> ip -> entry
}

// aiIPStatsStore 是 per-IP 请求量计数的内存 + 磁盘存储（挂在 Server.aiIPStats）。
type aiIPStatsStore struct {
	mu       sync.Mutex
	path     string
	data     map[string]map[string]*aiIPStatEntry
	dirty    int
	lastSave time.Time
}

func newAIIPStatsStore(dataDir string) *aiIPStatsStore {
	st := &aiIPStatsStore{data: make(map[string]map[string]*aiIPStatEntry)}
	if dataDir != "" {
		st.path = filepath.Join(dataDir, aiIPStatsFile)
		st.load()
	}
	return st
}

func (s *aiIPStatsStore) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc aiIPStatsFileDoc
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	for svc, ips := range doc.Services {
		if len(ips) == 0 {
			continue
		}
		m := make(map[string]*aiIPStatEntry, len(ips))
		for ip, e := range ips {
			ip = strings.TrimSpace(ip)
			if ip == "" || e.Requests == 0 {
				continue
			}
			cp := e
			m[ip] = &cp
		}
		if len(m) > 0 {
			s.data[svc] = m
		}
	}
}

// record 记一次来自 ip 的请求；节流落盘（每 aiIPStatsFlushEvery 次或距上次落盘
// 超过 aiIPStatsPersistEvery）。
func (s *aiIPStatsStore) record(serviceID, ip string, now time.Time) {
	if s == nil || serviceID == "" || ip == "" {
		return
	}
	s.mu.Lock()
	m, ok := s.data[serviceID]
	if !ok {
		m = make(map[string]*aiIPStatEntry)
		s.data[serviceID] = m
	}
	e, ok := m[ip]
	if !ok {
		if len(m) >= maxAIIPStatsPerService {
			s.evictSmallestLocked(m)
		}
		e = &aiIPStatEntry{}
		m[ip] = e
	}
	e.Requests++
	e.LastSeen = now.Unix()
	s.dirty++
	shouldSave := s.dirty >= aiIPStatsFlushEvery || time.Since(s.lastSave) >= aiIPStatsPersistEvery
	s.mu.Unlock()

	if shouldSave {
		s.persist()
	}
}

func (s *aiIPStatsStore) evictSmallestLocked(m map[string]*aiIPStatEntry) {
	var victimIP string
	victim := ^uint64(0)
	for ip, e := range m {
		if e.Requests < victim {
			victimIP = ip
			victim = e.Requests
		}
	}
	if victimIP != "" {
		delete(m, victimIP)
	}
}

func (s *aiIPStatsStore) persist() {
	s.mu.Lock()
	if s.path == "" || s.dirty == 0 {
		s.mu.Unlock()
		return
	}
	doc := aiIPStatsFileDoc{Services: make(map[string]map[string]aiIPStatEntry, len(s.data))}
	for svc, m := range s.data {
		if len(m) == 0 {
			continue
		}
		doc.Services[svc] = make(map[string]aiIPStatEntry, len(m))
		for ip, e := range m {
			doc.Services[svc][ip] = *e
		}
	}
	raw, err := json.Marshal(doc)
	s.dirty = 0
	s.lastSave = time.Now()
	s.mu.Unlock()
	if err != nil {
		return
	}
	_ = writeFileAtomic(s.path, raw)
}

// aiStatsKey 构造节点限定统计键：nodeID|serviceID（与 ai_history 的 node|service
// 键同口径）。nodeID 为空（无归属的 manual endpoint 等）时退化为裸 serviceID（旧形态）。
func aiStatsKey(nodeID, serviceID string) string {
	if nodeID = strings.TrimSpace(nodeID); nodeID != "" {
		return nodeID + "|" + serviceID
	}
	return serviceID
}

// splitAIStatsKey 把节点限定键解析回 (nodeID, serviceID)；旧式裸键（无节点前缀）
// ok=false，调用方据此对受限令牌 fail-closed。
func splitAIStatsKey(key string) (nodeID, serviceID string, ok bool) {
	if i := strings.Index(key, "|"); i > 0 {
		return key[:i], key[i+1:], true
	}
	return "", key, false
}

// snapshot 返回按 keep 过滤（nil = 全部逐服务明细）的 IP 统计，按请求量倒序、
// 最多 limit 条。P0-02：keep 在排序/截断之前生效——受限令牌先按节点限定键
// 过滤再取 top-N，作用域外服务不会把作用域内服务挤出截断窗口。键为节点限定
// 身份 nodeID|serviceID（旧式裸键无节点归属，由调用方决定去留）。
func (s *aiIPStatsStore) snapshot(keep func(serviceKey string) bool, limit int) (stats []aiIPStatRow, shown int, total uint64, truncated bool) {
	if s == nil {
		return nil, 0, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []aiIPStatRow
	for svc, m := range s.data {
		if keep != nil && !keep(svc) {
			continue
		}
		for ip, e := range m {
			out = append(out, aiIPStatRow{AIIPStat: protocol.AIIPStat{IP: ip, Requests: e.Requests, LastSeenUnix: e.LastSeen}, ServiceID: svc})
			total += e.Requests
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].LastSeenUnix != out[j].LastSeenUnix {
			return out[i].LastSeenUnix > out[j].LastSeenUnix
		}
		return out[i].IP < out[j].IP
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		truncated = true
	}
	return out, len(out), total, truncated
}

// aiIPStatRow 是 per-IP 统计的内存行：protocol.AIIPStat（对外契约冻结）+
// 存储键 ServiceID（节点限定 nodeID|serviceID 或旧式裸 serviceID；仅内部使用，
// 绝不序列化）。
type aiIPStatRow struct {
	protocol.AIIPStat
	ServiceID string
}

// ---------------- AI 反向代理 handler ----------------

// aiEndpointCandidate 是 service_id 的一次候选解析结果（manual endpoint 或某节点
// 快照服务）。NodeID 为归属节点（快照服务由 AIMonitor 回填，map 键即节点 ID）。
type aiEndpointCandidate struct {
	NodeID    string
	ServiceID string
	BaseURL   string
	APIKey    string
}

// resolveAIServiceEndpointCandidates 单遍解析 service_id（nodeHint 非空时只保留
// 该节点的候选）为全部候选端点，确定性排序：manual endpoint 优先（ID 唯一），
// 其后按节点 ID 排序的快照服务。发现类服务 ID（pid/docker/systemd）跨节点可碰撞，
// 多候选即歧义，调用方须以 node_id 消歧或拒绝。空返回 = 服务不存在。
// 唯一解析入口：handleAIProxy 的单次端点身份解析（P0-02）依赖此函数。
func (s *Server) resolveAIServiceEndpointCandidates(serviceID, nodeHint string) []aiEndpointCandidate {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return nil
	}
	nodeHint = strings.TrimSpace(nodeHint)
	var out []aiEndpointCandidate
	manualID := strings.TrimPrefix(serviceID, "manual:")
	if ep, found := s.store.GetManualAIEndpoint(manualID); found && strings.TrimSpace(ep.URL) != "" {
		nodeID := strings.TrimSpace(ep.NodeID)
		if nodeHint == "" || nodeID == nodeHint {
			out = append(out, aiEndpointCandidate{
				NodeID:    nodeID,
				ServiceID: serviceID,
				BaseURL:   strings.TrimRight(strings.TrimSpace(ep.URL), "/"),
				APIKey:    ep.APIKey,
			})
		}
	}
	type snapCand struct {
		nodeID string
		cand   aiEndpointCandidate
	}
	s.aiMonitor.mu.RLock()
	var snaps []snapCand
	for nodeID, snap := range s.aiMonitor.snapshots {
		if snap == nil {
			continue
		}
		if nodeHint != "" && nodeID != nodeHint {
			continue
		}
		for _, svc := range snap.Snapshot.Services {
			if svc.ID == serviceID && strings.TrimSpace(svc.Endpoint) != "" {
				snaps = append(snaps, snapCand{nodeID: nodeID, cand: aiEndpointCandidate{
					NodeID:    nodeID,
					ServiceID: serviceID,
					BaseURL:   strings.TrimRight(strings.TrimSpace(svc.Endpoint), "/"),
				}})
			}
		}
	}
	s.aiMonitor.mu.RUnlock()
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].nodeID < snaps[j].nodeID })
	for _, sc := range snaps {
		out = append(out, sc.cand)
	}
	return out
}

// handleAIProxy 任意方法 /api/v1/ai/proxy/{service_id}/{path...}：L7 转发到目标 AI 服务
// 并记录调用方 IP。SSE/流式响应逐块透传（FlushInterval -1）。
// 受系统设置 ai.proxy_enabled 控制（默认开启），关闭时返回 403 且不记录任何计数。
// 头策略：请求侧剔除 Backplane 控制台会话 Cookie（Cookie 头内其余 Cookie 保留）、
// 无条件剔除调用方 Authorization（P0-02：Backplane PAT 绝不随请求泄漏上游，
// 仅注入目标服务自身配置的 APIKey）；响应侧剔除 Set-Cookie / Set-Cookie2。
// P0-02 端点解析：单次解析出不可变端点身份 (nodeID, serviceID, targetURL, apiKey)；
// 发现类服务 ID 跨节点碰撞时须以 ?node_id= 消歧，歧义未消解一律 400。
// 受限令牌：对解析出的那个精确 nodeID 做 scopeNodeAllowed 授权（node_ids/分组命中），
// 归属节点为空（无 NodeID 的快照服务）时一律 403，授权通过后才开始代理。
func (s *Server) handleAIProxy(w http.ResponseWriter, r *http.Request) {
	if !s.aiProxyEnabled.Load() {
		writeJSONError(w, http.StatusForbidden, "AI 反向代理已在系统设置中关闭（ai.proxy_enabled=false）")
		return
	}
	serviceID := strings.TrimSpace(r.PathValue("service_id"))
	nodeHint := strings.TrimSpace(r.URL.Query().Get("node_id"))
	// P0-02：单次解析端点身份，URL/APIKey/归属节点/统计键全部取自同一候选，
	// 杜绝两次解析（URL 一次、node_id 一次）在碰撞服务 ID 上落到不同节点。
	cands := s.resolveAIServiceEndpointCandidates(serviceID, nodeHint)
	if len(cands) == 0 {
		writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 服务或其端点地址")
		return
	}
	// P2-04（R8-B）：受限令牌的歧义报错只列作用域内候选节点——作用域外节点
	// ID 不得借 400 错误消息泄露；全部候选越权时给通用歧义文案（不点名节点）。
	scope := requestPATScope(r)
	if len(cands) > 1 && nodeHint == "" {
		var allowed []string
		for _, c := range cands {
			if !scope.active() || scopeNodeAllowed(s, c.NodeID, scope) {
				allowed = append(allowed, c.NodeID)
			}
		}
		if len(allowed) == 0 {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("service_id %q 在多个节点上重复，请携带 node_id 查询参数指定节点", serviceID))
		} else {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("service_id %q 在多个节点上重复（%s），请携带 node_id 查询参数指定节点", serviceID, strings.Join(allowed, ", ")))
		}
		return
	}
	ep := cands[0]

	upstream, err := url.Parse(ep.BaseURL)
	if err != nil || upstream.Host == "" {
		writeJSONError(w, http.StatusBadGateway, "AI 服务端点地址无效")
		return
	}

	clientIP := clientIPFromRequest(r)
	if clientIP != "" {
		// P0-02：统计按节点限定身份 nodeID|serviceID 记录，碰撞服务 ID 跨节点不混计。
		s.aiIPStats.record(aiStatsKey(ep.NodeID, serviceID), clientIP, time.Now())
	}

	// P0-02：对解析出的精确归属节点做受限令牌授权；快照服务 NodeID 为空时
	// 无法过滤，一律拒绝。
	if scope.active() && (ep.NodeID == "" || !scopeNodeAllowed(s, ep.NodeID, scope)) {
		writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该 AI 服务所属节点")
		return
	}

	apiKey := ep.APIKey
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)
			pr.Out.Host = upstream.Host
			// 去掉代理前缀 /api/v1/ai/proxy/{service_id}，保留剩余路径与查询串。
			orig := pr.In.URL.EscapedPath()
			const prefix = "/api/v1/ai/proxy/"
			if strings.HasPrefix(orig, prefix) {
				rest := orig[len(prefix):]
				if idx := strings.Index(rest, "/"); idx >= 0 {
					rest = rest[idx:]
				} else {
					rest = "/"
				}
				pr.Out.URL.Path = rest
			} else {
				pr.Out.URL.Path = orig
			}
			// P0-02：调用方 Authorization（Backplane PAT 或客户端自带 key）绝不
			// 转发给上游；仅当该服务配置了自身 APIKey 时注入上游凭据。
			pr.Out.Header.Del("Authorization")
			if apiKey != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+apiKey)
			}
			// 请求头策略：Backplane 控制台会话 Cookie（path=/，console_auth.go 的 consoleCookie）
			// 绝不随 Cookie 头泄漏给上游 AI 服务；同头内其他 Cookie 原样保留，
			// 若剔除后为空则整个 Cookie 头移除。
			if inCookies := pr.Out.Header.Values("Cookie"); len(inCookies) > 0 {
				pr.Out.Header.Del("Cookie")
				for _, line := range inCookies {
					for _, pair := range strings.Split(line, ";") {
						pair = strings.TrimSpace(pair)
						if pair == "" || strings.HasPrefix(pair, consoleCookie+"=") {
							continue
						}
						pr.Out.Header.Add("Cookie", pair)
					}
				}
				if len(pr.Out.Header.Values("Cookie")) == 0 {
					pr.Out.Header.Del("Cookie")
				}
			}
			// 保留原始 X-Forwarded-For 链，追加本跳调用方 IP。
			if prior := pr.In.Header.Get("X-Forwarded-For"); prior != "" {
				pr.Out.Header.Set("X-Forwarded-For", prior+", "+clientIP)
			} else if clientIP != "" {
				pr.Out.Header.Set("X-Forwarded-For", clientIP)
			}
		},
		FlushInterval: -1, // SSE / 流式推理响应逐块透传
		// 响应头策略：剥掉上游 Set-Cookie / Set-Cookie2，防止上游在浏览器侧
		// 写入或替换 Cookie（含 Backplane 控制台会话 Cookie）。
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del("Set-Cookie")
			res.Header.Del("Set-Cookie2")
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			writeJSONError(rw, http.StatusBadGateway, fmt.Sprintf("转发到 AI 服务失败: %v", err))
		},
	}
	rp.ServeHTTP(w, r)
}

// handleAIIPStats GET /api/v1/ai/ip-stats?service_id=&node_id= 返回 per-IP 请求量。
// service_id 可选：给定返回单服务明细；缺省返回全部服务按 IP 合并的总量。
// node_id 用于消歧碰撞服务 ID 并回显。未配置 DataDir 时 aiIPStats 为 nil，snapshot 返回空集。
// P0-02 统计键为节点限定身份 nodeID|serviceID；PAT 作用域过滤在 snapshot 内
// 排序/截断之前生效：
//   - service_id 给定：解析候选（node_id 可消歧），受限令牌仅保留作用域内归属
//     节点的限定键；全部越权 403；无歧义（单候选）时一并纳入旧式裸键（历史数据）
//     ——仅限无限制令牌：裸键无节点归属，多候选场景下无法排除他节点历史计数
//     （P1-01），受限令牌一律排除；
//   - service_id 缺省：受限令牌仅保留节点前缀落在作用域内的限定键，旧式裸键
//     （无节点归属）fail-closed 丢弃。
func (s *Server) handleAIIPStats(w http.ResponseWriter, r *http.Request) {
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	scope := requestPATScope(r)
	if scope.active() && nodeID != "" && !scopeNodeAllowed(s, nodeID, scope) {
		writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
		return
	}

	var keep func(serviceKey string) bool
	if serviceID != "" {
		cands := s.resolveAIServiceEndpointCandidates(serviceID, nodeID)
		if len(cands) == 0 {
			// 服务不存在：受限令牌按越权处理（宁缺勿泄露），无限制令牌返回空集。
			if scope.active() {
				writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该 AI 服务所属节点")
				return
			}
			keep = func(string) bool { return false }
		} else {
			keys := make(map[string]bool, len(cands)+1)
			authorized := 0
			for _, c := range cands {
				if scope.active() && !scopeNodeAllowed(s, c.NodeID, scope) {
					continue
				}
				keys[aiStatsKey(c.NodeID, c.ServiceID)] = true
				authorized++
			}
			// 旧式裸键无节点归属：仅在服务当前无歧义（单候选）且调用方为无限制
			// 令牌时可安全归属。受限令牌一律排除（P1-01）：多候选场景下裸键可能
			// 混有其他节点的历史计数，无法独立确立归属即不展示。
			if len(cands) == 1 && authorized > 0 && !scope.active() {
				keys[serviceID] = true
			}
			if scope.active() && authorized == 0 {
				writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该 AI 服务所属节点")
				return
			}
			keep = func(k string) bool { return keys[k] }
		}
	} else if scope.active() {
		// 缺省 service_id 的全量视图：跨服务合并会泄露全集群 IP 计数，仅保留
		// 节点限定键中归属节点落在作用域内的条目（裸键无法过滤，一并丢弃）。
		keep = func(k string) bool {
			ownerNode, _, ok := splitAIStatsKey(k)
			return ok && scopeNodeAllowed(s, ownerNode, scope)
		}
	}

	rows, _, _, truncated := s.aiIPStats.snapshot(keep, maxAIIPStatsPerService)

	// Merge proxy-attributed IP stats with gateway-reported client IPs (e.g. vllm-pjh /monitor/requests)
	// while enforcing the exact same nodeID/serviceID/PAT scope filters.
	merged := make(map[string]*protocol.AIIPStat, len(rows))
	var order []string
	mergeIP := func(ip string, reqs uint64, lastSeen int64) {
		if ip == "" || reqs == 0 {
			return
		}
		if e, ok := merged[ip]; ok {
			e.Requests += reqs
			if lastSeen > e.LastSeenUnix {
				e.LastSeenUnix = lastSeen
			}
			return
		}
		merged[ip] = &protocol.AIIPStat{
			IP:           ip,
			Requests:     reqs,
			LastSeenUnix: lastSeen,
		}
		order = append(order, ip)
	}

	for _, row := range rows {
		mergeIP(row.IP, row.Requests, row.LastSeenUnix)
	}

	if s.aiMonitor != nil {
		ov := s.aiMonitor.Overview()
		for _, svc := range ov.Services {
			if svc.Gateway == nil || len(svc.Gateway.ClientIPs) == 0 {
				continue
			}
			if scope.active() && !scopeNodeAllowed(s, svc.NodeID, scope) {
				continue
			}
			if nodeID != "" && svc.NodeID != nodeID {
				continue
			}
			if serviceID != "" && svc.ID != serviceID && svc.ManualID != serviceID {
				continue
			}
			for _, cip := range svc.Gateway.ClientIPs {
				mergeIP(cip.IP, cip.Requests, cip.LastSeenUnix)
			}
		}
	}

	stats := make([]protocol.AIIPStat, 0, len(merged))
	for _, ip := range order {
		stats = append(stats, *merged[ip])
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Requests != stats[j].Requests {
			return stats[i].Requests > stats[j].Requests
		}
		return stats[i].IP < stats[j].IP
	})
	if len(stats) > maxAIIPStatsPerService {
		stats = stats[:maxAIIPStatsPerService]
		truncated = true
	}
	var total uint64
	for _, st := range stats {
		total += st.Requests
	}
	shown := len(stats)
	proxyEnabled := s.aiProxyEnabled.Load()
	proxyBase := ""
	if serviceID != "" && proxyEnabled {
		proxyBase = fmt.Sprintf("/api/v1/ai/proxy/%s", serviceID)
	}
	writeJSON(w, http.StatusOK, protocol.AIIPStatsResponse{
		ServiceID:    serviceID,
		NodeID:       nodeID,
		ProxyBase:    proxyBase,
		ProxyEnabled: proxyEnabled,
		Generated:    time.Now().Unix(),
		TotalIPs:     shown,
		TotalReqs:    total,
		Truncated:    truncated,
		Stats:        stats,
	})
}

// clientIPFromRequest 提取调用方 IP：优先 X-Forwarded-For 首跳，其次 X-Real-IP，最后 RemoteAddr。
func clientIPFromRequest(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}
