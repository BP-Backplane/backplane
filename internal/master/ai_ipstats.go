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

// snapshot 返回按 serviceID 过滤（空 = 全部逐服务明细）的 IP 统计，按请求量倒序、最多 limit 条。
func (s *aiIPStatsStore) snapshot(serviceID string, limit int) (stats []protocol.AIIPStat, shown int, total uint64, truncated bool) {
	if s == nil {
		return nil, 0, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []protocol.AIIPStat
	for svc, m := range s.data {
		if serviceID != "" && svc != serviceID {
			continue
		}
		for ip, e := range m {
			out = append(out, protocol.AIIPStat{IP: ip, Requests: e.Requests, LastSeenUnix: e.LastSeen})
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

// ---------------- AI 反向代理 handler ----------------

// resolveAIServiceEndpoint 解析 service_id → 上游 base URL：
// 优先 manual endpoint（Master 持久化、带 APIKey 注入，ID 形如 ai_ep_xxxxxx，
// 也接受快照风格的 manual: 前缀），其次任意节点最新 AI 快照中的服务。
func (s *Server) resolveAIServiceEndpoint(serviceID string) (baseURL string, apiKey string, nodeID string, ok bool) {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return "", "", "", false
	}
	manualID := strings.TrimPrefix(serviceID, "manual:")
	if ep, found := s.store.GetManualAIEndpoint(manualID); found && strings.TrimSpace(ep.URL) != "" {
		return strings.TrimRight(strings.TrimSpace(ep.URL), "/"), ep.APIKey, ep.NodeID, true
	}
	s.aiMonitor.mu.RLock()
	defer s.aiMonitor.mu.RUnlock()
	for _, snap := range s.aiMonitor.snapshots {
		if snap == nil {
			continue
		}
		for _, svc := range snap.Snapshot.Services {
			if svc.ID == serviceID && strings.TrimSpace(svc.Endpoint) != "" {
				return strings.TrimRight(strings.TrimSpace(svc.Endpoint), "/"), "", svc.NodeID, true
			}
		}
	}
	return "", "", "", false
}

// handleAIProxy 任意方法 /api/v1/ai/proxy/{service_id}/{path...}：L7 转发到目标 AI 服务
// 并记录调用方 IP。SSE/流式响应逐块透传（FlushInterval -1）。
// 受系统设置 ai.proxy_enabled 控制（默认开启），关闭时返回 403 且不记录任何计数。
// 头策略：请求侧剔除 Backplane 控制台会话 Cookie（Cookie 头内其余 Cookie 保留），
// 响应侧剔除 Set-Cookie / Set-Cookie2；授权行为保持 manual endpoint APIKey 注入不变。
func (s *Server) handleAIProxy(w http.ResponseWriter, r *http.Request) {
	if !s.aiProxyEnabled.Load() {
		writeJSONError(w, http.StatusForbidden, "AI 反向代理已在系统设置中关闭（ai.proxy_enabled=false）")
		return
	}
	serviceID := strings.TrimSpace(r.PathValue("service_id"))
	base, apiKey, _, ok := s.resolveAIServiceEndpoint(serviceID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定的 AI 服务或其端点地址")
		return
	}
	upstream, err := url.Parse(base)
	if err != nil || upstream.Host == "" {
		writeJSONError(w, http.StatusBadGateway, "AI 服务端点地址无效")
		return
	}

	clientIP := clientIPFromRequest(r)
	if clientIP != "" {
		s.aiIPStats.record(serviceID, clientIP, time.Now())
	}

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
// node_id 仅做回显。未配置 DataDir 时 aiIPStats 为 nil，snapshot 返回空集。
func (s *Server) handleAIIPStats(w http.ResponseWriter, r *http.Request) {
	serviceID := strings.TrimSpace(r.URL.Query().Get("service_id"))
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))

	stats, shown, total, truncated := s.aiIPStats.snapshot(serviceID, maxAIIPStatsPerService)

	// service_id 缺省时按 IP 跨服务合并（同一客户端可能走多个服务入口），total 重算为合并后总量。
	if serviceID == "" && len(stats) > 0 {
		merged := make(map[string]*protocol.AIIPStat, len(stats))
		var order []string
		for _, st := range stats {
			if e, ok := merged[st.IP]; ok {
				e.Requests += st.Requests
				if st.LastSeenUnix > e.LastSeenUnix {
					e.LastSeenUnix = st.LastSeenUnix
				}
			} else {
				cp := st
				merged[st.IP] = &cp
				order = append(order, st.IP)
			}
		}
		out := make([]protocol.AIIPStat, 0, len(merged))
		total = 0
		for _, ip := range order {
			out = append(out, *merged[ip])
			total += merged[ip].Requests
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Requests != out[j].Requests {
				return out[i].Requests > out[j].Requests
			}
			return out[i].IP < out[j].IP
		})
		stats = out
		shown = len(out)
	}

	if stats == nil {
		stats = []protocol.AIIPStat{}
	}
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
