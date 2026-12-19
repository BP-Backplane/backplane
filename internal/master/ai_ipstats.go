package master

// AI 反向代理 per-IP 请求量统计与 L7 转发。
//
// vLLM/SGLang 的 /metrics 没有客户端 IP 维度，因此 per-IP 请求量由 Master 侧实现：
//   - 任意方法的 /api/v1/ai/proxy/{service_id}/{path...} 将请求转发到目标 AI 服务
//     （内存中 manual endpoint 或节点最新 AI 快照里发现的 endpoint），并按调用方 IP 计数
//     （source=proxy）。
//   - 网关上报（vllm-pjh /monitor/requests 观察记录）经 AIMonitor 摄取后以
//     source=gateway 独立计数（ai_ipstats_gateway.go），两来源同址分行。
//   - 计数保存在内存（每服务上限 maxAIIPStatsPerService 条 IP）并按代际模式持久化
//     到 DataDir/ai-ip-stats.json（version 2：services 旧结构兼容 + series 全量序列
//     + gateway_seen 去重指纹；实现见 ai_ipstats_store.go）。
//   - 用户把客户端 base_url 指向代理即可得到 per-IP 请求归因。
//
// 鉴权：代理路径不带 /api/v1/ 前缀语义冲突，统一走 withConsoleAuth（需登录会话）；
// 代理本身是 L7 转发，不注入额外鉴权（manual endpoint 的 APIKey 由 Rewrite 注入）。

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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

// handleAIIPStats GET /api/v1/ai/ip-stats 返回 per-IP 请求量（S2 来源区分 + 滚动窗口）。
//
// 查询参数：node_id / service_id / ip（精确归一化地址）/ source（proxy|gateway）/
// window（30m|1h|24h|7d|all，默认 all）/ group_by（ip|ip_source，默认 ip）/
// limit（正整数，上限 10000，默认 maxAIIPStatsPerService）。非法值 400。
//
// 查询顺序（S2 §2.6）：校验参数 → 解析调用者允许节点 → 应用节点/服务/手工端点
// 归属限制 → 应用来源/IP/时间过滤 → 聚合作授权观察 → 计算作授权总量 → 按请求量
// 倒序（再 IP、来源）排序 → 应用 limit。
//
// PAT 作用域（与旧版一致并修复 node_id 缺 service_id 不一致）：
//   - 显式 node_id 越权 403；node_id 缺省 service_id 时也按节点前缀过滤代理与
//     网关序列；
//   - service_id 给定：解析候选（node_id 可消歧），受限令牌仅保留作用域内归属
//     节点的限定键；全部越权 403；无歧义（单候选）时一并纳入旧式裸键（历史数据）
//     ——仅限无限制令牌；服务已不在活动快照时仍支持按持久化节点限定身份查询；
//   - 受限令牌一律排除旧式裸键（P1-01）。
//
// 代理关闭时网关上报与历史统计仍可查询（proxy_base 不下发）。
func (s *Server) handleAIIPStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	serviceID := strings.TrimSpace(q.Get("service_id"))
	nodeID := strings.TrimSpace(q.Get("node_id"))
	ipFilter := strings.TrimSpace(q.Get("ip"))
	sourceFilter := strings.TrimSpace(q.Get("source"))
	window := strings.TrimSpace(q.Get("window"))
	if window == "" {
		window = "all"
	}
	groupBy := strings.TrimSpace(q.Get("group_by"))
	if groupBy == "" {
		groupBy = "ip"
	}
	limit := maxAIIPStatsPerService
	if ls := strings.TrimSpace(q.Get("limit")); ls != "" {
		n, err := strconv.Atoi(ls)
		if err != nil || n <= 0 || n > maxAIIPStatsPerService {
			writeJSONError(w, http.StatusBadRequest, "limit 须为 1 至 10000 的整数")
			return
		}
		limit = n
	}
	switch window {
	case "30m", "1h", "24h", "7d", "all":
	default:
		writeJSONError(w, http.StatusBadRequest, "window 仅支持 30m / 1h / 24h / 7d / all")
		return
	}
	switch sourceFilter {
	case "", protocol.AIIPSourceProxy, protocol.AIIPSourceGateway:
	default:
		writeJSONError(w, http.StatusBadRequest, "source 仅支持 proxy / gateway")
		return
	}
	switch groupBy {
	case "ip", "ip_source":
	default:
		writeJSONError(w, http.StatusBadRequest, "group_by 仅支持 ip / ip_source")
		return
	}
	if ipFilter != "" {
		parsed := net.ParseIP(strings.Trim(ipFilter, "[]"))
		if parsed == nil {
			writeJSONError(w, http.StatusBadRequest, "ip 须为合法的 IPv4/IPv6 地址")
			return
		}
		ipFilter = parsed.String()
	}

	scope := requestPATScope(r)
	if scope.active() && nodeID != "" && !scopeNodeAllowed(s, nodeID, scope) {
		writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点")
		return
	}

	// keep 决定哪些持久化序列参与聚合（在排序/截断之前生效）。
	var keep func(aiIPSeriesKey) bool
	nodeAllowed := func(n string) bool { return !scope.active() || scopeNodeAllowed(s, n, scope) }
	if serviceID != "" {
		cands := s.resolveAIServiceEndpointCandidates(serviceID, nodeID)
		keys := make(map[aiIPSeriesKey]bool)
		authorized := 0
		for _, c := range cands {
			if !nodeAllowed(c.NodeID) {
				continue
			}
			keys[aiIPSeriesKey{NodeID: c.NodeID, ServiceID: c.ServiceID}] = true
			authorized++
		}
		// 历史查询：服务已不在活动快照（或候选被作用域排除）时，持久化的
		// 节点限定身份仍可按 serviceID 匹配；受限令牌须节点可验证（在作用域内）。
		serviceMatch := func(k aiIPSeriesKey) bool {
			if k.ServiceID != serviceID {
				return false
			}
			if k.NodeID == "" {
				// 旧式裸键：无节点归属，仅无限制令牌 + 单候选（或无候选）时纳入。
				return !scope.active() && len(cands) <= 1
			}
			return nodeAllowed(k.NodeID)
		}
		if len(cands) == 0 {
			// 服务不存在：受限令牌按越权处理（宁缺勿泄露），无限制令牌按持久化
			// 历史键查询（节点限定键须节点在作用域内）。
			if scope.active() {
				writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该 AI 服务所属节点")
				return
			}
			keep = func(k aiIPSeriesKey) bool { return serviceMatch(k) }
		} else {
			keep = func(k aiIPSeriesKey) bool {
				if keys[aiIPSeriesKey{NodeID: k.NodeID, ServiceID: k.ServiceID}] {
					return true
				}
				return serviceMatch(k)
			}
			if scope.active() && authorized == 0 {
				writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该 AI 服务所属节点")
				return
			}
		}
	} else if nodeID != "" {
		// 仅 node_id：代理与网关序列一律按节点前缀过滤（修复旧版不一致）。
		keep = func(k aiIPSeriesKey) bool { return k.NodeID == nodeID }
	} else if scope.active() {
		// 缺省全量视图：跨服务合并会泄露全集群 IP 计数，仅保留节点限定键中
		// 归属节点落在作用域内的条目（裸键无法过滤，一并丢弃）。
		keep = func(k aiIPSeriesKey) bool {
			return k.NodeID != "" && nodeAllowed(k.NodeID)
		}
	}

	winSec := aiIPWindowSeconds(window)
	nowUnix := time.Now().Unix()
	fromUnix := int64(0)
	if winSec > 0 {
		fromUnix = nowUnix - winSec
	}
	res := s.aiIPStats.query(keep, aiIPQueryFilter{
		NodeID: nodeID, ServiceID: serviceID, Source: sourceFilter, IP: ipFilter,
		Window: window, FromUnix: fromUnix, GroupBy: groupBy,
	}, limit)

	stats := make([]protocol.AIIPStat, 0, len(res.Rows))
	for _, row := range res.Rows {
		stats = append(stats, row.AIIPStat)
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
		Generated:    nowUnix,
		TotalIPs:     res.TotalIPs,
		TotalReqs:    res.TotalReqs,
		Truncated:    res.Truncated,
		Stats:        stats,
		Window:       window,
		Source:       sourceFilter,
		FromUnix:     fromUnix,
		ToUnix:       nowUnix,
		TotalRows:    res.TotalRows,
		Partial:      res.Partial,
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
