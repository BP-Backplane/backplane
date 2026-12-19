package master

// S2 网关上报摄取（source=gateway）。
//
// AIMonitor.pollSingleNode 在每次成功采集后调用 ingestGatewaySnapshots：
//   - 新 Agent（AIGatewayMonitor.IPObservations 非空）：逐条观察按
//     (节点, 服务, request ID, 完成时间) 指纹去重，接受后记入持久化序列
//     （精确计数，approximate=false）。同一快照重复 100 次轮询不放大计数；
//     队列滚动 [A,B,C]→[B,C,D] 只新增 D 一条。
//   - 旧 Agent（无 ip_observations）：先对 recent_requests 按同指纹去重，
//     client_ips 作为独立跟踪的最新快照按每 IP 高水位估计增量（绝不整体重复
//     累加；聚合无变化时保留上次观察不虚构新请求），结果行标记 approximate=true。
//     recent_requests 的指纹与后续观察批次共用同一去重集合，升级精确归因时
//     首批全量观察不会重计已 represented 的记录。
//
// 校验：忽略非法 IP、负 token 数、不合理时间戳（<=0 或超过 now+300s）。
// 去重指纹只以哈希形式持久化（gateway_seen），不存原始 request ID / 负载。

import (
	"net"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ingestGatewaySnapshots 摄取一个节点快照内全部带网关监控的服务。
func (s *aiIPStatsStore) ingestGatewaySnapshots(nodeID string, services []protocol.AIServiceRecord, now time.Time) {
	if s == nil {
		return
	}
	for _, svc := range services {
		if svc.Gateway == nil {
			continue
		}
		s.ingestGatewayService(nodeID, svc.ID, svc.Gateway, now)
	}
}

func (s *aiIPStatsStore) ingestGatewayService(nodeID, serviceID string, gw *protocol.AIGatewayMonitor, now time.Time) {
	if len(gw.IPObservations) > 0 {
		s.ingestGatewayObservations(nodeID, serviceID, gw.IPObservations, now)
		return
	}
	s.ingestGatewayLegacy(nodeID, serviceID, gw, now)
}

func (s *aiIPStatsStore) ingestGatewayObservations(nodeID, serviceID string, obs []protocol.AIGatewayIPObservation, now time.Time) {
	accepted := 0
	for _, o := range obs {
		if accepted >= maxAIGatewayObsPerPoll {
			break
		}
		ip := strings.TrimSpace(o.ClientIP)
		if ip == "" || net.ParseIP(ip) == nil {
			continue
		}
		finished := int64(o.FinishedAtUnix)
		if finished <= 0 || finished > now.Unix()+300 {
			continue
		}
		if o.PromptTokens < 0 || o.CompletionTokens < 0 {
			continue
		}
		fp := aiGatewayFingerprint(nodeID, serviceID, ip, o.RequestID, o.FinishedAtUnix, o.Status)
		if !s.markGatewaySeen(fp, now) {
			continue
		}
		s.recordGatewayAccepted(nodeID, serviceID, ip, finished, o.Status, o.PromptTokens, o.CompletionTokens, false, now)
		accepted++
	}
}

// ingestGatewayLegacy 旧 Agent 回退路径：recent_requests 去重 + client_ips 高水位。
func (s *aiIPStatsStore) ingestGatewayLegacy(nodeID, serviceID string, gw *protocol.AIGatewayMonitor, now time.Time) {
	// 1. recent_requests 去重（与观察批次共用指纹集合，升级边界自然成立）。
	for _, rr := range gw.RecentRequests {
		ip := strings.TrimSpace(rr.ClientIP)
		if ip == "" || net.ParseIP(ip) == nil {
			continue
		}
		finished := int64(rr.FinishedAtUnix)
		if finished <= 0 || finished > now.Unix()+300 {
			continue
		}
		fp := aiGatewayFingerprint(nodeID, serviceID, ip, rr.RequestID, rr.FinishedAtUnix, rr.Status)
		if !s.markGatewaySeen(fp, now) {
			continue
		}
		s.recordGatewayAccepted(nodeID, serviceID, ip, finished, rr.Status, rr.PromptTokens, rr.CompletionTokens, true, now)
	}
	// 2. client_ips 最新快照：每 IP 高水位增量（绝不整体重复累加）。
	hwBase := aiStatsKey(nodeID, serviceID) + "|gw"
	for _, cip := range gw.ClientIPs {
		ip := strings.TrimSpace(cip.IP)
		if ip == "" || net.ParseIP(ip) == nil {
			continue
		}
		hwKey := hwBase + "|" + ip
		s.mu.Lock()
		prev := s.gwHighWater[hwKey]
		s.mu.Unlock()
		delta := aiIPBucketCounts{
			Requests:         cip.Requests - prev.Requests,
			Errors:           cip.Errors - prev.Errors,
			PromptTokens:     cip.PromptTokens - prev.PromptTokens,
			CompletionTokens: cip.CompletionTokens - prev.CompletionTokens,
		}
		if delta.Requests < 0 {
			delta.Requests = 0
		}
		if delta.Errors < 0 {
			delta.Errors = 0
		}
		if delta.PromptTokens < 0 {
			delta.PromptTokens = 0
		}
		if delta.CompletionTokens < 0 {
			delta.CompletionTokens = 0
		}
		s.mu.Lock()
		s.gwHighWater[hwKey] = aiIPBucketCounts{
			Requests:         maxU64(prev.Requests, cip.Requests),
			Errors:           maxU64(prev.Errors, cip.Errors),
			PromptTokens:     maxU64(prev.PromptTokens, cip.PromptTokens),
			CompletionTokens: maxU64(prev.CompletionTokens, cip.CompletionTokens),
		}
		s.mu.Unlock()
		if delta.Requests == 0 && delta.Errors == 0 && delta.PromptTokens == 0 && delta.CompletionTokens == 0 {
			continue // 聚合无变化：保留上次观察，不虚构新请求。
		}
		s.recordGatewayDelta(nodeID, serviceID, ip, delta, now.Unix(), true, now)
	}
}

func maxU64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}
