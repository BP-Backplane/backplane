package master

// S2 网关上报摄取（source=gateway）。
//
// AIMonitor.pollSingleNode 在每次成功采集后调用 ingestGatewaySnapshots：
//   - 新 Agent（AIGatewayMonitor.IPObservations 非空）：逐条观察按
//     (节点, 服务, request ID, 完成时间) 指纹去重，接受后以单事务提交
//     （去重指纹 + 计数 + 桶 + LastSeen + 代际，P1-06），记入持久化序列
//     （精确计数，approximate=false；缺 request ID 或完成时间顶替时
//     approximate=true）。同一快照重复 100 次轮询不放大计数；
//     队列滚动 [A,B,C]→[B,C,D] 只新增 D 一条。
//   - 旧 Agent（无 ip_observations）：整次轮询单一事务提交（P1-06）：recent_requests
//     按同指纹去重并按 IP 合计新接受记录；client_ips 作为独立跟踪的最新快照按
//     每 IP 高水位估计增量，聚合增量先扣除 recent_requests 已覆盖部分（P1-04：
//     绝不把重叠 recent 样本与完整网关聚合整体相加）。聚合增量中无指纹代表的
//     部分累加进持久化迁移边界 gw_agg_boundary（P1-04：升级精确归因时首批观察
//     逐条对账，聚合覆盖超出 recent 覆盖也不重计）。高水位转移与计数变更同锁
//     原子完成，且随文档持久化（重启不丢估计边界）。结果行标记 approximate=true。
//     高水位受全局上限与过期裁剪，且随对应序列淘汰（R2-P1-02）。
//
// 高水位增量语义（P1-05，先比较后相减，uint64 永不回绕）：
//   - 字段 cur >= prev：增量 = cur - prev；
//   - 字段 cur < prev（滚动队列缩水）：该字段增量 0，高水位保留旧值；
//   - 全字段归零（计数器重置）：高水位归零，其后整个聚合重新计为新流量；
//   - 聚合无变化：零增量，保留上次观察不虚构新请求。
//
// 校验：忽略非法 IP、负 token 数、不合理时间戳（<=0 或超过 now+300s）。
// 去重指纹只以哈希形式持久化（gateway_seen，附收录时间），不存原始 request ID / 负载。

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
		// R21-P1-08：规范形态入库（序列键/指纹同口径，展开 IPv6 与压缩形态
		// 的同一 request ID 重放去重成立）。
		ip := aiIPNormalizeIP(o.ClientIP)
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
		// R22-P1-12：fmt < 9 文档持久化的旧 V2 格式指纹（状态码无条件计入）兼容
		// 期继续参与去重。
		fpPreStatus := aiGatewayFingerprintPreStatus(nodeID, serviceID, ip, o.RequestID, o.FinishedAtUnix, o.Status)
		// R3-P1-02：同时计算旧格式（%.0f）指纹，升级后旧收录指纹仍参与去重。
		fpLegacy := aiGatewayFingerprintV1(nodeID, serviceID, ip, o.RequestID, o.FinishedAtUnix, o.Status)
		// 缺 request ID 用秒级 best-effort 指纹、完成时间缺失被开始时间顶替：
		// 均为估算归因，标记 approximate（P1-06）。
		approx := strings.TrimSpace(o.RequestID) == "" || o.Approximate
		d := aiIPBucketCounts{
			Requests:         1,
			Errors:           boolToU64(o.Status >= 400),
			PromptTokens:     uint64(max64(int64(o.PromptTokens), 0)),
			CompletionTokens: uint64(max64(int64(o.CompletionTokens), 0)),
		}
		if s.acceptGatewayObsTx(nodeID, serviceID, ip, fp, fpPreStatus, fpLegacy, d, finished, approx, now) {
			accepted++
		}
	}
}

// ingestGatewayLegacy 旧 Agent 回退路径：整次轮询（recent_requests 去重、
// client_ips 高水位增量与重叠对账、迁移边界、计数、代际）作为单一事务提交
// （P1-06），语义与增量规则见 ingestGatewayLegacyTx。
func (s *aiIPStatsStore) ingestGatewayLegacy(nodeID, serviceID string, gw *protocol.AIGatewayMonitor, now time.Time) {
	s.ingestGatewayLegacyTx(nodeID, serviceID, gw, now)
}

func maxU64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}
