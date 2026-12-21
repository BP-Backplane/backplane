package master

// S2 per-IP 统计存储：来源区分（proxy / gateway）+ 滚动窗口 + 版本化持久化。
//
// 数据模型：
//   - 存储身份 aiIPSeriesKey{NodeID, ServiceID, Source, IP}：同一地址被代理与网关
//     同时观察时各记一行（无端到端请求标识可跨来源去重，合并计数为观察数）。
//   - 每条序列保留 lifetime 累计量 + 稀疏分钟桶（24h）+ 稀疏小时桶（7d），窗口
//     查询按桶求和；legacy 导入序列无桶（不伪造历史分布），窗口结果标记 partial。
//   - 网关去重指纹（gateway_seen）：有界、24h 保留，持久化只存哈希（不存原始
//     request ID / 推理负载）。
//
// 持久化采用与 aiHistoryStore 相同的代际（generation）模式：变更递增 gen，锁内
// 复制不可变快照，锁外序列化 + writeFileAtomic；persistMu 串行化物理写入；写盘
// 成功且 gen 未变才清 dirty，失败保留 dirty 待下轮重试。每 30s 或每 50 次接受
// 的观察强制落盘（低流量安装也必须有真实周期 flush）。Close 停 ticker、join
// 在途写盘后做最终同步落盘。

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	maxAIIPStatsPerService = 10000            // 每 (节点,服务,来源) 最多保留的 IP 条数
	aiIPStatsFlushEvery    = 50               // 每 N 次接受的记账强制落一次盘
	aiIPStatsPersistEvery  = 30 * time.Second // 周期 flush 间隔
	aiIPStatsFile          = "ai-ip-stats.json"

	aiIPMinuteRetentionSec    = 24 * 3600     // 分钟桶保留 24h
	aiIPHourRetentionSec      = 7 * 24 * 3600 // 小时桶保留 7d
	maxAIGatewaySeen          = 100_000       // 去重指纹硬上限
	aiGatewaySeenRetentionSec = 24 * 3600     // 去重指纹保留 24h
	maxAISeriesTotal          = 200_000       // 全局序列上限（跨服务）
	maxAIGatewayObsPerPoll    = 128           // 单次 ingest 观察数上限（防御性）
	// R2-P1-02：旧 Agent 高水位估计器的全局上限与过期策略（与小时桶保留期一致），
	// 估计器生命周期绑定序列生命周期（序列淘汰即删除对应高水位/聚合边界）。
	maxAIGatewayHighWater   = 100_000
	aiGatewayHWRetentionSec = 7 * 24 * 3600
	// P1-04（R3）：聚合-only 迁移边界的时间界限。仅完成时间不晚于边界记录时间
	// （CreatedAt，随每次旧版轮询刷新）且在回看窗口内的精确观察可对账；更晚完成
	// 的观察是真正的新流量，不得消耗历史覆盖。
	aiGatewayAggBoundaryReconcileWindowSec = 7 * 24 * 3600
	// R3-P1-02：去重指纹格式版本。V1 = 完成时间 %.0f 取整（PR #177 之前），
	// V2（当前）= %g 全精度。持久化条目 "指纹|收录时间" 为 V2，"指纹|收录时间|1"
	// 为 V1 兼容条目（有界过渡：随 24h 保留期过期）。V1 兼容集合只收录升级前
	// 以旧格式持久化的历史条目：命中即消费删除，新接受的 V2 观察不再写入。
	aiGatewaySeenFmtV1 = 1
	// R3-P1-02（R5/R6/R7/R8/R9）：文档格式版本（gw_seen_fmt）。2 = 8c7dac1/9215ad9
	// 文档：无标记条目为 V2；"|1" 条目存在来源歧义——既可能是 8c7dac1 对每条 V2
	// 观察双写的合成 V1 指纹（H_v1|T 与 H_v2|T：不同哈希、收录时间同秒 T），也
	// 可能是自 1522689（#177 之前，%.0f 取整指纹）文档经 Round-5 携带而来的真正
	// 历史 V1 条目（H1）。9215ad9 的加载把无标记 V1 条目同时写入 gatewaySeenV1
	// 与 gatewaySeen，其写盘序列化两个 map：1522689 真正历史 V1 成为 H1|T（无标记）
	// + H1|T|1（标记）双生；8c7dac1 合成 H1|T|1 亦被 9215ad9 复制出同哈希无标记
	// 孪生 H1|T。迁移按收录秒的孤立 V2 哈希判定（R9）：秒 T 存在自身无 "|1" 孪生
	// 的无标记哈希 H_v2 时，H_i|T|1 为 8c7dac1 合成双写（与独立 V2 条目 H_v2 配对，
	// 同哈希孪生只是 9215ad9 的复制，不能证明真实来源），丢弃（真实去重由其 V2
	// 条目承担）；秒 T 全部无标记哈希都有各自的 "|1" 孪生（1522689 真正历史批次：
	// 单次轮询的 H1、H2 各自双写，H1|T + H1|T|1 + H2|T + H2|T|1）时全部保留。
	// R11 孤立秒歧义修正：秒 T 存在孤立无标记哈希（自身无 "|1" 孪生）时，该秒
	// 全部 "|1" 候选的来源不可逐哈希重建——既可能是 8c7dac1 合成双写（H_i|T|1
	// 与独立 V2 条目 H_v2|T 配对），也可能是 9215ad9/e897098 部分消费后残留的
	// 真正兼容条目（H_A|T + H_B|T + H_B|T|1 + V2_A|U）；全局更晚秒 V2 条目不能
	// 证明任何具体候选（无关节点/服务/IP 的 V2_X|U 同样满足 U > T，R11），故全部
	// 丢弃该秒 "|1" 候选（保守记账：宁可重放去重损失，不可误拒新观察）并对网关
	// 序列显式保留 Approximate 不确定性。残余歧义（真正 V1 收录秒恰与无 "|1"
	// 孪生的无关 V2 条目碰撞）保守接受丢弃：最多损失该条 #177 前观察的重放去重。
	// 不可恢复歧义（fmt <= 4）：09356e3 中间重写（fmt=5）已永久丢失候选，新
	// 分类器无法从重写后文档恢复缺席证据。兼容集合命中即消费、随 24h 保留期
	// 有界淘汰。
	// 3 = 8c7dac1..b2aab1d 文档："|1" 条目为真正的历史 V1 条目（自 #177 之前
	// 文档加载，保留期内参与兼容去重），无歧义。
	// 4 = e897098..ba4b48c 文档：同 3；另随序列持久化 GwBaselineLost（R2-P1-02）。
	// e897098 的同哈希孪生判定可把 8c7dac1 合成 H1|T|1 保留为真正（9215ad9 已复制
	// 出无标记孪生 H1|T），加载时按 fmt==2 同一孤立 V2 哈希检查处理（R3-P1-02/R9）。
	// 5 = 5815697 文档：同 4，但该版本加载器以 maxV2Second > 收录秒 T 判定孤立秒
	// "|1" 候选为"被部分消费的真正兼容条目"并保留（含 8c7dac1 合成双写被 9215ad9
	// 复制出无标记孪生后的情形），随 fmt=5 文档序列化保留。R13 反例 C：5815697 的
	// 重复收录时间刷新（R10-P1-02 同款）可把观察的 V2 配对秒从 T 移到更晚秒 V
	// （V2_A|T -> V2_A|V），同秒孤立检查因 H_A|T 存在同哈希 "|1" 孪生而失效，合成
	// 候选被保留并压制亚秒区分的 B。R14 反例 D/真正兼容记录：fmt=5 与 fb292c1 旧
	// fmt=6 文档盘上不可区分，按候选逐条判定（R15 反例 E，见 aiGatewaySeenFmtLegacySix
	// 与下方 gwV1AmbiguousDropped 注释）：候选收录秒 T 存在孤立无标记哈希（合成
	// 双写同秒配对），或严格晚于 T 的孤立秒 >= 2（候选自身观察的 V2 指纹被刷新到
	// 更晚秒 V2_A|V，另有无关 V2_X|U）-> 来源歧义/已改写，丢弃并标 Approximate；
	// 晚秒孤立秒 <= 1 且同秒无孤立（真正 V1 携带，如 1522689 链路经 5815697/
	// fb292c1/73a0e3c：H_A|T + H_A|T|1，至多一条无关 V2_X|U）-> 保留，重放历史
	// 观察经 V1 兼容集合继续去重（lifetime 1）。
	// 6 = fb292c1..73a0e3c 文档（aiGatewaySeenFmtCurrent=6 时代）：同 4；"|1" 条目为
	// 盘上不可区分的混合来源——fb292c1 加载 fmt=5 文档按当时的孤立秒检查保留了同哈希
	// 孪生的合成候选（V2_A 刷新到更晚秒后孤立检查失效），73a0e3c 自身写出的则是真正
	// 历史 V1 携带。R14 反例 D：与 fmt=5 同一逐候选判定。
	// 7 = 7aa4fa3..6dc1d50（R15）文档：同 4；"|1" 条目全部来自真正历史 V1 携带
	// （当时代码不双写合成条目），无需同秒检查；但 7aa4fa3 的 recent-only 接受
	// 不推进活动高水位（R15 反例 L 修复前），Top-32 省略期间落盘的 fmt=7 文档
	// 可携带陈旧高水位（gwHighWater < 序列 lifetime）。fmt < 4 的升级前文档加载
	// 时执行保守估算器丢失标记（见 loadDoc）。
	// 8 = R22 前当前文档：同 7；另 R2-P1-02（R16 反例 M）起 recent-only 接受逐条推进
	// 活动高水位（ingestGatewayLegacyTx），加载 fmt < 8 文档时对陈旧高水位/淘汰
	// 基线按序列 lifetime 对账，聚合重进 Top-32 不重复计入已接受观察。
	// 9 = 当前文档（R22-P1-09/R22-P1-12）：V2 指纹在有 request ID 时不再把状态码
	// 计入哈希输入（请求身份 = 节点+服务+request ID+完成时间，spec §2.4 /
	// README 去重契约），旧 V2 格式（无条件含状态码）经兼容集合过渡去重；
	// fmt < 9 文档中以非规范 IP 字符串（展开 IPv6 等）持久化的序列，其指纹以
	// 原始 IP 串哈希，无原始 request ID 不可重哈希，加载时标记
	// GwLegacyAggregate + Approximate 并播种 count-only 对账边界。
	//
	// 不可恢复歧义（fmt <= 5）的记账保证（R12/R3-P1-02）：09356e3 中间重写（fmt=5）
	// 与 5815697 的 maxV2Second 保留判定已永久改写候选集合，新分类器无法从重写后
	// 文档恢复缺席证据。对秒 T 存在孤立无标记哈希的 fmt <= 5 文档，接受以下保证：
	// 该秒全部 "|1" 候选丢弃（含真正历史条目，保守记账宁可接受重放去重损失），
	// 网关序列标 Approximate=true；优先保证亚秒区分的独立新观察不被合成孪生误拒
	// （lifetime 正确增长），而非维持不可重建的兼容去重。
	aiGatewaySeenFmtDualWrite = 2
	aiGatewaySeenFmtRewritten = 4
	// aiGatewaySeenFmtRetainedSynthetic = 5815697 落盘文档：孤立秒 "|1" 候选被
	// maxV2Second 启发式保留（可能为 8c7dac1 合成双写），升级时按 fmt 2/4 同一
	// 孤立秒规则处理。
	aiGatewaySeenFmtRetainedSynthetic = 5
	// aiGatewaySeenFmtLegacySix = fb292c1..73a0e3c（aiGatewaySeenFmtCurrent=6 时代）
	// 落盘文档（R14 反例 D）：与 5815697 保留的合成候选盘上不可区分（fb292c1 保留
	// 同哈希孪生的合成候选并写出 fmt=6），与 fmt=5 同一逐候选判定（R15 反例 E：
	// 无关 V2 指纹不作废真正 V1 携带）。
	aiGatewaySeenFmtLegacySix = 6
	aiGatewaySeenFmtCurrent   = 9
	// P1-04（R4）：单 IP 聚合迁移边界队列的条目上限（同分钟合并后仍超限即
	// FIFO 丢弃最旧桶贡献并标记序列近似）。
	aiGatewayAggBoundaryMaxEntries = 64
)

// aiIPStatsDefaultLogger 是 aiIPStatsStore 启动加载失败等 best-effort 错误的日志
// 输出点（R12-P1-01），与 auditDefaultLogger 同款包级默认。
var aiIPStatsDefaultLogger = log.Default()

func aiIPStatsWarnf(format string, args ...any) {
	aiIPStatsDefaultLogger.Printf("ai-ip-stats warning: "+format, args...)
}

// aiIPSeriesKey 是序列的存储身份（S2 §2.3）。
type aiIPSeriesKey struct {
	NodeID    string
	ServiceID string
	Source    string
	IP        string
}

// aiIPBucketCounts 是一个稀疏时间桶内的计数。
type aiIPBucketCounts struct {
	Requests         uint64 `json:"r"`
	Errors           uint64 `json:"e,omitempty"`
	PromptTokens     uint64 `json:"pt,omitempty"`
	CompletionTokens uint64 `json:"ct,omitempty"`
}

// aiIPSeries 是一条 (节点, 服务, 来源, IP) 序列。
type aiIPSeries struct {
	Requests         uint64
	Errors           uint64
	PromptTokens     uint64
	CompletionTokens uint64
	LastSeen         int64
	Approximate      bool
	// Legacy 标记由旧版 ai-ip-stats.json 导入的序列：只有 lifetime 总量，无桶
	// 覆盖（不从 last_seen_unix 伪造分钟桶），窗口查询结果须标 partial。
	Legacy    bool
	Minute    map[int64]aiIPBucketCounts // 稀疏分钟桶（键 = 分钟起点 unix 秒）
	Hour      map[int64]aiIPBucketCounts // 稀疏小时桶（键 = 小时起点 unix 秒）
	UpdatedAt int64
	// GwBaselineLost（R2-P1-02/R6）：该网关序列的高水位估计器已丢失（过期/上限
	// 裁剪）且淘汰基线也因全局上限裁剪被删除（序列仍存活）。下一次聚合轮询在
	// 无任何估计器/基线可用时以当前聚合保守重建基线（增量 0），不得把整个聚合
	// 重放为新流量。随文档持久化。
	GwBaselineLost bool
	// GwPreciseLostBaseline（R13-P1-01）：精确-only 序列（lifetime 全部来自指纹化
	// 精确观察，无历史未指纹聚合流量）的回退淘汰基线（gwEvictedBaseline 播种）被
	// 全局上限裁剪且序列仍存活。与 GwBaselineLost 区分：不存在历史未指纹聚合请求，
	// 后续精确观察不得创建 count-only 对账预算（同秒区分的独立观察会被预算吞掉），
	// 正常计数；旧版聚合在无估计器/基线可用时经前置 pass 保守重建基线（增量 0）。
	// 随文档持久化。
	GwPreciseLostBaseline bool
	// GwLegacyAggregate（R13-P1-01/R14 反例 K）：该网关序列的 lifetime 含历史未指纹
	// 聚合流量（旧版聚合增量、聚合迁移边界对账或 fmt < 4 升级前文档的保守补标）。
	// 独立的记账来源标记，与 Approximate 置信指示分离：回退基线裁剪的来源分类、
	// 启动加载的淘汰基线播种跳过条件均以此为准（Approximate 还会被 recent 回退路径、
	// 歧义标记等置位，不能证明存在聚合历史）。随文档持久化。
	GwLegacyAggregate bool
}

type aiIPStatEntry struct {
	Requests uint64 `json:"requests"`
	LastSeen int64  `json:"last_seen_unix"`
}

// aiIPStatsFileDoc 是 ai-ip-stats.json 的版本化文档。Services 保留旧版结构
// （serviceKey -> ip -> entry，proxy lifetime），Series 为 S2 全量序列，
// GatewaySeen 为去重指纹哈希列表（每项 "指纹|收录时间unix秒"，旧版纯哈希项
// 加载时以当前时间补录），GatewayHighWater 为旧 Agent client_ips 快照的每 IP
// 高水位（P1-04：跨重启持久化，估计边界不丢失；附更新时间用于 R2-P1-02 的
// 过期/上限裁剪），GwAggBoundary 为聚合-only 记账的迁移边界（P1-04：每个
// (node,service,ip) 尚未被任何指纹代表的聚合请求数，按聚合增量落入的分钟/小时
// 桶分别记录（同键多条），精确批次到达时逐条对账），GwEvictedBaseline 为被
// 上限/过期裁剪的存活高水位条目的最后观测总量（R2-P1-02：未变化的后续聚合
// 不得整体重放为新流量）。
type aiIPStatsFileDoc struct {
	Version   int   `json:"version,omitempty"`
	Generated int64 `json:"generated_unix,omitempty"`
	// GatewaySeenFmt 为 gateway_seen 条目格式版本（R3-P1-02）：9 = 当前（无标记
	// 条目为 V2 指纹，有 request ID 时指纹不含状态码，R22-P1-12；"|1" 条目为
	// 真正的历史 V1；且已知随序列持久化
	// GwBaselineLost/GwLegacyAggregate；recent-only 接受逐条推进活动高水位，
	// 见 aiGatewaySeenFmtCurrent）；8 = R22 前文档（同 9 的指纹语义但 V2 指纹
	// 无条件含状态码，重放经旧格式兼容集合去重）；7 = 7aa4fa3..6dc1d50 文档（同 8 的指纹语义，
	// 但 7aa4fa3 的 recent-only 接受不推进活动高水位，加载时按序列 lifetime 对账
	// 陈旧高水位，见 R2-P1-02/R16 反例 M）；6 = fb292c1..73a0e3c 文档（"|1" 条目为
	// fb292c1 保留的合成候选与真正历史 V1 的盘上不可区分混合，与 5 同一真正 V2
	// 指纹存在性判定，见 aiGatewaySeenFmtLegacySix）；5 = 5815697 文档（孤立秒
	// "|1" 候选被 maxV2Second 启发式保留，同上判定，见 aiGatewaySeenFmtRetainedSynthetic）；
	// 4 = e897098..ba4b48c 文档（"|1" 条目可能为 e897098 孪生
	// 判定保留的 8c7dac1 合成双写，加载按同秒孤立 V2 哈希检查处理）；3 = 同 4 但
	// 无 GwBaselineLost 持久化保证；2 = 8c7dac1/
	// 9215ad9 文档（"|1" 条目来源歧义：收录秒存在自身无 "|1" 孪生的无标记 V2
	// 哈希者判定为 8c7dac1 合成双写并丢弃，否则保留，见 aiGatewaySeenFmtDualWrite
	// 注释）；缺省/1 = 旧文档（无标记条目为 V1 %.0f 格式指纹，加载进兼容去重集合）。
	GatewaySeenFmt    int                                 `json:"gw_seen_fmt,omitempty"`
	Services          map[string]map[string]aiIPStatEntry `json:"services,omitempty"`
	Series            []aiIPSeriesPersist                 `json:"series,omitempty"`
	GatewaySeen       []string                            `json:"gateway_seen,omitempty"`
	GatewayHighWater  []aiIPHighWaterPersist              `json:"gw_high_water,omitempty"`
	GwEvictedBaseline []aiIPHighWaterPersist              `json:"gw_evicted_baseline,omitempty"`
	GwAggBoundary     []aiIPAggBoundaryPersist            `json:"gw_agg_boundary,omitempty"`
}

type aiIPHighWaterPersist struct {
	Key              string `json:"k"`
	Requests         uint64 `json:"r"`
	Errors           uint64 `json:"e,omitempty"`
	PromptTokens     uint64 `json:"pt,omitempty"`
	CompletionTokens uint64 `json:"ct,omitempty"`
	UpdatedAt        int64  `json:"u,omitempty"`
}

type aiIPAggBoundaryPersist struct {
	Key              string `json:"k"`
	Count            uint64 `json:"c"`
	Errors           uint64 `json:"e,omitempty"`
	PromptTokens     uint64 `json:"pt,omitempty"`
	CompletionTokens uint64 `json:"ct,omitempty"`
	MinuteAt         int64  `json:"m,omitempty"`
	HourAt           int64  `json:"h,omitempty"`
	CreatedAt        int64  `json:"t,omitempty"`
}

// aiGatewayAggBoundaryEntry 是单 IP 聚合-only 记账迁移边界中的一个桶贡献条目
// （P1-04/R4）：一批聚合增量落入的稀疏桶位置（MinuteAt/HourAt = 旧版轮询摄取
// 时刻）、边界记录时间（CreatedAt，时间界限用）与该桶的聚合请求数及同批错误/
// token 贡献。同一 (node,service,ip) 的多个聚合桶各自成条（仅同分钟条目合并），
// 对账时按条精确扣减，滚动窗口不重计。
type aiGatewayAggBoundaryEntry struct {
	Count            uint64
	Errors           uint64
	PromptTokens     uint64
	CompletionTokens uint64
	MinuteAt         int64
	HourAt           int64
	CreatedAt        int64
	// LegacyCountOnly 标记来自实际 f194b78 升级的 count-only 边界（仅 Count，
	// 无桶元数据）：桶位置无法重建，聚合贡献已覆盖对应滚动窗口，消费时观察
	// 自身的桶贡献不再重复计入。
	LegacyCountOnly bool
}

// aiGatewayHWEntry 是内存中的高水位条目：计数 + 最近更新时间（R2-P1-02：
// 估计器保留期与全局上限按更新时间裁剪）。
type aiGatewayHWEntry struct {
	Counts    aiIPBucketCounts
	UpdatedAt int64
}

type aiIPSeriesPersist struct {
	NodeID           string `json:"node_id"`
	ServiceID        string `json:"service_id"`
	Source           string `json:"source"`
	IP               string `json:"ip"`
	Requests         uint64 `json:"requests"`
	Errors           uint64 `json:"errors,omitempty"`
	PromptTokens     uint64 `json:"prompt_tokens,omitempty"`
	CompletionTokens uint64 `json:"completion_tokens,omitempty"`
	LastSeen         int64  `json:"last_seen_unix"`
	Approximate      bool   `json:"approximate,omitempty"`
	Legacy           bool   `json:"legacy,omitempty"`
	GwBaselineLost   bool   `json:"gw_baseline_lost,omitempty"`
	// GwPreciseLostBaseline（R13-P1-01）：精确-only 序列回退淘汰基线被上限裁剪的
	// 序列级标记（与 GwBaselineLost 的历史聚合语义区分），随文档持久化。
	GwPreciseLostBaseline bool `json:"gw_precise_lost_baseline,omitempty"`
	// GwLegacyAggregate（R13-P1-01/R14 反例 K）：lifetime 含历史未指纹聚合流量的
	// 独立记账来源标记（与 Approximate 置信指示分离），随文档持久化。
	GwLegacyAggregate bool                       `json:"gw_legacy_aggregate,omitempty"`
	Minute            map[int64]aiIPBucketCounts `json:"min,omitempty"`
	Hour              map[int64]aiIPBucketCounts `json:"hour,omitempty"`
}

// aiIPWriters 跟踪在途异步落盘 goroutine（Flush 先等待它们结束再同步写）。
// 不用 sync.WaitGroup：Wait 与并发 Add 在计数归零后复用会触发竞态（Add 必须
// happens-before Wait），通道方案在任意并发序下安全。
type aiIPWriters struct {
	mu sync.Mutex
	n  int
	ch chan struct{}
}

func (w *aiIPWriters) add() {
	w.mu.Lock()
	w.n++
	if w.n == 1 {
		w.ch = make(chan struct{})
	}
	w.mu.Unlock()
}

func (w *aiIPWriters) done() {
	w.mu.Lock()
	w.n--
	if w.n == 0 && w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
	w.mu.Unlock()
}

func (w *aiIPWriters) wait() {
	w.mu.Lock()
	ch := w.ch
	w.mu.Unlock()
	if ch != nil {
		<-ch
	}
}

// aiIPStatsStore 是 per-IP 计数的内存 + 磁盘存储（挂在 Server.aiIPStats）。
type aiIPStatsStore struct {
	mu        sync.Mutex
	persistMu sync.Mutex
	writers   aiIPWriters
	path      string
	data      map[aiIPSeriesKey]*aiIPSeries
	// gatewaySeen 去重指纹 -> 收录时间（unix 秒）。gatewaySeenV1 为旧格式
	// （%.0f 取整完成时间）指纹的兼容去重集合（R3-P1-02：只收录升级前以旧格式
	// 持久化的历史条目，命中即消费删除，随 24h 过期有界淘汰；新接受的 V2 观察
	// 不写入，避免同秒取整误判亚秒级不同的观察）。
	gatewaySeen   map[string]int64
	gatewaySeenV1 map[string]int64
	// gwHighWater 旧版 Agent 网关 client_ips 快照的每 IP 高水位（随文档持久化，
	// 重启后估计边界保留；缺失时由首次快照重新初始化，不会重复累计）。
	// 键 = serviceKey|gw|ip。R2-P1-02：带更新时间，受全局上限与过期裁剪，
	// 并随对应序列淘汰。
	gwHighWater map[string]aiGatewayHWEntry
	// gwEvictedBaseline 被上限/过期裁剪（对应序列仍存活）的高水位条目的最后
	// 观测总量（R2-P1-02/R4）：估计器丢失后未变化的后续聚合以该基线为 prev，
	// 不整体重放为新流量；只有真正的计数器归零/缩水才重置基线。随文档持久化，
	// 绑定存活序列生命周期（每次裁剪刷新保留时间，序列淘汰即删除），受全局上限
	// 裁剪。键同 gwHighWater。
	gwEvictedBaseline map[string]aiGatewayHWEntry
	// gwAggBoundary 聚合-only 记账的迁移边界（P1-04）：键同 gwHighWater，值为
	// 按聚合增量落入的分钟桶分条的 FIFO 队列（同分钟条目合并，见
	// aiGatewayAggBoundaryEntry）。精确观察批次每条新接受观察对账一条，耗尽
	// 即删；随文档持久化。
	gwAggBoundary map[string][]aiGatewayAggBoundaryEntry
	dirty         bool
	flushing      bool
	gen           uint64
	lastSave      time.Time
	unsavedReqs   int
	legacyLoad    bool
	// loadFailed（R12-P1-01）：启动加载已存在的 ai-ip-stats.json 失败（读取错误或
	// JSON 解码错误；首次运行文件缺席不算）。置 true 后周期 flush 与 Close 拒绝
	// 覆盖既有文件（audit_store eventsLoadFailed 同语义）：内存中的空/部分状态
	// 不得原子替换历史文档，原始盘上字节保留待事后恢复。
	loadFailed bool
	closed     bool
	tickerDone chan struct{}
	tickerWG   sync.WaitGroup
}

func newAIIPStatsStore(dataDir string) *aiIPStatsStore {
	st := &aiIPStatsStore{
		data:              make(map[aiIPSeriesKey]*aiIPSeries),
		gatewaySeen:       make(map[string]int64),
		gatewaySeenV1:     make(map[string]int64),
		gwHighWater:       make(map[string]aiGatewayHWEntry),
		gwEvictedBaseline: make(map[string]aiGatewayHWEntry),
		gwAggBoundary:     make(map[string][]aiGatewayAggBoundaryEntry),
		tickerDone:        make(chan struct{}),
	}
	if dataDir != "" {
		st.path = filepath.Join(dataDir, aiIPStatsFile)
		st.load()
		st.tickerWG.Add(1)
		go st.tickerLoop()
	}
	return st
}

// tickerLoop 周期强制 flush：低流量安装没有后续请求触发持久化时，30s 一次的
// 真实周期落盘保证已接受的记账不丢。
func (s *aiIPStatsStore) tickerLoop() {
	defer s.tickerWG.Done()
	t := time.NewTicker(aiIPStatsPersistEvery)
	defer t.Stop()
	for {
		select {
		case <-s.tickerDone:
			return
		case <-t.C:
			s.persistLocked(true)
		}
	}
}

func (s *aiIPStatsStore) load() {
	s.loadDoc()
	// R2-P1-02（R3）：加载历史状态即执行保留期裁剪与全局上限（过期/超限的
	// 估计器与指纹不随重启存活；超限高水位裁剪同步标记幸存序列估算不完整）。
	s.trimExpiredLocked(time.Now())
}

func (s *aiIPStatsStore) loadDoc() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return // 首次运行文件缺席：正常空库。
		}
		// R12-P1-01：真实读取失败（权限/IO）：保留既有文件，拒绝后续落盘覆盖。
		s.loadFailed = true
		aiIPStatsWarnf("failed to read %s: %v", s.path, err)
		return
	}
	var doc aiIPStatsFileDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		// R12-P1-01：不可解码文档：原始字节（诊断与恢复证据）保留，拒绝覆盖。
		s.loadFailed = true
		aiIPStatsWarnf("failed to parse %s: %v", s.path, err)
		return
	}
	now := time.Now().Unix()
	// R3-P1-02（R6）：两遍解析。第一遍收集 V2 条目（按收录秒分组哈希集合）与
	// "|1" 候选；第二遍按文档格式版本应用迁移策略（见 aiGatewaySeenFmtDualWrite
	// 注释）。
	type seenCandidate struct {
		fp string
		ts int64
	}
	var v1Candidates []seenCandidate
	// R3-P1-02（R8/R9）：按收录秒分组的无标记 V2 哈希集合。9215ad9 把 8c7dac1
	// 的合成 H_v1|T|1 复制进 gatewaySeen 并序列化为同哈希无标记孪生（H1|T +
	// H1|T|1），同哈希孪生不能证明真实来源；fmt==2/4 歧义迁移以"同秒存在自身无
	// "|1" 孪生的无标记哈希"判定合成双写（见下方候选循环）。
	v2HashesAtSecond := make(map[int64]map[string]struct{})
	// v2Only：无标记 V2 指纹 -> 收录秒（R3-P1-02/R16 反例 F/G 逐候选来源判定用：
	// 候选自身观察的 V2 指纹被 5815697/fb292c1 重复收录刷新到更晚秒后，经指纹
	// 重导出与候选配对，判定 8c7dac1 合成双写）。
	v2Only := make(map[string]int64)
	for _, entry := range doc.GatewaySeen {
		if entry == "" {
			continue
		}
		// 条目格式 "指纹|收录时间"（V2）或 "指纹|收录时间|1"（V1 兼容，R3-P1-02）；
		// 纯哈希旧格式以加载时间补录。
		parts := strings.Split(entry, "|")
		fp := parts[0]
		ts := now
		fmtV := 2
		if doc.GatewaySeenFmt < 2 {
			fmtV = aiGatewaySeenFmtV1 // 旧文档无标记条目 = V1 格式。
		}
		if len(parts) >= 2 {
			if parsed, err := strconv.ParseInt(parts[1], 10, 64); err == nil && parsed > 0 {
				ts = parsed
			}
		}
		if len(parts) >= 3 {
			if v, err := strconv.Atoi(parts[2]); err == nil {
				fmtV = v
			}
		}
		if fp == "" {
			continue
		}
		if fmtV == aiGatewaySeenFmtV1 {
			v1Candidates = append(v1Candidates, seenCandidate{fp, ts})
			continue
		}
		s.gatewaySeen[fp] = ts
		v2Only[fp] = ts
		bySecond := v2HashesAtSecond[ts]
		if bySecond == nil {
			bySecond = make(map[string]struct{})
			v2HashesAtSecond[ts] = bySecond
		}
		bySecond[fp] = struct{}{}
	}
	// R3-P1-02（R9）：按收录秒分组的 "|1" 候选集合（同秒孤立 V2 检查用：秒 T 的
	// 无标记哈希自身是否也有 "|1" 孪生）。
	v1TwinAtSecond := make(map[int64]map[string]struct{})
	for _, c := range v1Candidates {
		m := v1TwinAtSecond[c.ts]
		if m == nil {
			m = make(map[string]struct{})
			v1TwinAtSecond[c.ts] = m
		}
		m[c.fp] = struct{}{}
	}
	// R3-P1-02（R17/R18 反例 F'）：孤立无标记 V2 指纹的最大收录秒。fmt <= 6 候选
	// 来源歧义判定用：存在严格晚于候选收录秒的孤立 V2 指纹即视为来源不可逐条重建
	// （候选自身观察的 V2 可能被刷新到更晚秒，或无关 V2 同秒/晚秒共存，无原始
	// request ID 不可区分），保守丢弃。孤立判定与 orphanSecond 同口径：同秒存在
	// "|1" 孪生的无标记条目只是 9215ad9 复制的真正 V1 孪生（纯 V1 携带 H|T +
	// H|T|1），不得计入——否则纯 V1 多轮轮询（T1 < T2）的晚秒孪生误杀早秒候选
	// （反例 F'：干净序列被标 Approximate，早秒兼容条目被丢弃）。
	var maxV2Second int64
	for fp, ts := range v2Only {
		if _, hasTwin := v1TwinAtSecond[ts][fp]; hasTwin {
			continue
		}
		if ts > maxV2Second {
			maxV2Second = ts
		}
	}
	// R10-P2-04：同秒孤立 V2 判定按收录秒一次算成（O(N)），该秒全部候选复用，
	// 不再对每个候选重复扫描同秒无标记哈希。
	orphanSecond := make(map[int64]bool)
	for ts, hashes := range v2HashesAtSecond {
		twins := v1TwinAtSecond[ts]
		for h := range hashes {
			if _, tw := twins[h]; !tw {
				orphanSecond[ts] = true
				break
			}
		}
	}
	// gwV1AmbiguousDropped：fmt==2/4 文档存在来源不可重建的孤立秒（秒 T 有孤立
	// 无标记哈希），或 fmt==5/6（5815697 / fb292c1..73a0e3c）文档候选来源被改写：
	// 该批 "|1" 候选丢弃，加载后对网关序列显式保留不确定性。
	// R14 反例 D：fmt=5 与 fb292c1..73a0e3c 旧 fmt=6 文档盘上不可区分（前驱写
	// fmt=6 时保留两个指纹 map），按候选逐条判定（R15 反例 E：不再以文档级
	// gwV2Genuine 一刀切——任何无关 V2 指纹不得作废全部真正 V1 兼容条目）：
	//   - 候选收录秒 T 存在孤立无标记哈希（自身无 "|1" 孪生）：8c7dac1 合成双写
	//     （与同秒独立 V2 条目配对），丢弃；
	//   - 否则以序列重导出候选的 V1/V2 指纹对，与任一更晚无标记 V2 指纹配对
	//     （R16 反例 F/G：候选自身观察的 V2 指纹被刷新到更晚秒 V2_A|V 即 8c7dac1
	//     合成双写，丢弃；真正 V1 携带 H_A|T + H_A|T|1 无 V2_A，或更晚 V2 全属
	//     无关节点/服务/IP，保留，重放经 V1 兼容集合去重，lifetime 1）。
	gwLegacyFmt := doc.GatewaySeenFmt == aiGatewaySeenFmtRetainedSynthetic || doc.GatewaySeenFmt == aiGatewaySeenFmtLegacySix
	gwV1AmbiguousDropped := false
	for _, c := range v1Candidates {
		if doc.GatewaySeenFmt == aiGatewaySeenFmtDualWrite || doc.GatewaySeenFmt == aiGatewaySeenFmtRewritten {
			// fmt==2/4 歧义迁移策略（R3-P1-02/R9/R10/R11/R12，同秒孤立 V2 哈希判定）：
			// 1) 秒 T 存在自身无 "|1" 孪生的无标记哈希 H_v2（孤立秒）：该秒全部
			//    "|1" 候选来源不可逐哈希重建——既可能是 8c7dac1 合成双写（H_i|T|1
			//    与独立 V2 条目 H_v2|T 配对；H_i 的同哈希无标记孪生只是 9215ad9
			//    的复制，不能证明真实来源），也可能是 9215ad9/e897098 部分消费后
			//    残留的真正兼容条目（H_A|T|1 在更晚秒 U 被消费并以 V2 登记，
			//    H_B|T|1 滞留 T）。FNV 哈希不携带来源信息，且全局更晚秒 V2 条目
			//    不能证明任何具体候选（R11：无关节点/服务/IP 的 V2_X|U 同样满足
			//    U > T，旧 maxV2Second 全局启发式因此移除）：全部丢弃该秒 "|1"
			//    候选（保守记账：宁可接受重放去重损失，不可让合成孪生误拒亚秒
			//    区分的新观察），置 gwV1AmbiguousDropped（加载后对网关序列显式
			//    保留 Approximate 不确定性）；
			// 2) 秒 T 全部无标记哈希都有各自的 "|1" 孪生：1522689 真正历史批次
			//    （单次轮询多条观察各自双写，H1|T + H1|T|1 + H2|T + H2|T|1），
			//    全部保留；
			// 3) 无同秒无标记哈希：自更旧文档携带的真正历史 V1，保留。
			if orphanSecond[c.ts] {
				gwV1AmbiguousDropped = true
				continue
			}
		}
		if gwLegacyFmt {
			// fmt=5 / fb292c1..73a0e3c fmt=6：逐候选判定（R17：无 request ID 时来源
			// 不可逐条重建，线性 O(N) 保守策略）。
			// 1) 候选收录秒 T 存在孤立无标记哈希（自身无 "|1" 孪生）：8c7dac1
			//    合成双写（与同秒独立 V2 条目配对），丢弃；
			// 2) 存在严格晚于 T 的无标记 V2 指纹（maxV2Second > T）：候选自身观察的
			//    V2 可能被 5815697/fb292c1 重复收录刷新到更晚秒 V（合成双写，反例
			//    G/G'），也可能更晚 V2 全属无关节点/服务/IP（真正 V1 携带，反例 F）。
			//    FNV 哈希不携带序列归属，无原始 request ID 时两者盘上不可区分，保守
			//    丢弃全部此类候选（宁可重放去重损失，不可让合成孪生误拒亚秒区分的
			//    新观察 B）；真正 V1 仅在无任何晚秒 V2 时保留（反例：纯 V1 携带）。
			if orphanSecond[c.ts] || maxV2Second > c.ts {
				gwV1AmbiguousDropped = true
				continue
			}
		}
		s.gatewaySeenV1[c.fp] = c.ts
		s.gatewaySeen[c.fp] = c.ts
	}
	for _, hw := range doc.GatewayHighWater {
		if hw.Key != "" {
			ts := hw.UpdatedAt
			if ts <= 0 {
				ts = now // 旧版无更新时间：以加载时间补录（R2-P1-02）。
			}
			// R21-P1-08：遗留文档高水位键的 IP 段规范化（非规范 IPv6 形态）。
			k := aiIPCanonicalHWKey(hw.Key)
			entry := aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: hw.Requests, Errors: hw.Errors,
					PromptTokens: hw.PromptTokens, CompletionTokens: hw.CompletionTokens,
				},
				UpdatedAt: ts,
			}
			if existing, ok := s.gwHighWater[k]; ok {
				// R23-P1-07：同一规范 IPv6 键在 fmt<9 文档中可能由不同拼写各自累计，
				// 加载时按不交集拼写累加计数并取较新更新时间，与 doc.Series 及
				// ingestGatewayLegacyTx 保持一致。
				existing.Counts.Requests += entry.Counts.Requests
				existing.Counts.Errors += entry.Counts.Errors
				existing.Counts.PromptTokens += entry.Counts.PromptTokens
				existing.Counts.CompletionTokens += entry.Counts.CompletionTokens
				if ts > existing.UpdatedAt {
					existing.UpdatedAt = ts
				}
				s.gwHighWater[k] = existing
				continue
			}
			s.gwHighWater[k] = entry
		}
	}
	for _, hw := range doc.GwEvictedBaseline {
		if hw.Key != "" {
			ts := hw.UpdatedAt
			if ts <= 0 {
				ts = now
			}
			// R21-P1-08：同上规范化淘汰基线键。
			k := aiIPCanonicalHWKey(hw.Key)
			entry := aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: hw.Requests, Errors: hw.Errors,
					PromptTokens: hw.PromptTokens, CompletionTokens: hw.CompletionTokens,
				},
				UpdatedAt: ts,
			}
			if existing, ok := s.gwEvictedBaseline[k]; ok {
				// R23-P1-07：同上，规范化碰撞时累加淘汰基线计数并取较新时间戳。
				existing.Counts.Requests += entry.Counts.Requests
				existing.Counts.Errors += entry.Counts.Errors
				existing.Counts.PromptTokens += entry.Counts.PromptTokens
				existing.Counts.CompletionTokens += entry.Counts.CompletionTokens
				if ts > existing.UpdatedAt {
					existing.UpdatedAt = ts
				}
				s.gwEvictedBaseline[k] = existing
				continue
			}
			s.gwEvictedBaseline[k] = entry
		}
	}
	for _, b := range doc.GwAggBoundary {
		if b.Key != "" && b.Count > 0 {
			createdAt := b.CreatedAt
			// 实际 f194b78 升级文档的边界只有 {k,c}：无桶元数据/记录时间，
			// 标记 count-only（P1-04/R4：消费时不重复计入滚动窗口）。
			legacyCountOnly := b.MinuteAt <= 0 || b.HourAt <= 0 || b.CreatedAt <= 0
			if createdAt <= 0 {
				createdAt = now // 以加载时间为时间界限。
			}
			// R21-P1-08：同上规范化迁移边界键（同键追加为同一队列）。
			bk := aiIPCanonicalHWKey(b.Key)
			s.gwAggBoundary[bk] = append(s.gwAggBoundary[bk], aiGatewayAggBoundaryEntry{
				Count: b.Count, Errors: b.Errors,
				PromptTokens: b.PromptTokens, CompletionTokens: b.CompletionTokens,
				MinuteAt: b.MinuteAt, HourAt: b.HourAt, CreatedAt: createdAt,
				LegacyCountOnly: legacyCountOnly,
			})
		}
	}
	if doc.Version >= 2 {
		// R22-P1-09：非规范持久化 IP 的序列（展开 IPv6 等）：fmt < 9 文档的 V2
		// 指纹以原始 IP 串哈希，序列键规范化后重放计算的是规范形态指纹，两者
		// 不匹配且无原始 request ID 不可重哈希。加载时标记聚合来源 + 近似并
		// 播种 count-only 对账边界（CreatedAt = LastSeen）：完成时间不晚于
		// LastSeen 的重放观察经边界对账（lifetime 保持，如 1 而非 2），晚于
		// LastSeen 的是真正新流量正常计数。
		nonCanonicalFP := make(map[aiIPSeriesKey]bool)
		for _, rec := range doc.Series {
			// R21-P1-08：序列键 IP 规范化（展开 IPv6 与压缩形态同键合并）。
			key := aiIPSeriesKey{NodeID: rec.NodeID, ServiceID: rec.ServiceID, Source: rec.Source, IP: aiIPNormalizeIP(rec.IP)}
			if key.IP == "" || rec.Requests == 0 {
				continue
			}
			if key.Source == protocol.AIIPSourceGateway && rec.IP != key.IP {
				nonCanonicalFP[key] = true
			}
			se := &aiIPSeries{
				Requests: rec.Requests, Errors: rec.Errors,
				PromptTokens: rec.PromptTokens, CompletionTokens: rec.CompletionTokens,
				LastSeen: rec.LastSeen, Approximate: rec.Approximate, Legacy: rec.Legacy,
				GwBaselineLost:        rec.GwBaselineLost,
				GwPreciseLostBaseline: rec.GwPreciseLostBaseline,
				GwLegacyAggregate:     rec.GwLegacyAggregate,
				Minute:                rec.Minute, Hour: rec.Hour, UpdatedAt: rec.LastSeen,
			}
			if se.Minute == nil {
				se.Minute = map[int64]aiIPBucketCounts{}
			}
			if se.Hour == nil {
				se.Hour = map[int64]aiIPBucketCounts{}
			}
			if existing, ok := s.data[key]; ok {
				aiIPMergeSeriesLocked(existing, se)
				continue
			}
			s.data[key] = se
		}
		// R22-P1-09：非规范 IP 序列的不可重哈希遗留指纹标记（见上方导入循环注释）。
		if doc.GatewaySeenFmt < aiGatewaySeenFmtCurrent {
			for key := range nonCanonicalFP {
				se := s.data[key]
				if se == nil || se.Requests == 0 {
					continue
				}
				hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
				se.GwLegacyAggregate = true
				se.Approximate = true
				// R23-P1-08：即使已有更早的 gwAggBoundary（如 r0@T），仍为未覆盖的
				// 非规范精确观察（如 r1@T+10）补足到 se.LastSeen 的 count-only 边界。
				var existingBoundaryCount uint64
				for _, b := range s.gwAggBoundary[hwKey] {
					existingBoundaryCount += b.Count
				}
				if se.Requests > existingBoundaryCount {
					createdAt := se.LastSeen
					if createdAt <= 0 {
						createdAt = now
					}
					s.gwAggBoundary[hwKey] = append(s.gwAggBoundary[hwKey], aiGatewayAggBoundaryEntry{
						Count: se.Requests - existingBoundaryCount, CreatedAt: createdAt, LegacyCountOnly: true,
					})
				}
			}
		}
		// R2-P1-02（R7-A）：升级前文档（gw_seen_fmt < 4，无 gw_baseline_lost 字段）
		// 由 ccb64c0 及更早版本写盘：容量/过期裁剪删除高水位与迁移边界时不标记
		// 幸存序列。加载时对既有 lifetime 计数、又无活动高水位亦无淘汰基线的网关
		// 序列保守标记估算器丢失（GwBaselineLost + Approximate）：安装若在升级前
		// 已发生基线淘汰，首次未变化聚合轮询（100 -> 100）以增量 0 保守重建基线，
		// 不得整体重放为新流量（100 -> 200）。fmt >= 4（aiGatewaySeenFmtRewritten，
		// e897098 起）的文档已知正确持久化 GwBaselineLost，无需补标。
		// R8-P2-01：精确-only 历史序列（Approximate == false）天然既无高水位亦无
		// 淘汰基线（估计器仅由旧版聚合路径建立，且该路径必标 Approximate），不得
		// 标记估算器丢失，否则置信元数据回退为近似；只有历史聚合序列
		// （Approximate == true）丢失了聚合估计器。
		if doc.GatewaySeenFmt < aiGatewaySeenFmtRewritten {
			for key, se := range s.data {
				if key.Source != protocol.AIIPSourceGateway || se.Requests == 0 || se.GwBaselineLost || !se.Approximate {
					continue
				}
				hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
				if _, ok := s.gwHighWater[hwKey]; ok {
					continue
				}
				if _, ok := s.gwEvictedBaseline[hwKey]; ok {
					continue
				}
				se.GwBaselineLost = true
				se.Approximate = true
				// R13-P1-01/R14：升级前 approximate 网关序列的 lifetime 来自旧版
				// 聚合路径（估计器仅由聚合路径建立），显式记录聚合来源。
				se.GwLegacyAggregate = true
			}
		}
		// R2-P1-02（R16 反例 M/M'、R17 反例 N1/N2、R18 反例 N1'/N2'）：7aa4fa3 的
		// recent-only 接受不推进活动高水位（R15 反例 L 修复前），Top-32 省略期间
		// 落盘的 fmt < 8 文档可携带陈旧活动高水位（gwHighWater < 序列 lifetime）。
		// 加载时对账陈旧高水位（无活动高水位时同语义对账淘汰基线），但只对账
		// hw.UpdatedAt 所在分钟（hwMin）之后的分钟桶贡献，hwMin 之前的桶来自
		// 计数器归零重置前历史或队列轮转前历史，整体 lifetime 对账会吞掉重置/
		// 轮转后的聚合增量：
		//   - se.LastSeen < hw.UpdatedAt：高水位在序列最后观察之后更新，差距来自
		//     计数器归零重置（反例 N1：HW=0 于 T+60、lifetime=50 为重置前历史）
		//     或普通队列轮转（反例 N2：HW=1、lifetime=20），不对账；
		//   - se.Minute 存在严格早于 hwMin 的桶（反例 N1'/N2'：重置前/轮转前历史
		//     与 recent-only 增量共存）：仅以 hwMin 及更晚的桶贡献推进 HW
		//     （上限 se lifetime），pre-hwMin 桶不得吸收。se.LastSeen > hw.UpdatedAt
		//     时 hwMin 分钟桶（curMin）还包含 hw.UpdatedAt 之后的 recent-only 流量
		//     （R19 反例 R19-P1-02：pre == HW 证明 HW 在 hw.UpdatedAt 时完全来自
		//     pre，curMin 全部为 hw.UpdatedAt 之后增量；pre > HW 时 curMin + post
		//     为未吸收增量上界），curMin 随 post 一并吸收；se.LastSeen ==
		//     hw.UpdatedAt 时 pre <= HW（HW 未重置到 pre 之下）则 hwMin 分钟桶
		//     是否全部为 hw.UpdatedAt 之后的 recent-only 流量以指纹收录秒判定
		//     （R20 反例 R20-P1-02 / R21 反例 R21-P1-07）：存在收录秒严格晚于
		//     hw.UpdatedAt 的指纹（R20-P1-02：a2 完成于 M+5.75 截断为与
		//     hw.UpdatedAt 同秒 M+5，recent-only 接受登记于 M+20）时 curMin 随
		//     post 吸收；无任何晚秒指纹（R21-P1-07：重置后聚合 M+15 恰为更新
		//     HW 的同一秒，GatewaySeen 为空，Minute[hwMin] 桶即该聚合自身贡献、
		//     已被 HW 吸收）时 pre <= HW 不能证明桶内是未吸收增量，curMin 不吸
		//     收，否则 HW 过度推进（10+10=20）吞掉重置后聚合增量（20-20=0，
		//     lifetime 停在 20 而非 30）。R22-P1-08：晚秒指纹归属改为逐序列
		//     判定——仅单网关序列文档（全部指纹必属该序列）视为本序列
		//     recent-only 证据；多网关序列文档中无关序列的晚秒指纹不再为本
		//     序列吸收 curMin（保守代价仅为少计 curMin 的后续聚合增量）；
		//     pre > HW（N1'/N2'）时 curMin 与重置/轮转前历史混合，不吸收；
		//   - 否则（无早于 hwMin 的桶，lifetime 与 hwMin 分钟桶一致）：以序列
		//     lifetime 对账（反例 M/M'：recent-only 接受的 a2 与 HW 同秒/同分钟，
		//     M' 的 se.LastSeen == hw.UpdatedAt 使严格大于判定失效，分钟桶无法区分
		//     覆盖，lifetime 即 recent-only 已接受全集）。
		// fmt=8 文档由上一版修复后代码写出（recent-only 逐条推进高水位），对账
		// 按设计为增量 0 的无操作，维持 < 8 截断（R22-P1-08 反例文档为 fmt=7；
		// fmt=8 合并碰撞文档经该对账会被 max(HW, lifetime) 顶起，保持原行为）。
		// fmt=9（当前）文档跳过对账。
		if doc.GatewaySeenFmt < 8 {
			// R21-P1-07：全文档最大指纹收录秒（含保留的 V1 兼容条目）。
			var maxSeenSecond int64
			for _, ts := range s.gatewaySeen {
				if ts > maxSeenSecond {
					maxSeenSecond = ts
				}
			}
			// R22-P1-08：晚秒指纹的序列归属。FNV 哈希不携带序列归属（无原始
			// request ID），多网关序列文档中晚秒指纹无法逐条归属具体序列：
			// 仅单网关序列文档（全部指纹必属该序列）时晚秒指纹才作为其
			// recent-only 接受证据；多序列文档一律不吸收（与无指纹同代价，
			// 保守仅少计 curMin 的后续聚合增量）。修复前文档级 maxSeenSecond
			// 让无关序列 B 的晚秒指纹为序列 A 吸收 curMin（R22-P1-08：
			// pre=10、curMin=10、HW=10 被推进到 20，重置后聚合增量 10 被吞）。
			gwSeriesWithReqs := 0
			for key, se2 := range s.data {
				if key.Source == protocol.AIIPSourceGateway && se2.Requests > 0 {
					gwSeriesWithReqs++
				}
			}
			singleGatewaySeries := gwSeriesWithReqs == 1
			for key, se := range s.data {
				if key.Source != protocol.AIIPSourceGateway || se.Requests == 0 {
					continue
				}
				hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
				reconcileStaleEntry := func(entry *aiGatewayHWEntry) {
					if se.LastSeen < entry.UpdatedAt {
						return
					}
					hwMin := entry.UpdatedAt - entry.UpdatedAt%60
					var post, curMin, pre aiIPBucketCounts
					hasPre := false
					for m, b := range se.Minute {
						switch {
						case m < hwMin:
							hasPre = true
							pre.Requests += b.Requests
							pre.Errors += b.Errors
							pre.PromptTokens += b.PromptTokens
							pre.CompletionTokens += b.CompletionTokens
						case m > hwMin:
							post.Requests += b.Requests
							post.Errors += b.Errors
							post.PromptTokens += b.PromptTokens
							post.CompletionTokens += b.CompletionTokens
						default:
							curMin = b
						}
					}
					next := entry.Counts
					if hasPre {
						next.Requests += post.Requests
						next.Errors += post.Errors
						next.PromptTokens += post.PromptTokens
						next.CompletionTokens += post.CompletionTokens
						if se.LastSeen > entry.UpdatedAt ||
							(pre.Requests > 0 && pre.Requests <= entry.Counts.Requests &&
								singleGatewaySeries && maxSeenSecond > entry.UpdatedAt) {
							// R19-P1-02：hw.UpdatedAt 之后仍有观察（recent-only 接受不
							// 推进活动高水位），hwMin 分钟桶包含 hw.UpdatedAt 之后的流量：
							// pre == hw 时 HW 在 hw.UpdatedAt 完全来自 pre，curMin 全部为
							// 其后增量；pre > hw（计数器归零重置/队列轮转）时 curMin + post
							// 为未吸收增量上界。统一以 curMin + post 推进，上限 se lifetime。
							// R20-P1-02/R21-P1-07：se.LastSeen == hw.UpdatedAt 时 pre <= hw
							// 且存在严格晚于 hw.UpdatedAt 的指纹收录秒（recent-only 接受
							// 证据）时 hwMin 分钟桶全部为 hw.UpdatedAt 之后的流量，curMin
							// 同样随 post 吸收；无晚秒指纹（纯聚合 absorbed 进 HW）或
							// pre > hw（N1'/N2'）时 curMin 与重置/轮转前历史混合，维持
							// 不吸收。
							next.Requests += curMin.Requests
							next.Errors += curMin.Errors
							next.PromptTokens += curMin.PromptTokens
							next.CompletionTokens += curMin.CompletionTokens
						}
					} else {
						next.Requests = maxU64(next.Requests, se.Requests)
						next.Errors = maxU64(next.Errors, se.Errors)
						next.PromptTokens = maxU64(next.PromptTokens, se.PromptTokens)
						next.CompletionTokens = maxU64(next.CompletionTokens, se.CompletionTokens)
					}
					next.Requests = minU64(next.Requests, se.Requests)
					next.Errors = minU64(next.Errors, se.Errors)
					next.PromptTokens = minU64(next.PromptTokens, se.PromptTokens)
					next.CompletionTokens = minU64(next.CompletionTokens, se.CompletionTokens)
					if next == entry.Counts {
						return
					}
					entry.Counts = next
					entry.UpdatedAt = now
				}
				if hw, ok := s.gwHighWater[hwKey]; ok {
					reconcileStaleEntry(&hw)
					s.gwHighWater[hwKey] = hw
				} else if bl, ok := s.gwEvictedBaseline[hwKey]; ok {
					reconcileStaleEntry(&bl)
					s.gwEvictedBaseline[hwKey] = bl
				}
			}
		}
		// R13-P1-01（R15/R16/R17/R18 反例 Q1/Q2）：73a0e3c 错误状态迁移。Round-14
		// 重复裁剪反例的修复前，73a0e3c 对精确-only 序列（lifetime 全部指纹化、
		// 聚合边界早已耗尽）的回退基线容量裁剪置 GwBaselineLost（当时无
		// GwPreciseLostBaseline 分类）。fmt=6 文档（73a0e3c）早于 GwLegacyAggregate
		// 字段，GwLegacyAggregate 缺席不能区分错误精确-only 状态与合法聚合丢失
		// （历史聚合序列同样 GwBaselineLost=true、GwLegacyAggregate 缺席、无聚合
		// 边界）。结构性判定（R18，无 request ID 不可逐指纹归属序列）：
		//   - 非 approximate 序列可证明精确-only（lifetime 全部指纹化），清除标记；
		//   - approximate 序列一律保留标记并记录聚合来源（R21-P1-06），首批精确
		//     观察经 count-only 对账预算逐条对账（lifetime 100 而非 200）。
		// 存在聚合边界的序列不受影响。
		if doc.GatewaySeenFmt == aiGatewaySeenFmtLegacySix {
			for key, se := range s.data {
				if key.Source != protocol.AIIPSourceGateway || !se.GwBaselineLost {
					continue
				}
				hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
				if len(s.gwAggBoundary[hwKey]) > 0 {
					continue
				}
				if !se.Approximate {
					se.GwBaselineLost = false
					continue
				}
				// R19-P1-01：多网关序列文档中另一序列已消费 V1 残留的无标记哈希与
				// V2 指纹误清本序列标记。R20-P1-01：单序列文档中 b1 一个请求留下
				// H1(b1)|T 与消费登记的 H2(b1)|T+15 两个无标记哈希，收录秒晚于
				// LastSeen 时基数相等不能证明逐请求归属。R21-P1-06：同秒变体
				// （H1(b1)|T + H2(b1)|T，maxV2Second == LastSeen == T）同样不可
				// 区分——一个请求经 V1 兼容路径消费留下 2 个无标记哈希，与 2 个
				// 独立请求各 1 个哈希在盘上同形，指纹基数（genuineV2Count >=
				// totalGatewayRequests）对 approximate 序列永远不能证明逐请求归属。
				// 一律保留 GwBaselineLost 并记录聚合来源：重放经 count-only 对账
				// 预算对账（lifetime 保持），首批精确观察不直接 lifetime+1。
				se.GwLegacyAggregate = true
			}
		}
		// R3-P1-02（R11）：fmt==2/4 孤立秒歧义丢弃（来源不可重建，含 09356e3
		// 中间重写后不可恢复的 fmt<=4 歧义）：对全部网关序列显式保留不确定性。
		if gwV1AmbiguousDropped {
			for key, se := range s.data {
				if key.Source == protocol.AIIPSourceGateway {
					se.Approximate = true
				}
			}
		}
		// R2-P1-02（R13 反例 H）：精确-only 网关序列（lifetime 全部来自指纹化精确
		// 观察，无聚合历史：非 GwLegacyAggregate、无高水位/淘汰基线/迁移边界）升级
		// 前落盘不含任何回退基线（旧版 acceptGatewayObsTx 仅对当次新接受观察播种，
		// 持久化文档缺席）。升级后首次旧版聚合快照以相同总量返回（100 -> 100）时
		// prev 默认 0，整个聚合作为新流量重计（100 -> 200）：加载时以当前 lifetime
		// 播种淘汰基线（未变化聚合增量 0），随文档持久化，跨重启成立（含升级后未
		// 收到旧版快照即干净关闭的路径）。
		// R14 反例 K：记账来源（GwLegacyAggregate）与 Approximate 置信指示分离：
		// Approximate 还会被 recent 回退路径（整体标近似）与 fmt=5/6 歧义全局标记
		// 置位，不能证明存在未指纹聚合历史。有 V2 指纹、无聚合估计器/边界的
		// approximate 指纹-only 序列（88d6185 实际落盘形态）同样在此播种，否则
		// 未变化聚合并 10 条已指纹化 recent 重计为 200。
		for key, se := range s.data {
			if key.Source != protocol.AIIPSourceGateway || se.Requests == 0 {
				continue
			}
			if se.GwBaselineLost || se.GwLegacyAggregate {
				continue
			}
			hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
			if _, ok := s.gwHighWater[hwKey]; ok {
				continue
			}
			if _, ok := s.gwEvictedBaseline[hwKey]; ok {
				continue
			}
			if _, ok := s.gwAggBoundary[hwKey]; ok {
				continue
			}
			s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: se.Requests, Errors: se.Errors,
					PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
				},
				UpdatedAt: now,
			}
		}
		if len(doc.Series) == 0 {
			// 版本号为 2 但无序列：空库。
			return
		}
		return
	}
	// 旧版文件：services（serviceKey -> ip -> entry）导入为 source=proxy 序列，
	// 保留 lifetime 总量，不回填分钟桶（Legacy 标记，窗口结果 partial）。
	for svc, ips := range doc.Services {
		if len(ips) == 0 {
			continue
		}
		nodeID, serviceID, _ := splitAIStatsKey(svc)
		for ip, e := range ips {
			// R21-P1-08：遗留导入键同样规范化。
			ip = aiIPNormalizeIP(ip)
			if ip == "" || e.Requests == 0 {
				continue
			}
			// R22-P1-10：规范化碰撞（展开/压缩 IPv6 同键）经合并累加保留双方
			// lifetime（7 + 11 = 18），不得直接赋值互相覆盖（Go map 迭代序
			// 不定，保留结果随机的 7 或 11）。
			key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceProxy, IP: ip}
			se := &aiIPSeries{
				Requests: e.Requests, LastSeen: e.LastSeen, Approximate: true, Legacy: true,
				Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{}, UpdatedAt: e.LastSeen,
			}
			if existing, ok := s.data[key]; ok {
				aiIPMergeSeriesLocked(existing, se)
				continue
			}
			s.data[key] = se
		}
	}
	if len(s.data) > 0 {
		s.legacyLoad = true
	}
}

// seriesLocked 取（或建）序列并做保留裁剪；调用方持 mu。
func (s *aiIPStatsStore) seriesLocked(key aiIPSeriesKey, now time.Time) *aiIPSeries {
	if se, ok := s.data[key]; ok {
		return s.trimSeriesLocked(se, now)
	}
	// 每 (节点,服务,来源) IP 上限：淘汰请求量最小者（确定性：量、时间、IP）。
	svcCount := 0
	for k := range s.data {
		if k.NodeID == key.NodeID && k.ServiceID == key.ServiceID && k.Source == key.Source {
			svcCount++
		}
	}
	for svcCount >= maxAIIPStatsPerService {
		var victim aiIPSeriesKey
		victimReq := ^uint64(0)
		found := false
		for k, se := range s.data {
			if k.NodeID != key.NodeID || k.ServiceID != key.ServiceID || k.Source != key.Source {
				continue
			}
			if !found || se.Requests < victimReq || (se.Requests == victimReq && (se.LastSeen < s.data[victim].LastSeen || (se.LastSeen == s.data[victim].LastSeen && k.IP < victim.IP))) {
				victim, victimReq, found = k, se.Requests, true
			}
		}
		if !found {
			break
		}
		delete(s.data, victim)
		s.dropGatewayEstimatorLocked(victim)
		svcCount--
	}
	// 全局序列上限：确定性淘汰不活跃低量序列。
	if len(s.data) >= maxAISeriesTotal {
		type ent struct {
			k aiIPSeriesKey
			t int64
			r uint64
		}
		ents := make([]ent, 0, len(s.data))
		for k, se := range s.data {
			ents = append(ents, ent{k, se.UpdatedAt, se.Requests})
		}
		sort.Slice(ents, func(i, j int) bool {
			if ents[i].t != ents[j].t {
				return ents[i].t < ents[j].t
			}
			if ents[i].r != ents[j].r {
				return ents[i].r < ents[j].r
			}
			return ents[i].k.IP < ents[j].k.IP
		})
		for _, e := range ents {
			if len(s.data) < maxAISeriesTotal {
				break
			}
			if e.k == key {
				continue
			}
			delete(s.data, e.k)
			s.dropGatewayEstimatorLocked(e.k)
		}
	}
	se := &aiIPSeries{
		Minute: map[int64]aiIPBucketCounts{}, Hour: map[int64]aiIPBucketCounts{},
		UpdatedAt: now.Unix(),
	}
	s.data[key] = se
	return se
}

// trimSeriesLocked 按保留期裁剪过期稀疏桶（摄取与周期维护时调用）。
func (s *aiIPStatsStore) trimSeriesLocked(se *aiIPSeries, now time.Time) *aiIPSeries {
	minCutoff := now.Add(-time.Duration(aiIPMinuteRetentionSec) * time.Second).Unix()
	for ts := range se.Minute {
		if ts < minCutoff {
			delete(se.Minute, ts)
		}
	}
	hourCutoff := now.Add(-time.Duration(aiIPHourRetentionSec) * time.Second).Unix()
	for ts := range se.Hour {
		if ts < hourCutoff {
			delete(se.Hour, ts)
		}
	}
	return se
}

// trimExpiredLocked 全局过期桶裁剪（周期维护）。
func (s *aiIPStatsStore) trimExpiredLocked(now time.Time) {
	minCutoff := now.Add(-time.Duration(aiIPMinuteRetentionSec) * time.Second).Unix()
	hourCutoff := now.Add(-time.Duration(aiIPHourRetentionSec) * time.Second).Unix()
	for _, se := range s.data {
		for ts := range se.Minute {
			if ts < minCutoff {
				delete(se.Minute, ts)
			}
		}
		for ts := range se.Hour {
			if ts < hourCutoff {
				delete(se.Hour, ts)
			}
		}
	}
	seenCutoff := now.Add(-time.Duration(aiGatewaySeenRetentionSec) * time.Second).Unix()
	for fp, ts := range s.gatewaySeen {
		if ts < seenCutoff {
			delete(s.gatewaySeen, fp)
		}
	}
	for fp, ts := range s.gatewaySeenV1 {
		if ts < seenCutoff {
			delete(s.gatewaySeenV1, fp)
		}
	}
	// R3-P1-02/R4：gatewaySeen + gatewaySeenV1 合并硬上限。
	if len(s.gatewaySeen)+len(s.gatewaySeenV1) > maxAIGatewaySeen {
		s.trimGatewaySeenLocked()
	}
	// R2-P1-02：高水位估计器过期 + 全局上限裁剪（绑定序列生命周期，见
	// dropGatewayEstimatorLocked）；被裁剪高水位对应的存活序列标记估算不完整
	// （过期与上限裁剪同语义，历史不完整性显式记录在序列上并随文档持久化）。
	// 序列存活的被裁剪条目保留最后观测总量作基线（R4：未变化聚合不重放）。
	hwCutoff := now.Add(-time.Duration(aiGatewayHWRetentionSec) * time.Second).Unix()
	for key, e := range s.gwHighWater {
		if e.UpdatedAt < hwCutoff {
			delete(s.gwHighWater, key)
			s.retainAggBoundaryOnEstimatorLossLocked(key)
			s.markSeriesApproximateLocked(key)
			s.retainEvictedBaselineLocked(key, e)
		}
	}
	if len(s.gwHighWater) > maxAIGatewayHighWater {
		s.trimGatewayHighWaterLocked()
	}
	// 被淘汰基线绑定存活序列生命周期（R2-P1-02/R5）：只要对应序列存活就刷新
	// 保留时间至当前，否则刚过期的高水位以原（已过期）时间戳写入基线后立即被
	// 同一 hwCutoff 删除，估计器丢失后未变化的聚合被整体重放；序列已淘汰则同步
	// 删除基线。仍受全局上限裁剪（最后执行，覆盖本轮新增）。
	for key, e := range s.gwEvictedBaseline {
		nodeID, serviceID, ip, ok := parseAIGatewayHWKey(key)
		if !ok {
			delete(s.gwEvictedBaseline, key)
			continue
		}
		if _, exist := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]; !exist {
			delete(s.gwEvictedBaseline, key)
			continue
		}
		e.UpdatedAt = now.Unix()
		s.gwEvictedBaseline[key] = e
	}
	if len(s.gwEvictedBaseline) > maxAIGatewayHighWater {
		s.trimGatewayEvictedBaselineLocked()
	}
}

// trimGatewayEvictedBaselineLocked 裁剪超出全局上限的淘汰基线（最旧优先，同时刻
// 按键序）。被裁剪基线对应的存活序列记录估算器丢失：有历史未指纹聚合流量的序列
// （GwLegacyAggregate 或有迁移边界，lifetime 含未指纹聚合流量）置 GwBaselineLost
// （后续聚合以增量 0 保守重建，精确批次走 count-only 对账预算）；精确-only 序列
// （R13-P1-01/R14：lifetime 全部指纹化，无历史未指纹聚合请求；来源判定用独立的
// GwLegacyAggregate 标记而非 Approximate——Approximate 会被 recent 回退路径与
// 歧义全局标记置位，重复裁剪 N 次也不得落入对账预算路径）置 GwPreciseLostBaseline，
// 不得创建对账预算（否则同秒完成的独立精确观察被预算吞掉，lifetime 不增长）。
func (s *aiIPStatsStore) trimGatewayEvictedBaselineLocked() {
	type bent struct {
		key string
		t   int64
	}
	bents := make([]bent, 0, len(s.gwEvictedBaseline))
	for key, e := range s.gwEvictedBaseline {
		bents = append(bents, bent{key, e.UpdatedAt})
	}
	sort.Slice(bents, func(i, j int) bool {
		if bents[i].t != bents[j].t {
			return bents[i].t < bents[j].t
		}
		return bents[i].key < bents[j].key
	})
	for _, e := range bents {
		if len(s.gwEvictedBaseline) <= maxAIGatewayHighWater {
			break
		}
		delete(s.gwEvictedBaseline, e.key)
		// R2-P1-02（R6）：基线被上限裁剪而对应序列仍存活时，把估计器丢失
		// 状态记录到序列本身（GwBaselineLost）：后续无估计器/基线可用的聚合
		// 轮询以当前聚合保守重建基线（增量 0），不得整体重放（见
		// ingestGatewayLegacyTx）。gwEvictedBaseline 上限（100k）小于全局
		// 序列上限（200k），存活序列多于基线上限时必须有此序列级标记。
		nodeID, serviceID, ip, ok := parseAIGatewayHWKey(e.key)
		if !ok {
			continue
		}
		hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + ip
		if se, exist := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]; exist {
			if !se.GwLegacyAggregate && len(s.gwAggBoundary[hwKey]) == 0 {
				se.GwPreciseLostBaseline = true
			} else {
				se.GwBaselineLost = true
			}
			se.Approximate = true
		}
	}
}

// trimGatewayHighWaterLocked 按更新时间裁剪超出全局上限的高水位条目（确定性：
// 最旧优先，同时间按键序）。序列仍存活的被裁剪键标记 approximate=true
// （历史估计不完整，R2-P1-02）。
func (s *aiIPStatsStore) trimGatewayHighWaterLocked() {
	type ent struct {
		key string
		t   int64
	}
	ents := make([]ent, 0, len(s.gwHighWater))
	for key, e := range s.gwHighWater {
		ents = append(ents, ent{key, e.UpdatedAt})
	}
	sort.Slice(ents, func(i, j int) bool {
		if ents[i].t != ents[j].t {
			return ents[i].t < ents[j].t
		}
		return ents[i].key < ents[j].key
	})
	for _, e := range ents {
		if len(s.gwHighWater) <= maxAIGatewayHighWater {
			break
		}
		hw := s.gwHighWater[e.key]
		delete(s.gwHighWater, e.key)
		s.retainAggBoundaryOnEstimatorLossLocked(e.key)
		s.markSeriesApproximateLocked(e.key)
		s.retainEvictedBaselineLocked(e.key, hw)
	}
}

// retainAggBoundaryOnEstimatorLossLocked 处理高水位条目被过期/上限裁剪时的聚合-only
// 迁移边界（R2-P1-02/R7-B）：对应序列仍存活且已标估算不完整（生产中含边界的序列
// 必然 approximate：边界创建与标记同事务）时保留边界，直至被精确对账耗尽或序列
// 淘汰（dropGatewayEstimatorLocked）；否则删除。此前无条件随估计器删除边界，使
// 容量淘汰后切换精确归因的首批观察把历史聚合-only 流量整体重放进 lifetime
// （100 -> 200）。序列不存活或从未标记估算不完整（如人工构造的干净序列）时
// 维持原删除语义。
func (s *aiIPStatsStore) retainAggBoundaryOnEstimatorLossLocked(hwKey string) {
	nodeID, serviceID, ip, ok := parseAIGatewayHWKey(hwKey)
	if !ok {
		delete(s.gwAggBoundary, hwKey)
		return
	}
	se, exist := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]
	if !exist || !se.Approximate {
		delete(s.gwAggBoundary, hwKey)
	}
}

// retainEvictedBaselineLocked 为被过期/上限裁剪的高水位条目保留最后观测总量
// （R2-P1-02/R4）：仅当对应序列仍存活且总量非零时记录，供后续未变化聚合
// 重建基线，避免整体重放为新流量。
func (s *aiIPStatsStore) retainEvictedBaselineLocked(key string, hw aiGatewayHWEntry) {
	if hw.Counts == (aiIPBucketCounts{}) {
		return
	}
	nodeID, serviceID, ip, ok := parseAIGatewayHWKey(key)
	if !ok {
		return
	}
	if _, exist := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]; !exist {
		return
	}
	s.gwEvictedBaseline[key] = hw
}

// markSeriesApproximateLocked 把高水位键对应的存活网关序列标记估算不完整
// （R2-P1-02：估计器被裁剪/过期即历史不完整性，显式记录并随文档持久化）。
func (s *aiIPStatsStore) markSeriesApproximateLocked(hwKey string) {
	nodeID, serviceID, ip, ok := parseAIGatewayHWKey(hwKey)
	if !ok {
		return
	}
	if se, exist := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]; exist {
		se.Approximate = true
	}
}

// dropGatewayEstimatorLocked 序列淘汰时同步删除其高水位与聚合边界（R2-P1-02：
// 估计器生命周期绑定序列生命周期，陈旧估计值不得存活于被淘汰的计数器之外）。
// 仅网关序列淘汰才删除网关估计器：同 IP 的代理序列淘汰不得误删对应网关
// 高水位/迁移边界（R3 审计）。
func (s *aiIPStatsStore) dropGatewayEstimatorLocked(key aiIPSeriesKey) {
	if key.Source != protocol.AIIPSourceGateway {
		return
	}
	hwKey := aiStatsKey(key.NodeID, key.ServiceID) + "|gw|" + key.IP
	delete(s.gwHighWater, hwKey)
	delete(s.gwAggBoundary, hwKey)
	delete(s.gwEvictedBaseline, hwKey)
}

// parseAIGatewayHWKey 解析高水位键 serviceKey|gw|ip。
func parseAIGatewayHWKey(key string) (nodeID, serviceID, ip string, ok bool) {
	i := strings.Index(key, "|gw|")
	if i <= 0 {
		return "", "", "", false
	}
	ip = key[i+4:]
	if ip == "" {
		return "", "", "", false
	}
	nodeID, serviceID, _ = splitAIStatsKey(key[:i])
	return nodeID, serviceID, ip, true
}

// trimGatewaySeenLocked 按收录时间裁剪超出硬上限的指纹。R3-P1-02/R4：
// gatewaySeen + gatewaySeenV1 合并计数受 maxAIGatewaySeen 约束；先裁 V2 主
// 集合最旧条目，仍超限再裁 V1 兼容集合。
func (s *aiIPStatsStore) trimGatewaySeenLocked() {
	type ent struct {
		fp string
		t  int64
	}
	over := func() bool { return len(s.gatewaySeen)+len(s.gatewaySeenV1) > maxAIGatewaySeen }
	trim := func(m map[string]int64) {
		ents := make([]ent, 0, len(m))
		for fp, ts := range m {
			ents = append(ents, ent{fp, ts})
		}
		sort.Slice(ents, func(i, j int) bool { return ents[i].t < ents[j].t })
		for _, e := range ents {
			if !over() {
				break
			}
			delete(m, e.fp)
		}
	}
	trim(s.gatewaySeen)
	trim(s.gatewaySeenV1)
}

// addBucket 在分钟/小时桶累加计数。
func addBucket(m map[int64]aiIPBucketCounts, ts int64, c aiIPBucketCounts) {
	if ts <= 0 {
		return
	}
	if m == nil {
		return
	}
	e := m[ts]
	e.Requests += c.Requests
	e.Errors += c.Errors
	e.PromptTokens += c.PromptTokens
	e.CompletionTokens += c.CompletionTokens
	m[ts] = e
}

func minuteKey(ts int64) int64 { return ts - ts%60 }
func hourKey(ts int64) int64   { return ts - ts%3600 }

// subBucket 从稀疏桶扣减计数（P1-04：聚合-only 迁移边界对账时移除聚合增量
// 落入的桶贡献）。下溢安全；桶扣减归零即删除。
func subBucket(m map[int64]aiIPBucketCounts, ts int64, c aiIPBucketCounts) {
	if ts <= 0 || m == nil {
		return
	}
	e, ok := m[ts]
	if !ok {
		return
	}
	e.Requests = subU64(e.Requests, c.Requests)
	e.Errors = subU64(e.Errors, c.Errors)
	e.PromptTokens = subU64(e.PromptTokens, c.PromptTokens)
	e.CompletionTokens = subU64(e.CompletionTokens, c.CompletionTokens)
	if e.Requests == 0 && e.Errors == 0 && e.PromptTokens == 0 && e.CompletionTokens == 0 {
		delete(m, ts)
		return
	}
	m[ts] = e
}

func subU64(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// aiIPNormalizeIP 规范化 IP 地址字符串（R21-P1-08）：net.ParseIP 解析成功后取
// String() 规范形态（与 ai_ipstats.go 查询过滤器的规范化同口径），展开 IPv6
// "2001:0db8:0000:0000:0000:0000:0000:0001" -> "2001:db8::1"，IPv4-mapped IPv6
// -> 点分 IPv4。解析失败返回去空格的原串（调用方自行过滤非法值）。序列键、
// 去重指纹与高水位键必须使用同一规范形态，否则同一地址的精确 IP 查询与
// request ID 重放去重全部失效。
func aiIPNormalizeIP(ip string) string {
	trimmed := strings.TrimSpace(ip)
	if parsed := net.ParseIP(trimmed); parsed != nil {
		return parsed.String()
	}
	return trimmed
}

// aiIPCanonicalHWKey 规范化网关高水位键 serviceKey|gw|ip 中的 IP 段（R21-P1-08：
// 旧文档可能以非规范 IPv6 形态持久化）。键不含 "|gw|" 或 IP 非法时原样返回。
func aiIPCanonicalHWKey(key string) string {
	nodeID, serviceID, ip, ok := parseAIGatewayHWKey(key)
	if !ok {
		return key
	}
	cip := aiIPNormalizeIP(ip)
	if net.ParseIP(cip) == nil {
		return key
	}
	return aiStatsKey(nodeID, serviceID) + "|gw|" + cip
}

// aiIPMergeSeriesLocked 把 src 合并进 dst（R21-P1-08：loadDoc 中非规范遗留键
// 规范化后与既有序列同键时的合并）。计数与桶逐维相加（两形态记录的是不相交
// 观察），LastSeen/UpdatedAt 取较大者，来源/置信标记取或。调用方持 mu。
func aiIPMergeSeriesLocked(dst, src *aiIPSeries) {
	dst.Requests += src.Requests
	dst.Errors += src.Errors
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	if src.LastSeen > dst.LastSeen {
		dst.LastSeen = src.LastSeen
	}
	if src.UpdatedAt > dst.UpdatedAt {
		dst.UpdatedAt = src.UpdatedAt
	}
	dst.Approximate = dst.Approximate || src.Approximate
	dst.Legacy = dst.Legacy || src.Legacy
	dst.GwBaselineLost = dst.GwBaselineLost || src.GwBaselineLost
	dst.GwPreciseLostBaseline = dst.GwPreciseLostBaseline || src.GwPreciseLostBaseline
	dst.GwLegacyAggregate = dst.GwLegacyAggregate || src.GwLegacyAggregate
	if dst.Minute == nil {
		dst.Minute = map[int64]aiIPBucketCounts{}
	}
	if dst.Hour == nil {
		dst.Hour = map[int64]aiIPBucketCounts{}
	}
	for ts, b := range src.Minute {
		addBucket(dst.Minute, ts, b)
	}
	for ts, b := range src.Hour {
		addBucket(dst.Hour, ts, b)
	}
}

// aiGatewayFingerprint 构造去重指纹 V2（当前格式，哈希后入库/持久化，不存原始
// request ID）。R22-P1-12（spec §2.4 / README 去重契约）：有 request ID 时请求
// 身份 = (节点, 服务, request ID, 完成时间)，状态码不计入哈希（状态后到的同一
// 请求不得因状态变化重复计数）；缺 request ID 时采用文档化的 best-effort 指纹：
// IP + 完成时间 + 状态码。完成时间保留完整精度（%g 可往返表示 float64，P1-06）：
// 同一 request ID 的亚秒级不同完成时间不再坍缩为同一指纹。
func aiGatewayFingerprint(nodeID, serviceID, ip, requestID string, finishedAt float64, status int) string {
	rid := strings.TrimSpace(requestID)
	h := fnv.New64a()
	if rid == "" {
		_, _ = fmt.Fprintf(h, "obs|%s|%s|%s|nf|%g|%d", nodeID, serviceID, ip, finishedAt, status)
	} else {
		_, _ = fmt.Fprintf(h, "obs|%s|%s|%s|%s|%g", nodeID, serviceID, ip, rid, finishedAt)
	}
	return fmt.Sprintf("%016x", h.Sum64())
}

// aiGatewayFingerprintPreStatus 是 R22-P1-12 之前的 V2 格式（状态码无条件计入
// 哈希输入）。fmt < 9 文档持久化的旧格式指纹经该格式在兼容期内继续去重（命中
// 即刷新收录时间）；新接受观察一律以当前格式登记。
func aiGatewayFingerprintPreStatus(nodeID, serviceID, ip, requestID string, finishedAt float64, status int) string {
	rid := strings.TrimSpace(requestID)
	if rid == "" {
		rid = fmt.Sprintf("nf|%g|%d", finishedAt, status)
	}
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "obs|%s|%s|%s|%s|%g|%d", nodeID, serviceID, ip, rid, finishedAt, status)
	return fmt.Sprintf("%016x", h.Sum64())
}

// aiGatewayFingerprintV1 是 PR #177 之前的旧指纹格式（完成时间 %.0f 取整，
// 含 status；无 request ID 时为 "nf|%.0f|%d" 并再附带 "%.0f|%d"）。
// R23-P1-06：必须保持与历史上落盘的 V1 哈希逐字节一致，不得随 V2 去掉 status。
func aiGatewayFingerprintV1(nodeID, serviceID, ip, requestID string, finishedAt float64, status int) string {
	rid := strings.TrimSpace(requestID)
	if rid == "" {
		rid = fmt.Sprintf("nf|%.0f|%d", finishedAt, status)
	}
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "obs|%s|%s|%s|%s|%.0f|%d", nodeID, serviceID, ip, rid, finishedAt, status)
	return fmt.Sprintf("%016x", h.Sum64())
}

// record 记一次来自 ip 的代理观察（source=proxy）。close 后拒绝新记账。
func (s *aiIPStatsStore) record(serviceKey, ip string, now time.Time) {
	if s == nil || serviceKey == "" || ip == "" {
		return
	}
	// R21-P1-08：规范形态入库（与查询过滤器/网关注入同口径）。
	ip = aiIPNormalizeIP(ip)
	nodeID, serviceID, _ := splitAIStatsKey(serviceKey)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceProxy, IP: ip}
	se := s.seriesLocked(key, now)
	se.Requests++
	se.LastSeen = now.Unix()
	se.UpdatedAt = now.Unix()
	addBucket(se.Minute, minuteKey(now.Unix()), aiIPBucketCounts{Requests: 1})
	addBucket(se.Hour, hourKey(now.Unix()), aiIPBucketCounts{Requests: 1})
	s.gen++
	s.unsavedReqs++
	force := s.unsavedReqs >= aiIPStatsFlushEvery
	s.mu.Unlock()
	s.persistLocked(force)
}

// aiGatewayRecentAcc 是一次旧版轮询中某 IP 新接受的 recent_requests 合计
// （P1-04：用于从 client_ips 聚合增量中扣除已覆盖部分，避免重叠记录重复计数）。
type aiGatewayRecentAcc struct {
	reqs, errs, pt, ct uint64
}

// reconcileAggBoundaryLocked 对一条观察与键的聚合-only 迁移边界队列对账（精确
// 路径与旧版 recent 路径共用，R2-P1-02/R10）：Count > 0、完成时间不晚于边界记录
// 时间（CreatedAt）且落在回看窗口内的条目被对账：请求数抵消 1（不随精确观察
// 增长），错误/token 按观察自身贡献与边界剩余有界扣减（LegacyCountOnly 边界无
// 错误/token 维度，历史聚合已把重叠部分计入 lifetime，只抵消请求数 1，观察自身
// 的桶贡献不再重复计入）；返回是否对账与是否抑制观察自身的桶贡献。队列随后
// 紧凑（耗尽条目移除，空即删键）。调用方持 mu。
func (s *aiIPStatsStore) reconcileAggBoundaryLocked(hwKey string, se *aiIPSeries, d aiIPBucketCounts, atUnix int64) (reconciled bool, bucketSuppressed bool) {
	q := s.gwAggBoundary[hwKey]
	if len(q) == 0 {
		return false, false
	}
	for i := range q {
		b := &q[i]
		if b.Count == 0 || atUnix > b.CreatedAt || b.CreatedAt-atUnix > aiGatewayAggBoundaryReconcileWindowSec {
			continue
		}
		b.Count--
		se.Requests += d.Requests - 1
		se.Approximate = true
		if b.LegacyCountOnly {
			bucketSuppressed = true
		} else {
			subErr := minU64(d.Errors, b.Errors)
			subPT := minU64(d.PromptTokens, b.PromptTokens)
			subCT := minU64(d.CompletionTokens, b.CompletionTokens)
			b.Errors -= subErr
			b.PromptTokens -= subPT
			b.CompletionTokens -= subCT
			se.Errors += d.Errors - subErr
			se.PromptTokens += d.PromptTokens - subPT
			se.CompletionTokens += d.CompletionTokens - subCT
			sub := aiIPBucketCounts{Requests: 1, Errors: subErr, PromptTokens: subPT, CompletionTokens: subCT}
			subBucket(se.Minute, b.MinuteAt, sub)
			subBucket(se.Hour, b.HourAt, sub)
		}
		reconciled = true
		break
	}
	// 紧凑队列：移除耗尽条目，队列空即删除键。
	q = s.gwAggBoundary[hwKey]
	kept := q[:0]
	for _, b := range q {
		if b.Count > 0 {
			kept = append(kept, b)
		}
	}
	if len(kept) == 0 {
		delete(s.gwAggBoundary, hwKey)
		// R13-P1-01（R15）：边界全部耗尽（历史未指纹聚合请求已全部经精确观察
		// 对账）：清除聚合来源标记。后续回退基线容量裁剪按精确-only 分类
		// （GwPreciseLostBaseline），首批精确观察不再以全 lifetime 创建 count-only
		// 对账预算（否则高水位过期后重进的同秒独立观察被预算吞掉，lifetime 不增长）。
		if se.GwLegacyAggregate {
			se.GwLegacyAggregate = false
		}
	} else {
		s.gwAggBoundary[hwKey] = kept
	}
	return reconciled, bucketSuppressed
}

// acceptGatewayObsTx 把去重指纹（V2 当前格式 + V1 旧格式兼容，R3-P1-02）、序列
// 计数、稀疏桶、LastSeen 与代际递增作为一次事务在 store 锁内提交（P1-06：异步
// 落盘快照不可能只捕获指纹而丢掉对应计数）。返回 false 表示指纹重复或 store
// 已关闭。
func (s *aiIPStatsStore) acceptGatewayObsTx(nodeID, serviceID, ip, fp, fpPreStatus, fpLegacy string, d aiIPBucketCounts, atUnix int64, approximate bool, now time.Time) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if _, dup := s.gatewaySeen[fp]; dup {
		// R10-P1-02：持续被观察的指纹刷新收录时间（网关活跃队列中的请求不得
		// 因 24h 保留期过期后被重新计数 2 -> 4 -> 6）；标脏由周期 flush 持久化。
		s.gatewaySeen[fp] = now.Unix()
		s.dirty = true
		s.mu.Unlock()
		return false
	}
	// R22-P1-12：fmt < 9 文档持久化的旧 V2 格式指纹（状态码无条件计入哈希）在
	// 兼容期内继续参与去重（命中即刷新收录时间，同时以当前格式登记，重启重放
	// 同样去重）。
	if fpPreStatus != "" && fpPreStatus != fp {
		if _, dup := s.gatewaySeen[fpPreStatus]; dup {
			s.gatewaySeen[fpPreStatus] = now.Unix()
			s.gatewaySeen[fp] = now.Unix()
			s.dirty = true
			s.mu.Unlock()
			return false
		}
	}
	// R3-P1-02：升级前收录的 V1 指纹（%.0f 取整格式）在保留期内仍参与去重，
	// 旧观察不得因指纹格式变化被重新接受。命中即消费删除（有界收敛）；新接受
	// 的 V2 观察不再写入 V1 集合，避免亚秒级不同的 V2 观察因同秒取整误判重复。
	if fpLegacy != "" && fpLegacy != fp {
		if _, dup := s.gatewaySeenV1[fpLegacy]; dup {
			delete(s.gatewaySeenV1, fpLegacy)
			s.gatewaySeen[fp] = now.Unix() // 以 V2 格式登记，重启重放同样去重。
			s.mu.Unlock()
			return false
		}
	}
	s.gatewaySeen[fp] = now.Unix()
	if len(s.gatewaySeen)+len(s.gatewaySeenV1) > maxAIGatewaySeen {
		s.trimGatewaySeenLocked()
	}
	key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}
	se := s.seriesLocked(key, now)
	// P1-04（R3）：与聚合-only 迁移边界对账全部计数维度与桶贡献。该 IP 存在仅
	// 由旧版聚合代表的历史请求时，本条精确观察是对其中一条的指纹化重述：
	//   - 时间界限：仅完成时间不晚于边界记录时间（CreatedAt）且落在回看窗口内的
	//     观察可对账；更晚完成的是真正的新流量，正常计数，不消耗历史覆盖；
	//   - lifetime：请求数抵消 1（不随精确观察增长），错误/token 按观察自身贡献
	//     与边界剩余有界扣减；
	//   - 桶：从聚合增量落入的稀疏桶（MinuteAt/HourAt）扣减同量贡献，精确观察
	//     自身的桶贡献照常累加，滚动窗口与 lifetime 均不重计；
	//   - 不确定记账（边界剩余无法精确归属的部分）以序列 approximate 显式标记。
	hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + ip
	// R2-P1-02（R8/R9/R10）：估算器/边界丢失的历史聚合序列（GwBaselineLost，fmt < 4
	// 文档加载补标或基线上限裁剪标记）且无迁移边界时，首批精确观察直接到达：
	// 升级前聚合 lifetime（se.Requests）可能与首批精确观察（同一批近期请求）完全
	// 重叠，且聚合边界已随旧版裁剪丢失、无对账目标。保守建立 count-only 对账
	// 预算（LegacyCountOnly，以 se.Requests 为上限）：完成时间不晚于历史最后观察
	// 时间（se.LastSeen）的精确观察逐条对账，lifetime 不增长（100 保持 100，而非
	// 200），Approximate 保持（历史聚合归因不确定）；完成时间晚于 LastSeen 的是
	// 真正的新流量（历史聚合未覆盖），正常计数不消耗历史预算（R10 反例 A：
	// LastSeen = T 后 T+500..T+599 完成的 10 条新观察计为 110 而非被预算吞掉）。
	// 预算耗尽后后续观察正常计数。若首批到达前先有未变化聚合轮询，
	// ingestGatewayLegacyTx 的增量 0 保守重建已把 GwBaselineLost 转换为同语义的
	// count-only 边界（R9），精确批次经该边界对账，不进入本路径。
	if se.GwBaselineLost && len(s.gwAggBoundary[hwKey]) == 0 && se.Requests > 0 {
		createdAt := se.LastSeen
		if createdAt <= 0 {
			createdAt = now.Unix()
		}
		s.gwAggBoundary[hwKey] = []aiGatewayAggBoundaryEntry{{
			Count: se.Requests, CreatedAt: createdAt, LegacyCountOnly: true,
		}}
		// R13-P1-01/R14：count-only 预算代表历史未指纹聚合流量，记录聚合来源。
		se.GwLegacyAggregate = true
		// R2-P1-02（R11 反例 C）：精确对账预算与聚合基线不确定性分离。转换出
		// count-only 边界的同时，无活动高水位且无淘汰基线时以序列当前聚合总量
		// 播种 gwEvictedBaseline：后续回退旧版聚合快照（无 gwHighWater、无
		// gwEvictedBaseline、GwBaselineLost 已清）时以该基线为 prev（未变化聚合
		// 增量 0），不得默认 prev=0 把整个聚合重计为新流量（100 -> 200）。随
		// 文档持久化，跨重启成立。
		if _, hasHW := s.gwHighWater[hwKey]; !hasHW {
			if _, hasBL := s.gwEvictedBaseline[hwKey]; !hasBL {
				s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
					Counts: aiIPBucketCounts{
						Requests: se.Requests, Errors: se.Errors,
						PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
					},
					UpdatedAt: now.Unix(),
				}
			}
		}
		se.GwBaselineLost = false
	}
	reconciled, obsBucketSuppressed := s.reconcileAggBoundaryLocked(hwKey, se, d, atUnix)
	if !reconciled {
		se.Requests += d.Requests
		se.Errors += d.Errors
		se.PromptTokens += d.PromptTokens
		se.CompletionTokens += d.CompletionTokens
		// R2-P1-02（R12 反例 F/G）：被接受的精确观察同步推进聚合回退基线
		// （存活高水位 > 淘汰基线 > 以当前 lifetime 播种）。旧版聚合快照按
		// 高水位/淘汰基线重建 prev：不同步时精确 lifetime 与聚合基线脱节，
		// 未变化聚合一并重放为新流量（普通精确序列 100 -> 200；基线重建后
		// 新增精确流量 110 -> 120）。对账观察不增长 lifetime，不同步基线。
		if hw, ok := s.gwHighWater[hwKey]; ok {
			hw.Counts.Requests += d.Requests
			hw.Counts.Errors += d.Errors
			hw.Counts.PromptTokens += d.PromptTokens
			hw.Counts.CompletionTokens += d.CompletionTokens
			hw.UpdatedAt = now.Unix()
			s.gwHighWater[hwKey] = hw
		} else if bl, ok := s.gwEvictedBaseline[hwKey]; ok {
			bl.Counts.Requests += d.Requests
			bl.Counts.Errors += d.Errors
			bl.Counts.PromptTokens += d.PromptTokens
			bl.Counts.CompletionTokens += d.CompletionTokens
			bl.UpdatedAt = now.Unix()
			s.gwEvictedBaseline[hwKey] = bl
		} else {
			s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: se.Requests, Errors: se.Errors,
					PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
				},
				UpdatedAt: now.Unix(),
			}
			// R13-P1-01：回退基线随新精确观察重新播种，序列级丢失标记失效。
			se.GwPreciseLostBaseline = false
		}
	}
	if atUnix > se.LastSeen { // LastSeen 单调：较旧观察不得回拨。
		se.LastSeen = atUnix
	}
	se.UpdatedAt = now.Unix()
	se.Approximate = se.Approximate || approximate
	if !obsBucketSuppressed {
		addBucket(se.Minute, minuteKey(atUnix), d)
		addBucket(se.Hour, hourKey(atUnix), d)
	}
	s.gen++
	s.unsavedReqs += int(d.Requests)
	force := s.unsavedReqs >= aiIPStatsFlushEvery
	s.mu.Unlock()
	s.persistLocked(force)
	return true
}

// ingestGatewayLegacyTx 旧 Agent 轮询的完整事务（P1-04/P1-05/P1-06）：recent
// 去重、聚合重叠对账、高水位变更、计数、桶与代际递增在同一次锁持有内提交。
// 异步落盘快照不可能捕获 "recent 已接受而高水位未推进" 的中间状态；重启后
// 重放同一快照不会双重计数。
//
// 增量语义（先比较后相减，uint64 永不回绕）：
//   - 字段 cur >= prev：增量 = cur - prev；
//   - 字段 cur < prev（滚动队列缩水）：该字段无法确立新流量，增量 0，高水位保留
//     旧值（spec：保留上次观察，不虚构新请求）；
//   - 全字段归零（网关重启清空队列）：高水位与聚合边界归零，其后整个聚合计为
//     新流量；即使增量全零也递增代际并标脏（P1-06：归零重置不得静默丢失）；
//   - 聚合无变化：零增量，不虚构。
//
// covered 扣减：recent_requests 新接受记录已按指纹计入序列，聚合增量先扣除其
// 重叠部分（P1-04：绝不把重叠 recent 样本与完整网关聚合整体相加）。聚合增量
// 中无指纹代表部分累加进 gwAggBoundary 迁移边界，供后续精确批次对账。
func (s *aiIPStatsStore) ingestGatewayLegacyTx(nodeID, serviceID string, gw *protocol.AIGatewayMonitor, now time.Time) {
	type recentItem struct {
		ip, fp, fpPre, fp1 string
		d                  aiIPBucketCounts
		at                 int64
	}
	var recents []recentItem
	for _, rr := range gw.RecentRequests {
		// R21-P1-08：规范形态入库（序列键/指纹/高水位键同口径）。
		ip := aiIPNormalizeIP(rr.ClientIP)
		if ip == "" || net.ParseIP(ip) == nil {
			continue
		}
		finished := int64(rr.FinishedAtUnix)
		if finished <= 0 || finished > now.Unix()+300 {
			continue
		}
		if rr.PromptTokens < 0 || rr.CompletionTokens < 0 {
			continue
		}
		recents = append(recents, recentItem{
			ip:    ip,
			fp:    aiGatewayFingerprint(nodeID, serviceID, ip, rr.RequestID, rr.FinishedAtUnix, rr.Status),
			fpPre: aiGatewayFingerprintPreStatus(nodeID, serviceID, ip, rr.RequestID, rr.FinishedAtUnix, rr.Status),
			fp1:   aiGatewayFingerprintV1(nodeID, serviceID, ip, rr.RequestID, rr.FinishedAtUnix, rr.Status),
			d: aiIPBucketCounts{
				Requests:         1,
				Errors:           boolToU64(rr.Status >= 400),
				PromptTokens:     uint64(max64(int64(rr.PromptTokens), 0)),
				CompletionTokens: uint64(max64(int64(rr.CompletionTokens), 0)),
			},
			at: finished,
		})
	}
	type cipItem struct {
		ip  string
		cur aiIPBucketCounts
	}
	var cips []cipItem
	cipsByIP := make(map[string]bool, len(gw.ClientIPs))
	// R22-P1-11：同一快照内规范形态相同的别名条目（展开/压缩 IPv6）先合并计数
	// 再做高水位增量：旧 Agent 按原始拼写聚合 client_ips，两别名是不相交请求，
	// 逐条对同一高水位处理会把后一条目当缩水（增量 0，7 + 4 只计 7）。
	cipIndex := make(map[string]int, len(gw.ClientIPs))
	for _, cip := range gw.ClientIPs {
		// R21-P1-08：同上规范化。
		ip := aiIPNormalizeIP(cip.IP)
		if ip == "" || net.ParseIP(ip) == nil {
			continue
		}
		cipsByIP[ip] = true
		cur := aiIPBucketCounts{
			Requests: cip.Requests, Errors: cip.Errors,
			PromptTokens: cip.PromptTokens, CompletionTokens: cip.CompletionTokens,
		}
		if idx, ok := cipIndex[ip]; ok {
			cips[idx].cur.Requests += cur.Requests
			cips[idx].cur.Errors += cur.Errors
			cips[idx].cur.PromptTokens += cur.PromptTokens
			cips[idx].cur.CompletionTokens += cur.CompletionTokens
			continue
		}
		cipIndex[ip] = len(cips)
		cips = append(cips, cipItem{ip: ip, cur: cur})
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	covered := make(map[string]*aiGatewayRecentAcc)
	changed := false
	var acceptedReqs int
	nowUnix := now.Unix()
	// R2-P1-02（R10 反例 B）：GwBaselineLost 序列在 recent_requests 处理之前先
	// 转换为 count-only 对账边界：时间界限 = 历史 LastSeen，完成时间晚于 LastSeen
	// 的 recent 观察是真正的新流量（正常计数），不晚于的与历史聚合重叠，对账
	// 消耗预算而不叠加在 lifetime 累加器之上。无任何估计器/基线可用时以当前
	// 聚合保守重建基线（增量 0），不得把整个聚合重放为新流量（100 -> 200）。
	// R2-P1-02（R11 反例 D）：预覆盖范围必须是 ClientIPs 与 recent_requests 的
	// IP 并集——旧 Agent 可合法上报 recent_requests 中出现但被有界聚合 IP 列表
	// 省略的 IP（internal/agent/ai_parsers.go 独立限长）；遗漏者跳过边界重建后
	// 重叠 recent 观察直接 lifetime+1（100 -> 101）。
	lostConservative := make(map[string]bool)
	recentsByIP := make(map[string]bool, len(recents))
	prepassIPs := make([]string, 0, len(cips)+len(recents))
	prepassSeen := make(map[string]bool, len(cips)+len(recents))
	for _, c := range cips {
		if !prepassSeen[c.ip] {
			prepassSeen[c.ip] = true
			prepassIPs = append(prepassIPs, c.ip)
		}
	}
	for _, r := range recents {
		recentsByIP[r.ip] = true
		if !prepassSeen[r.ip] {
			prepassSeen[r.ip] = true
			prepassIPs = append(prepassIPs, r.ip)
		}
	}
	for _, ip := range prepassIPs {
		gse := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]
		if gse == nil || (!gse.GwBaselineLost && !gse.GwPreciseLostBaseline) {
			continue
		}
		hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + ip
		_, hasHW := s.gwHighWater[hwKey]
		_, hasBL := s.gwEvictedBaseline[hwKey]
		hadBaselineLost := gse.GwBaselineLost
		gse.GwBaselineLost = false
		gse.GwPreciseLostBaseline = false
		if hasHW || hasBL {
			continue
		}
		lostConservative[hwKey] = true
		// R2-P1-02（R12 反例 E）：recent_requests 中出现的 IP（即使被 ClientIPs
		// 省略）不会进入下方聚合循环，lostConservative 无从消费；重启后该 IP 以
		// 未变化聚合返回时 prev 默认 0，整个聚合重放为新流量（100 -> 200）。
		// 以当前聚合总量播种淘汰基线（同 acceptGatewayObsTx 的 R11 反例 C 播种）：
		// 后续未变化聚合以该基线为 prev（增量 0），随文档持久化跨重启成立。
		if recentsByIP[ip] {
			s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: gse.Requests, Errors: gse.Errors,
					PromptTokens: gse.PromptTokens, CompletionTokens: gse.CompletionTokens,
				},
				UpdatedAt: nowUnix,
			}
		}
		// R13-P1-01：count-only 对账预算仅适用于历史未指纹聚合流量
		// （GwBaselineLost）；精确-only 回退基线丢失（GwPreciseLostBaseline）
		// 无历史未指纹聚合请求，不创建预算。
		if hadBaselineLost && len(s.gwAggBoundary[hwKey]) == 0 && gse.Requests > 0 {
			createdAt := gse.LastSeen
			if createdAt <= 0 {
				createdAt = nowUnix
			}
			s.gwAggBoundary[hwKey] = []aiGatewayAggBoundaryEntry{{
				Count: gse.Requests, CreatedAt: createdAt, LegacyCountOnly: true,
			}}
			// R13-P1-01/R14：count-only 预算代表历史未指纹聚合流量。
			gse.GwLegacyAggregate = true
		}
	}
	for _, r := range recents {
		if _, dup := s.gatewaySeen[r.fp]; dup {
			// R10-P1-02：持续被观察的指纹刷新收录时间（不得因 24h 过期重计）。
			s.gatewaySeen[r.fp] = nowUnix
			s.dirty = true
			continue
		}
		// R22-P1-12：fmt < 9 文档持久化的旧 V2 格式指纹（状态码无条件计入）
		// 兼容期继续参与去重（命中即刷新，同时以当前格式登记）。
		if r.fpPre != "" && r.fpPre != r.fp {
			if _, dup := s.gatewaySeen[r.fpPre]; dup {
				s.gatewaySeen[r.fpPre] = nowUnix
				s.gatewaySeen[r.fp] = nowUnix
				s.dirty = true
				continue
			}
		}
		// R3-P1-02：V1 旧格式指纹在保留期内同样参与去重；命中即消费删除，
		// 新接受观察不写入 V1 集合。
		if r.fp1 != "" && r.fp1 != r.fp {
			if _, dup := s.gatewaySeenV1[r.fp1]; dup {
				delete(s.gatewaySeenV1, r.fp1)
				s.gatewaySeen[r.fp] = nowUnix // 以 V2 格式登记，重启重放同样去重。
				continue
			}
		}
		s.gatewaySeen[r.fp] = nowUnix
		key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: r.ip}
		se := s.seriesLocked(key, now)
		// R2-P1-02（R10）：与迁移边界对账（历史聚合-only 预算），同精确路径。
		reconciled, obsBucketSuppressed := s.reconcileAggBoundaryLocked(aiStatsKey(nodeID, serviceID)+"|gw|"+r.ip, se, r.d, r.at)
		if !reconciled {
			se.Requests += r.d.Requests
			se.Errors += r.d.Errors
			se.PromptTokens += r.d.PromptTokens
			se.CompletionTokens += r.d.CompletionTokens
		}
		if r.at > se.LastSeen {
			se.LastSeen = r.at
		}
		se.UpdatedAt = nowUnix
		// 旧 Agent 回退路径整体为估算（spec §2.4：结果行标记 approximate=true）。
		se.Approximate = true
		if !obsBucketSuppressed {
			addBucket(se.Minute, minuteKey(r.at), r.d)
			addBucket(se.Hour, hourKey(r.at), r.d)
		}
		if !reconciled {
			// 只有真正新观察参与聚合增量重叠扣减（P1-04）；对账观察属历史
			// 聚合，不属于本次轮询的聚合增量。
			acc := covered[r.ip]
			if acc == nil {
				acc = &aiGatewayRecentAcc{}
				covered[r.ip] = acc
			}
			acc.reqs += r.d.Requests
			acc.errs += r.d.Errors
			acc.pt += r.d.PromptTokens
			acc.ct += r.d.CompletionTokens
		}
		if !reconciled && !cipsByIP[r.ip] {
			// R2-P1-02（R13 反例 I）：recent-only IP（本次 ClientIPs 省略，旧 Agent
			// 独立限长可合法产生）recent 接受后无任何持久化重叠状态：因无关流量
			// 变动重进聚合 Top-N 时 prev 默认 0，聚合与 recent 重叠部分整体重计为
			// 新流量（1 -> 3）。以当前 lifetime 播种淘汰基线（随文档持久化，跨重启
			// 成立；后续未变化/增长聚合以该基线为 prev 并经 covered 扣减）。
			// R2-P1-02（R14 反例 J）：每条新接受的 recent-only 观察都推进回退基线
			// （无基线时播种，已有基线时同步增量），不只播种第一条：2+ 条 recent-only
			// 观察后进入聚合 Top-32 时基线必须覆盖全部已接受观察，否则聚合增量重复
			// 计入未覆盖部分（2 -> 4）。
			// R2-P1-02（R15 反例 L）：存在活动高水位时同样逐条推进（requests/errors/
			// 双 token 全维度，并刷新 UpdatedAt），与 !hasHW 时的回退基线记账一致：
			// 否则 X 以聚合重进 Top-32 时 prev 停在陈旧值，聚合增量重复计入未被
			// covered 覆盖的 recent 部分（covered 只扣本次轮询新接受观察，1 -> 2 后
			// 聚合 3 只扣 1，lifetime 4）。
			hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + r.ip
			if hw, hasHW := s.gwHighWater[hwKey]; hasHW {
				hw.Counts.Requests += r.d.Requests
				hw.Counts.Errors += r.d.Errors
				hw.Counts.PromptTokens += r.d.PromptTokens
				hw.Counts.CompletionTokens += r.d.CompletionTokens
				hw.UpdatedAt = nowUnix
				s.gwHighWater[hwKey] = hw
			} else if bl, hasBL := s.gwEvictedBaseline[hwKey]; hasBL {
				bl.Counts.Requests += r.d.Requests
				bl.Counts.Errors += r.d.Errors
				bl.Counts.PromptTokens += r.d.PromptTokens
				bl.Counts.CompletionTokens += r.d.CompletionTokens
				bl.UpdatedAt = nowUnix
				s.gwEvictedBaseline[hwKey] = bl
			} else {
				s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
					Counts: aiIPBucketCounts{
						Requests: se.Requests, Errors: se.Errors,
						PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
					},
					UpdatedAt: nowUnix,
				}
			}
		}
		acceptedReqs += int(r.d.Requests)
		changed = true
	}
	if len(s.gatewaySeen)+len(s.gatewaySeenV1) > maxAIGatewaySeen {
		s.trimGatewaySeenLocked()
	}
	hwBase := aiStatsKey(nodeID, serviceID) + "|gw"
	for _, c := range cips {
		hwKey := hwBase + "|" + c.ip
		prevEntry, hasHW := s.gwHighWater[hwKey]
		if !hasHW {
			// R2-P1-02/R4：估计器被上限/过期裁剪但序列存活：以最后观测总量
			// 重建基线，未变化的后续聚合不得整体重放为新流量。
			if bl, ok := s.gwEvictedBaseline[hwKey]; ok {
				prevEntry = bl
			} else if lostConservative[hwKey] {
				// R2-P1-02（R6/R9/R10）：估计器丢失且无淘汰基线（前置 pass 已把
				// GwBaselineLost 转换为对账边界/清除标记）：以当前聚合保守重建
				// 基线（增量 0），不得把整个聚合重放为新流量（100 -> 200）。
				// 丢失窗口内增长的流量保守丢弃（序列已标 approximate）。
				prevEntry = aiGatewayHWEntry{Counts: c.cur, UpdatedAt: nowUnix}
			}
		}
		prev := prevEntry.Counts
		var d aiIPBucketCounts
		if c.cur.Requests == 0 && c.cur.Errors == 0 && c.cur.PromptTokens == 0 && c.cur.CompletionTokens == 0 {
			// 计数器重置：高水位、迁移边界与淘汰基线归零。
			s.gwHighWater[hwKey] = aiGatewayHWEntry{UpdatedAt: nowUnix}
			delete(s.gwAggBoundary, hwKey)
			delete(s.gwEvictedBaseline, hwKey)
			changed = true
		} else {
			if c.cur.Requests >= prev.Requests {
				d.Requests = c.cur.Requests - prev.Requests
			}
			if c.cur.Errors >= prev.Errors {
				d.Errors = c.cur.Errors - prev.Errors
			}
			if c.cur.PromptTokens >= prev.PromptTokens {
				d.PromptTokens = c.cur.PromptTokens - prev.PromptTokens
			}
			if c.cur.CompletionTokens >= prev.CompletionTokens {
				d.CompletionTokens = c.cur.CompletionTokens - prev.CompletionTokens
			}
			hwNext := aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests:         maxU64(prev.Requests, c.cur.Requests),
					Errors:           maxU64(prev.Errors, c.cur.Errors),
					PromptTokens:     maxU64(prev.PromptTokens, c.cur.PromptTokens),
					CompletionTokens: maxU64(prev.CompletionTokens, c.cur.CompletionTokens),
				},
				UpdatedAt: nowUnix,
			}
			if hwNext != s.gwHighWater[hwKey] {
				changed = true
			}
			s.gwHighWater[hwKey] = hwNext
			delete(s.gwEvictedBaseline, hwKey) // 存活条目接管基线。
			if cov := covered[c.ip]; cov != nil {
				d.Requests -= minU64(d.Requests, cov.reqs)
				d.Errors -= minU64(d.Errors, cov.errs)
				d.PromptTokens -= minU64(d.PromptTokens, cov.pt)
				d.CompletionTokens -= minU64(d.CompletionTokens, cov.ct)
			}
			// P1-04（R3/R4）：聚合-only 部分按全部计数维度累加进迁移边界队列，
			// 按聚合增量落入的桶位置分条记录（仅同 (MinuteAt, HourAt) 条目合并，
			// 多分钟聚合各自成条），并记录边界时间 CreatedAt。精确批次逐条对账
			// 时按条同步扣减 lifetime、错误/token 与对应桶贡献。
			if d.Requests > 0 || d.Errors > 0 || d.PromptTokens > 0 || d.CompletionTokens > 0 {
				q := s.gwAggBoundary[hwKey]
				mAt, hAt := minuteKey(nowUnix), hourKey(nowUnix)
				coalesced := false
				if n := len(q); n > 0 {
					last := &q[n-1]
					if !last.LegacyCountOnly && last.MinuteAt == mAt && last.HourAt == hAt {
						last.Count += d.Requests
						last.Errors += d.Errors
						last.PromptTokens += d.PromptTokens
						last.CompletionTokens += d.CompletionTokens
						last.CreatedAt = nowUnix
						coalesced = true
					}
				}
				if !coalesced {
					q = append(q, aiGatewayAggBoundaryEntry{
						Count: d.Requests, Errors: d.Errors,
						PromptTokens: d.PromptTokens, CompletionTokens: d.CompletionTokens,
						MinuteAt: mAt, HourAt: hAt, CreatedAt: nowUnix,
					})
				}
				// 有界 FIFO：超出条目上限丢弃最旧桶贡献（保守：序列标记近似）。
				for len(q) > aiGatewayAggBoundaryMaxEntries {
					q = q[1:]
					s.markSeriesApproximateLocked(hwKey)
				}
				s.gwAggBoundary[hwKey] = q
			}
		}
		if d.Requests == 0 && d.Errors == 0 && d.PromptTokens == 0 && d.CompletionTokens == 0 {
			continue // 聚合无变化：保留上次观察，不虚构新请求。
		}
		key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: c.ip}
		se := s.seriesLocked(key, now)
		se.Requests += d.Requests
		se.Errors += d.Errors
		se.PromptTokens += d.PromptTokens
		se.CompletionTokens += d.CompletionTokens
		if nowUnix > se.LastSeen {
			se.LastSeen = nowUnix
		}
		se.UpdatedAt = nowUnix
		se.Approximate = true
		// R13-P1-01/R14：聚合增量进入 lifetime 即记录未指纹聚合来源（独立于
		// Approximate 置信指示，供回退基线裁剪的来源分类与启动播种跳过）。
		se.GwLegacyAggregate = true
		addBucket(se.Minute, minuteKey(nowUnix), d)
		addBucket(se.Hour, hourKey(nowUnix), d)
		acceptedReqs += int(d.Requests)
		changed = true
	}
	if len(s.gwHighWater) > maxAIGatewayHighWater {
		s.trimGatewayHighWaterLocked()
	}
	if changed {
		s.gen++
		s.unsavedReqs += acceptedReqs
		force := s.unsavedReqs >= aiIPStatsFlushEvery
		s.mu.Unlock()
		s.persistLocked(force)
		return
	}
	s.mu.Unlock()
}

func minU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

func boolToU64(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// persistLocked 标记脏数据并按节流异步落盘（调用方可不持锁）。force=true 时
// 绕过 30s 节流（每 50 次接受观察 / 周期 ticker）。
func (s *aiIPStatsStore) persistLocked(force bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.path == "" || s.closed {
		s.mu.Unlock()
		return
	}
	s.dirty = true
	if s.flushing {
		s.mu.Unlock()
		return
	}
	if !force && time.Since(s.lastSave) < aiIPStatsPersistEvery {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	gen := s.gen
	s.writers.add()
	s.mu.Unlock()
	go func() {
		defer s.writers.done()
		s.writeSnapshot(gen)
	}()
}

func (s *aiIPStatsStore) snapshotDocLocked() aiIPStatsFileDoc {
	doc := aiIPStatsFileDoc{
		Version:        2,
		Generated:      time.Now().Unix(),
		GatewaySeenFmt: aiGatewaySeenFmtCurrent,
		Services:       make(map[string]map[string]aiIPStatEntry),
		GatewaySeen:    make([]string, 0, len(s.gatewaySeen)),
	}
	for k, se := range s.data {
		if se.Requests == 0 {
			continue
		}
		// 桶 map 深拷贝：异步写盘 goroutine 序列化期间主 goroutine 可继续
		// addBucket 变更活 map（race 修复）。
		minute := make(map[int64]aiIPBucketCounts, len(se.Minute))
		for ts, b := range se.Minute {
			minute[ts] = b
		}
		hour := make(map[int64]aiIPBucketCounts, len(se.Hour))
		for ts, b := range se.Hour {
			hour[ts] = b
		}
		doc.Series = append(doc.Series, aiIPSeriesPersist{
			NodeID: k.NodeID, ServiceID: k.ServiceID, Source: k.Source, IP: k.IP,
			Requests: se.Requests, Errors: se.Errors,
			PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
			LastSeen: se.LastSeen, Approximate: se.Approximate, Legacy: se.Legacy,
			GwBaselineLost:        se.GwBaselineLost,
			GwPreciseLostBaseline: se.GwPreciseLostBaseline,
			GwLegacyAggregate:     se.GwLegacyAggregate,
			Minute:                minute, Hour: hour,
		})
		// 旧版结构兼容：proxy lifetime 计数同时写入 services（旧 Master 可读）。
		if k.Source == protocol.AIIPSourceProxy {
			svcKey := aiStatsKey(k.NodeID, k.ServiceID)
			if doc.Services[svcKey] == nil {
				doc.Services[svcKey] = make(map[string]aiIPStatEntry)
			}
			doc.Services[svcKey][k.IP] = aiIPStatEntry{Requests: se.Requests, LastSeen: se.LastSeen}
		}
	}
	// 指纹持久化为 "哈希|收录时间" 串列表（不存原始 request ID；收录时间随文档
	// 保存，重启后 24h 保留期按原收录时间计算，不以加载时间顶替）。V1 旧格式
	// 指纹以 "哈希|收录时间|1" 标记保留（R3-P1-02 有界兼容过渡）。
	fps := make([]string, 0, len(s.gatewaySeen)+len(s.gatewaySeenV1))
	for fp, ts := range s.gatewaySeen {
		fps = append(fps, fmt.Sprintf("%s|%d", fp, ts))
	}
	for fp, ts := range s.gatewaySeenV1 {
		fps = append(fps, fmt.Sprintf("%s|%d|%d", fp, ts, aiGatewaySeenFmtV1))
	}
	sort.Strings(fps)
	doc.GatewaySeen = fps
	hws := make([]string, 0, len(s.gwHighWater)+len(s.gwEvictedBaseline))
	for key := range s.gwHighWater {
		hws = append(hws, key)
	}
	for key := range s.gwEvictedBaseline {
		hws = append(hws, key)
	}
	sort.Strings(hws)
	for _, key := range hws {
		if hw, ok := s.gwHighWater[key]; ok {
			doc.GatewayHighWater = append(doc.GatewayHighWater, aiIPHighWaterPersist{
				Key: key, Requests: hw.Counts.Requests, Errors: hw.Counts.Errors,
				PromptTokens: hw.Counts.PromptTokens, CompletionTokens: hw.Counts.CompletionTokens,
				UpdatedAt: hw.UpdatedAt,
			})
		}
		if hw, ok := s.gwEvictedBaseline[key]; ok {
			doc.GwEvictedBaseline = append(doc.GwEvictedBaseline, aiIPHighWaterPersist{
				Key: key, Requests: hw.Counts.Requests, Errors: hw.Counts.Errors,
				PromptTokens: hw.Counts.PromptTokens, CompletionTokens: hw.Counts.CompletionTokens,
				UpdatedAt: hw.UpdatedAt,
			})
		}
	}
	for key, q := range s.gwAggBoundary {
		for _, b := range q {
			if b.Count == 0 {
				continue
			}
			doc.GwAggBoundary = append(doc.GwAggBoundary, aiIPAggBoundaryPersist{
				Key: key, Count: b.Count, Errors: b.Errors,
				PromptTokens: b.PromptTokens, CompletionTokens: b.CompletionTokens,
				MinuteAt: b.MinuteAt, HourAt: b.HourAt, CreatedAt: b.CreatedAt,
			})
		}
	}
	// 稳定排序：同键条目保持内存队列原序（FIFO），重启后按序恢复；不稳定
	// 排序会令同键多桶条目的对账顺序在重启间漂移（P1-04/R5）。
	sort.SliceStable(doc.GwAggBoundary, func(i, j int) bool { return doc.GwAggBoundary[i].Key < doc.GwAggBoundary[j].Key })
	return doc
}

func (s *aiIPStatsStore) writeSnapshot(gen uint64) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	// R2-P1-02（R3）：先做保留期/上限裁剪再构建快照，被裁剪状态不得存活于
	// 本次磁盘写入。
	s.mu.Lock()
	s.trimExpiredLocked(time.Now())
	loadFailed := s.loadFailed
	doc := s.snapshotDocLocked()
	path := s.path
	s.mu.Unlock()

	var writeErr error
	marshalOK := true
	if loadFailed {
		// R12-P1-01：启动加载失败（读取/解码错误），拒绝覆盖既有文件：
		// Flush/Close 经 loadFailed 报错（R13-P2-01：无流量时 dirty 未置位），
		// 原始盘上字节保留待事后恢复。
		writeErr = fmt.Errorf("ai-ip-stats 启动加载失败，拒绝覆盖 %s", path)
	} else {
		raw, err := json.Marshal(doc)
		if err != nil {
			marshalOK = false
		} else {
			writeErr = writeFileAtomic(path, raw)
		}
	}

	s.mu.Lock()
	s.flushing = false
	if marshalOK && writeErr == nil {
		s.lastSave = time.Now()
		if s.gen == gen {
			s.dirty = false
			s.unsavedReqs = 0
		}
	}
	s.mu.Unlock()
}

// persist 强制同步落盘（测试与 Close 路径使用）：触发一次异步写并等待其完成，
// 返回时磁盘内容必为当前内存快照。
func (s *aiIPStatsStore) persist() {
	if s == nil {
		return
	}
	s.persistLocked(true)
	_ = s.Flush()
}

// Flush 供 Close 时强制落盘（同步执行）。先等待在途异步落盘（writers），再同步
// 写当前快照：Close 返回后不再有任何写盘活动。启动加载失败（loadFailed）时
// writeSnapshot 拒绝覆盖既有文件（R13-P2-01：无流量时 dirty 从未置位，不能仅
// 以 dirty 判定成功），本函数据此返回错误。
func (s *aiIPStatsStore) Flush() error {
	if s == nil {
		return nil
	}
	s.writers.wait()
	s.mu.Lock()
	if s.path == "" {
		s.mu.Unlock()
		return nil
	}
	s.flushing = true
	gen := s.gen
	s.mu.Unlock()
	s.writeSnapshot(gen)
	s.mu.Lock()
	dirty := s.dirty
	loadFailed := s.loadFailed
	s.mu.Unlock()
	if dirty || loadFailed {
		return fmt.Errorf("ai-ip-stats 最终落盘失败")
	}
	return nil
}

// Close 停止接受新记账、停周期 ticker、join 在途写盘并做最终同步落盘。
func (s *aiIPStatsStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	select {
	case <-s.tickerDone:
	default:
		close(s.tickerDone)
	}
	s.tickerWG.Wait()
	return s.Flush()
}

// ---------------- 查询 ----------------

// aiIPQueryFilter 是一次 ip-stats 查询的过滤条件。
type aiIPQueryFilter struct {
	NodeID    string
	ServiceID string
	Source    string // "" = 两者；proxy / gateway
	IP        string
	Window    string // 30m / 1h / 24h / 7d / all（"" = all）
	FromUnix  int64
	GroupBy   string // ip / ip_source
}

type aiIPQueryRow struct {
	protocol.AIIPStat
	NodeID    string
	ServiceID string
}

type aiIPQueryResult struct {
	Rows      []aiIPQueryRow
	TotalRows int
	TotalIPs  int
	TotalReqs uint64
	Truncated bool
	Partial   bool
}

// windowSeconds 解析窗口字符串；未知/空返回 0（lifetime）。
func aiIPWindowSeconds(window string) int64 {
	switch window {
	case "30m":
		return 1800
	case "1h":
		return 3600
	case "24h":
		return 86400
	case "7d":
		return 7 * 86400
	default:
		return 0
	}
}

// query 按过滤条件聚合作授权观察。keep 在排序/截断之前生效（P0-02 语义）。
func (s *aiIPStatsStore) query(keep func(aiIPSeriesKey) bool, f aiIPQueryFilter, limit int) aiIPQueryResult {
	if s == nil {
		return aiIPQueryResult{}
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	type agg struct {
		ip, source             string
		mixedSource            bool
		requests, errs, pt, ct uint64
		lastSeen               int64
		approximate            bool
	}
	byIP := make(map[string]*agg)
	type ipSourceKey struct{ ip, source string }
	byIPSource := make(map[ipSourceKey]*agg)
	// R13-P2-01：启动加载失败的降级运行（内存为空/部分重建状态）查询完整性
	// 必须显式标记 partial，不得以 legacyLoad/窗口条件掩盖。
	partial := (f.Window != "" && f.Window != "all" && s.legacyLoad) || s.loadFailed

	winSec := aiIPWindowSeconds(f.Window)
	from := now.Unix() - winSec

	for k, se := range s.data {
		if keep != nil && !keep(k) {
			continue
		}
		if f.Source != "" && k.Source != f.Source {
			continue
		}
		if f.NodeID != "" && k.NodeID != f.NodeID {
			continue
		}
		if f.ServiceID != "" && k.ServiceID != f.ServiceID {
			continue
		}
		if f.IP != "" && k.IP != f.IP {
			continue
		}
		var reqs, errs, pt, ct uint64
		if winSec > 0 {
			if winSec <= 86400 {
				for ts, b := range se.Minute {
					if ts >= from {
						reqs += b.Requests
						errs += b.Errors
						pt += b.PromptTokens
						ct += b.CompletionTokens
					}
				}
			} else {
				for ts, b := range se.Hour {
					if ts >= from {
						reqs += b.Requests
						errs += b.Errors
						pt += b.PromptTokens
						ct += b.CompletionTokens
					}
				}
			}
			// R2-P1-02（R3）：窗口结果的 partial 同时反映估算不完整（序列被
			// 估计器裁剪/过期标记或 best-effort 归因），不仅限 legacy 导入。
			if se.Legacy || se.Approximate || (se.Requests > 0 && len(se.Minute) == 0 && len(se.Hour) == 0) {
				partial = true
			}
		} else {
			reqs, errs, pt, ct = se.Requests, se.Errors, se.PromptTokens, se.CompletionTokens
		}
		if reqs == 0 {
			continue
		}
		if f.GroupBy == "ip_source" {
			// 输出维度即聚合维度：(ip, source)。节点/服务身份不参与输出，跨节点
			// 同 IP 同来源合并为一行（P1-07：不再产生不可区分的重复行）。
			ak := ipSourceKey{ip: k.IP, source: k.Source}
			a, ok := byIPSource[ak]
			if !ok {
				a = &agg{ip: k.IP, source: k.Source}
				byIPSource[ak] = a
			}
			a.requests += reqs
			a.errs += errs
			a.pt += pt
			a.ct += ct
			if se.LastSeen > a.lastSeen {
				a.lastSeen = se.LastSeen
			}
			a.approximate = a.approximate || se.Approximate
		} else {
			a, ok := byIP[k.IP]
			if !ok {
				a = &agg{ip: k.IP}
				byIP[k.IP] = a
			}
			a.requests += reqs
			a.errs += errs
			a.pt += pt
			a.ct += ct
			if se.LastSeen > a.lastSeen {
				a.lastSeen = se.LastSeen
			}
			a.approximate = a.approximate || se.Approximate
			// 显式混合来源状态：一旦置混合即保持混合，不受 map 迭代顺序影响
			// （P1-07：混合行绝不指定任意来源）。
			if !a.mixedSource {
				if a.source == "" {
					a.source = k.Source
				} else if a.source != k.Source {
					a.mixedSource = true
					a.source = ""
				}
			}
		}
	}

	var out []aiIPQueryRow
	var total uint64
	ips := make(map[string]struct{})
	if f.GroupBy == "ip_source" {
		for ak, a := range byIPSource {
			total += a.requests
			ips[a.ip] = struct{}{}
			out = append(out, aiIPQueryRow{
				AIIPStat: protocol.AIIPStat{
					IP: a.ip, Requests: a.requests, LastSeenUnix: a.lastSeen,
					Source: ak.source, Errors: a.errs,
					PromptTokens: a.pt, CompletionTokens: a.ct, Approximate: a.approximate,
				},
			})
		}
	} else {
		for ip, a := range byIP {
			total += a.requests
			ips[ip] = struct{}{}
			out = append(out, aiIPQueryRow{
				AIIPStat: protocol.AIIPStat{
					IP: ip, Requests: a.requests, LastSeenUnix: a.lastSeen,
					Source: a.source, Errors: a.errs,
					PromptTokens: a.pt, CompletionTokens: a.ct, Approximate: a.approximate,
				},
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		return out[i].Source < out[j].Source
	})
	res := aiIPQueryResult{
		Rows: out, TotalRows: len(out), TotalIPs: len(ips), TotalReqs: total, Partial: partial,
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		res.Rows = out
		res.Truncated = true
	}
	return res
}
