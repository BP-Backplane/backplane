package master

// F-05 每服务持久化 AI 性能历史：分层存储（30m 原始采样 / 24h 分钟桶 / 30d 15 分钟桶），
// 按节点内稳定服务身份归档，进程重启不丢，落盘 DataDir/ai-history.json（节流 + 原子写）。
//
// 只存指标与身份元数据（名称/引擎/角色/来源），绝不存 prompt、凭据或环境变量。
// 采样缺失记为显式 gap 样本（missing != zero）：轮询失败或服务从快照消失都会落 gap，
// 覆盖率与桶内样本数由查询层据此计算 coverage_pct。

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const (
	aiHistFile               = "ai-history.json"
	aiHistPersistEvery       = 30 * time.Second
	aiHistMaxSeries          = 2048
	aiHistFineRetentionSec   = 30 * 60
	aiHistFineMaxSamples     = 200 // 15s 采样 ×200 ≈ 50min，覆盖 30m 原始层有余量
	aiHistMinRetentionSec    = 24 * 3600
	aiHistMinBucketSec       = 60
	aiHistMinMaxBuckets      = aiHistMinRetentionSec / aiHistMinBucketSec // 1440
	aiHistCoarseRetentionSec = 30 * 24 * 3600
	aiHistCoarseBucketSec    = 15 * 60
	aiHistCoarseMaxBuckets   = aiHistCoarseRetentionSec / aiHistCoarseBucketSec // 2880
)

// aiHistSample 是一条原始采样（15s 轮询一条）。Valid=false 表示本轮该服务无可用引擎指标；
// Gap=true 表示该服务本轮未出现在节点快照中（或节点轮询失败），显式标记缺失。
type aiHistSample struct {
	T       int64   `json:"t"`
	Valid   bool    `json:"v,omitempty"`
	Gap     bool    `json:"gap,omitempty"`
	Gen     float64 `json:"g,omitempty"`
	Prompt  float64 `json:"p,omitempty"`
	TTFT    float64 `json:"tt,omitempty"`
	TPOT    float64 `json:"tp,omitempty"`
	E2E     float64 `json:"e2e,omitempty"`
	QTime   float64 `json:"qt,omitempty"`
	Prefill float64 `json:"pf,omitempty"`
	Run     int     `json:"r,omitempty"`
	Wait    int     `json:"w,omitempty"`
	KV      float64 `json:"kv,omitempty"`
	Prefix  float64 `json:"ph,omitempty"`
	Preempt float64 `json:"pr,omitempty"`
	// R21-P1-02/03/04/05：分指标观测标记（ObsVer=1 起归档的采样携带）。
	// TTFTObs/TPOTObs：该采样是一次新鲜的 TTFT/TPOT 窗口观测（SampleValid、
	// 对应均值为正，且 Agent 显式窗口计数缺失（legacy 回退）或 >0——显式
	// count=0 的 idle 窗口只报 lifetime 均值回退，不构成新观测）。
	// GenObs：generation 吞吐在本窗口有测量源（计数器在场，含测得 0 速率的
	// 停滞区间）。WaitObs：排队 gauge 本轮在场（含观测到 0）。
	// ObsVer==0（升级前落盘的旧采样）查询层回退旧语义：正值即观测。
	ObsVer  int  `json:"ov,omitempty"`
	TTFTObs bool `json:"tfo,omitempty"`
	TPOTObs bool `json:"tpo,omitempty"`
	GenObs  bool `json:"gfo,omitempty"`
	WaitObs bool `json:"wfo,omitempty"`
	// S1 网关累计计数器窗口增量：GatewayValid=false 表示该采样无可用网关观测
	//（计数器缺失/复位间隔/不一致区间），与指标 valid 独立。
	GatewayValid    bool    `json:"gwv,omitempty"`
	GatewayRequests float64 `json:"gwr,omitempty"`
	GatewayErrors   float64 `json:"gwe,omitempty"`
	// PreemptObs（R22-P1-07）：抢占计数器本轮在场（Agent 显式 PreemptValid，
	// 含观测到 0；legacy 采样回退正值即观测）。抢占告警恢复要求新鲜抢占
	// 证据，计数器消失（PreemptObs=false）不得构成恢复证据。
	PreemptObs bool `json:"pfo,omitempty"`
	// ReqT/ErrT 是网关累计请求/错误计数器（如 vllm-pjh pd_proxy_requests_total）。
	// S5 诊断据此做 5 分钟窗口错误率骤升评估；非网关服务恒为 0（omitempty 不入盘）。
	ReqT float64 `json:"rt,omitempty"`
	ErrT float64 `json:"et,omitempty"`
}

// aiHistBucket 是分钟/15 分钟聚合桶：保存各指标的和与样本计数，查询时还原均值/最大值。
// FirstTS/LastTS 记录桶内第一条/最后一条原始采样的时间戳（含 gap；随盘持久化）：
// 桶按窗口边界划界时用确定性 cum 划分精确归属每条采样（R7-A P1-01），无该字段的
// 旧数据回退均匀比例划分。
type aiHistBucket struct {
	T          int64   `json:"t"`
	N          int     `json:"n"`
	FirstTS    int64   `json:"fts,omitempty"`
	LastTS     int64   `json:"lts,omitempty"`
	Valid      int     `json:"v,omitempty"`
	Gaps       int     `json:"gaps,omitempty"`
	MaxTTFT    float64 `json:"mt,omitempty"`
	MaxGen     float64 `json:"mg,omitempty"`
	SumGen     float64 `json:"sg,omitempty"`
	SumPrompt  float64 `json:"sp,omitempty"`
	SumTTFT    float64 `json:"st,omitempty"`
	SumTPOT    float64 `json:"stp,omitempty"`
	SumE2E     float64 `json:"se,omitempty"`
	SumQTime   float64 `json:"sq,omitempty"`
	SumPre     float64 `json:"su,omitempty"`
	SumPrefill float64 `json:"sfp,omitempty"`
	SumKV      float64 `json:"sk,omitempty"`
	SumPrefix  float64 `json:"sf,omitempty"`
	RunSum     int     `json:"sr,omitempty"`
	WaitSum    int     `json:"sw,omitempty"`
	// R21-P1-02：分指标有效观测数（折叠时按采样的分指标观测标记精确累计）。
	// 查询层（foldAIBucket）优先用它们做分指标均值分母；升级前落盘的旧桶
	// （计数为 0）回退「和 >0 按 Valid 近似」的旧语义。
	TTFTCount  int `json:"tfc,omitempty"`
	TPOTCount  int `json:"tpc,omitempty"`
	GenCount   int `json:"gc,omitempty"`
	QueueCount int `json:"qc,omitempty"`
	// PreemptCount（R22-P1-07）：抢占计数器在场的观测数（含观测到 0）。
	PreemptCount int `json:"pc,omitempty"`
	// ObsVer（R22-P1-03）：分指标计数格式版本（1 = 携带精确分指标计数）。
	// ObsVer>0 的桶在查询层绝不回退「和 >0 按 Valid 近似」的旧语义：
	// 全 idle 桶（TTFTCount=0、SumTTFT>0）不得被误判为旧桶。
	ObsVer int `json:"ov,omitempty"`
	// S1 网关请求/错误窗口增量聚合：GwValid 为网关有效采样数，
	// SumGwReq/SumGwErr 为窗口内请求/错误增量之和。
	GwValid  int     `json:"gwv,omitempty"`
	SumGwReq float64 `json:"gwr,omitempty"`
	SumGwErr float64 `json:"gwe,omitempty"`
}

func (b *aiHistBucket) fold(s aiHistSample) {
	b.N++
	if b.FirstTS == 0 || s.T < b.FirstTS {
		b.FirstTS = s.T
	}
	if s.T > b.LastTS {
		b.LastTS = s.T
	}
	if s.Gap {
		b.Gaps++
		return
	}
	if s.Valid {
		b.Valid++
	}
	b.SumGen += s.Gen
	b.SumPrompt += s.Prompt
	b.SumTTFT += s.TTFT
	b.SumTPOT += s.TPOT
	b.SumE2E += s.E2E
	b.SumQTime += s.QTime
	b.SumPre += s.Preempt
	b.SumPrefill += s.Prefill
	b.SumKV += s.KV
	b.SumPrefix += s.Prefix
	b.RunSum += s.Run
	b.WaitSum += s.Wait
	// R21-P1-02：分指标观测数按采样标记精确累计（gap 采样已提前返回）。
	if s.TTFTObs {
		b.TTFTCount++
	}
	if s.TPOTObs {
		b.TPOTCount++
	}
	if s.GenObs {
		b.GenCount++
	}
	if s.WaitObs {
		b.QueueCount++
	}
	if s.PreemptObs {
		b.PreemptCount++
	}
	if s.ObsVer > b.ObsVer {
		b.ObsVer = s.ObsVer
	}
	if s.GatewayValid {
		b.GwValid++
		b.SumGwReq += s.GatewayRequests
		b.SumGwErr += s.GatewayErrors
	}
	if s.TTFT > b.MaxTTFT {
		b.MaxTTFT = s.TTFT
	}
	if s.Gen > b.MaxGen {
		b.MaxGen = s.Gen
	}
}

type aiHistorySeries struct {
	NodeID    string `json:"node_id"`
	Key       string `json:"key"`
	RecordID  string `json:"record_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Engine    string `json:"engine,omitempty"`
	Role      string `json:"role,omitempty"`
	Source    string `json:"source,omitempty"`
	UpdatedAt int64  `json:"updated_at_unix"`
	// LastValidTS/LastGwValidTS（P1-01 R3）：最近一次产生有效指标观测 / 有效网关
	// 观测的快照时间。UpdatedAt 随服务记录出现即推进（含无指标载荷的轮次），
	// 不能单独作为恢复证据新鲜度基准；恢复判定用这两个时间戳。
	LastValidTS   int64 `json:"last_valid_unix,omitempty"`
	LastGwValidTS int64 `json:"last_gw_valid_unix,omitempty"`
	// LastTTFTValidTS/LastTPOTValidTS/LastGenValidTS（R19-P1-04）：TTFT/TPOT/
	// Decode 吞吐（GenToksPerSec）三个指标各自最近一次有效正观测（SampleValid
	// 且对应值 >0）的时间戳。目标指标整体消失时 LastValidTS 仍会被
	// requests_running 等无关指标推进，回归告警恢复必须用分指标新鲜证据。
	LastTTFTValidTS int64 `json:"last_ttft_valid_unix,omitempty"`
	LastTPOTValidTS int64 `json:"last_tpot_valid_unix,omitempty"`
	LastGenValidTS  int64 `json:"last_gen_valid_unix,omitempty"`
	// LastQueueValidTS/LastPreemptValidTS（R22-P1-04/R22-P1-07）：排队 gauge /
	// 抢占计数器各自最近一次在场观测（含观测到 0）的时间戳。queue/preemption
	// 告警恢复要求对应指标新鲜在场证据：gauge/计数器消失（时间戳停更）时
	// 无关指标的 SampleValid 不得充当恢复证据。
	LastQueueValidTS   int64 `json:"last_queue_valid_unix,omitempty"`
	LastPreemptValidTS int64 `json:"last_preempt_valid_unix,omitempty"`
	// LastSnapGen（P1-01 R4）：最近一次出现在节点快照时的快照代号
	// （store.snapGen[nodeID] 单调递增）。在场判定 = LastSnapGen ==
	// store.snapGen[nodeID]：同一 Unix 秒内的两次快照代号不同，第一次快照
	// 出现、第二次快照消失的服务不会被误判为在场（秒级 UpdatedAt 相等判定做不到）。
	LastSnapGen uint64 `json:"last_snap_gen,omitempty"`

	Fine   []aiHistSample `json:"fine,omitempty"`
	Minute []aiHistBucket `json:"min,omitempty"`
	Coarse []aiHistBucket `json:"coarse,omitempty"`
	// 未收口的开放桶随盘持久化（min_open/coarse_open）：flush 不再折叠开放桶，
	// 重启后继续在原窗口累计，桶时间戳保持唯一。
	MinOpen    *aiHistBucket `json:"min_open,omitempty"`
	CoarseOpen *aiHistBucket `json:"coarse_open,omitempty"`

	// preemptCum 记录最近一次累计抢占计数（用于旧 Agent 无 delta 字段时求窗口增量）。
	preemptCum    float64
	hasPreemptCum bool

	// S1 网关累计计数器基线（随盘持久化）：gwCumReq/gwCumErr 为最近一次观测的
	// 累计 (requests, errors)，gwHasCum 表示基线已建立，gwCumTS 为基线观测时间。
	// 重启后基线过旧（超过 aiGatewayCounterMaxGapSec）时重新基线化，绝不把旧的
	// 累计总量归入启动后第一个区间。
	GWCumReq float64 `json:"gw_cr,omitempty"`
	GWCumErr float64 `json:"gw_ce,omitempty"`
	GWHasCum bool    `json:"gw_hc,omitempty"`
	GWCumTS  int64   `json:"gw_ct,omitempty"`
}

type aiHistoryStore struct {
	mu sync.Mutex
	// persistMu 串行化「序列化快照 + 原子写盘」整段磁盘 I/O：并发 flush 不得
	// 以旧快照覆盖新快照（older async flush NEVER overwrites newer Flush()）。
	// 锁序：mu -> persistMu（取 persistMu 时绝不持 mu，写盘全程可释放 mu）。
	persistMu sync.Mutex
	// writers 跟踪在途异步落盘 goroutine；Flush 先等待它们结束再同步写，
	// 保证 Close 后不再有任何写盘活动（TempDir 清理不再与异步写竞态）。
	writers  sync.WaitGroup
	path     string
	data     map[string]*aiHistorySeries
	lastSeen map[string]map[string]int64 // nodeID -> historyKey -> 最近一次出现时间
	// snapGen 记录每个节点 recordSnapshot 的单调递增快照代号（P1-01 R3/R4）：
	// 服务「当前在场」判定 = se.LastSnapGen == snapGen[nodeID]（最近一次快照中
	// 出现）。重启后为空：首个快照落地前所有服务视为不在场（保守）。
	snapGen  map[string]uint64
	dirty    bool
	lastSave time.Time
	// gen 每次采样递增；落盘成功后仅当 gen 未变才清 dirty（写盘期间有新采样则保留）。
	flushing bool
	gen      uint64
}

func newAIHistoryStore(dataDir string) *aiHistoryStore {
	st := &aiHistoryStore{
		data:     make(map[string]*aiHistorySeries),
		lastSeen: make(map[string]map[string]int64),
		snapGen:  make(map[string]uint64),
	}
	if dataDir != "" {
		st.path = filepath.Join(dataDir, aiHistFile)
		st.load()
	}
	return st
}

type aiHistoryFileDoc struct {
	Series map[string]*aiHistorySeries `json:"series"`
}

func (s *aiHistoryStore) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc aiHistoryFileDoc
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	now := time.Now().Unix()
	for k, se := range doc.Series {
		if se == nil {
			continue
		}
		se.Key = k
		normalizeLoadedSeries(se)
		// R23-P1-05：升级前文件可能缺失 LastQueueValidTS / LastPreemptValidTS：
		// 若历史采样或桶中存在正排队/正抢占记录，加载时回填各自最近观测时间，
		// 避免空触发列表的升级前全指标告警在指标消失后误恢复。
		if se.LastQueueValidTS == 0 {
			for i := len(se.Fine) - 1; i >= 0 && se.LastQueueValidTS == 0; i-- {
				if se.Fine[i].Wait > 0 || se.Fine[i].WaitObs {
					se.LastQueueValidTS = se.Fine[i].T
				}
			}
			for i := len(se.Minute) - 1; i >= 0 && se.LastQueueValidTS == 0; i-- {
				if se.Minute[i].WaitSum > 0 || se.Minute[i].QueueCount > 0 {
					se.LastQueueValidTS = se.Minute[i].T
				}
			}
			for i := len(se.Coarse) - 1; i >= 0 && se.LastQueueValidTS == 0; i-- {
				if se.Coarse[i].WaitSum > 0 || se.Coarse[i].QueueCount > 0 {
					se.LastQueueValidTS = se.Coarse[i].T
				}
			}
		}
		if se.LastPreemptValidTS == 0 {
			for i := len(se.Fine) - 1; i >= 0 && se.LastPreemptValidTS == 0; i-- {
				if se.Fine[i].Preempt > 0 || se.Fine[i].PreemptObs {
					se.LastPreemptValidTS = se.Fine[i].T
				}
			}
			for i := len(se.Minute) - 1; i >= 0 && se.LastPreemptValidTS == 0; i-- {
				if se.Minute[i].SumPre > 0 || se.Minute[i].PreemptCount > 0 {
					se.LastPreemptValidTS = se.Minute[i].T
				}
			}
			for i := len(se.Coarse) - 1; i >= 0 && se.LastPreemptValidTS == 0; i-- {
				if se.Coarse[i].SumPre > 0 || se.Coarse[i].PreemptCount > 0 {
					se.LastPreemptValidTS = se.Coarse[i].T
				}
			}
		}
		s.data[k] = se
		// P1-01（R4）：以持久化的 LastSnapGen 最大值播种节点快照代号，重启后
		// 新快照代号严格大于所有已落盘序列的代号，避免与重启前同代号序列
		// 碰撞造成在场误判。
		if se.NodeID != "" && se.LastSnapGen > s.snapGen[se.NodeID] {
			s.snapGen[se.NodeID] = se.LastSnapGen
		}
		if se.NodeID != "" && se.UpdatedAt > now-aiHistCoarseRetentionSec {
			if s.lastSeen[se.NodeID] == nil {
				s.lastSeen[se.NodeID] = make(map[string]int64)
			}
			s.lastSeen[se.NodeID][k] = se.UpdatedAt
		}
	}
}

// normalizeLoadedSeries 对从磁盘恢复的序列执行确定性保留限制：各层截断到上限、
// 开放桶与最后一个已收口桶时间戳重复时合并（旧版 flush 折叠产物），保证桶唯一。
func normalizeLoadedSeries(se *aiHistorySeries) {
	if len(se.Fine) > aiHistFineMaxSamples {
		se.Fine = se.Fine[len(se.Fine)-aiHistFineMaxSamples:]
	}
	if len(se.Minute) > aiHistMinMaxBuckets {
		se.Minute = se.Minute[len(se.Minute)-aiHistMinMaxBuckets:]
	}
	if len(se.Coarse) > aiHistCoarseMaxBuckets {
		se.Coarse = se.Coarse[len(se.Coarse)-aiHistCoarseMaxBuckets:]
	}
	if se.MinOpen != nil && len(se.Minute) > 0 && se.Minute[len(se.Minute)-1].T == se.MinOpen.T {
		mergeAIBuckets(&se.Minute[len(se.Minute)-1], *se.MinOpen)
		se.MinOpen = nil
	}
	if se.CoarseOpen != nil && len(se.Coarse) > 0 && se.Coarse[len(se.Coarse)-1].T == se.CoarseOpen.T {
		mergeAIBuckets(&se.Coarse[len(se.Coarse)-1], *se.CoarseOpen)
		se.CoarseOpen = nil
	}
}

// mergeAIBuckets 把 src 桶累计进 dst（开放桶与同窗已收口桶合并时用）。
func mergeAIBuckets(dst *aiHistBucket, src aiHistBucket) {
	dst.N += src.N
	if dst.FirstTS == 0 || (src.FirstTS != 0 && src.FirstTS < dst.FirstTS) {
		dst.FirstTS = src.FirstTS
	}
	if src.LastTS != 0 && src.LastTS > dst.LastTS {
		dst.LastTS = src.LastTS
	}
	dst.Valid += src.Valid
	dst.Gaps += src.Gaps
	dst.SumGen += src.SumGen
	dst.SumPrompt += src.SumPrompt
	dst.SumTTFT += src.SumTTFT
	dst.SumTPOT += src.SumTPOT
	dst.SumE2E += src.SumE2E
	dst.SumQTime += src.SumQTime
	dst.SumPre += src.SumPre
	dst.SumPrefill += src.SumPrefill
	dst.SumKV += src.SumKV
	dst.SumPrefix += src.SumPrefix
	dst.RunSum += src.RunSum
	dst.WaitSum += src.WaitSum
	dst.TTFTCount += src.TTFTCount
	dst.TPOTCount += src.TPOTCount
	dst.GenCount += src.GenCount
	dst.QueueCount += src.QueueCount
	dst.PreemptCount += src.PreemptCount
	if src.ObsVer > dst.ObsVer {
		dst.ObsVer = src.ObsVer
	}
	dst.GwValid += src.GwValid
	dst.SumGwReq += src.SumGwReq
	dst.SumGwErr += src.SumGwErr
	if src.MaxTTFT > dst.MaxTTFT {
		dst.MaxTTFT = src.MaxTTFT
	}
	if src.MaxGen > dst.MaxGen {
		dst.MaxGen = src.MaxGen
	}
}

// aiServiceHistoryKey 计算节点内稳定服务身份：容器用 container_id，systemd 用 unit，
// 手动端点用 manual_id，裸进程用 pid+cmdline 哈希（PID 复用不会与旧进程合并）。
func aiServiceHistoryKey(svc protocol.AIServiceRecord) string {
	var id string
	switch {
	case svc.ContainerID != "":
		id = "docker:" + svc.ContainerID
	case svc.SystemdUnit != "":
		id = "systemd:" + svc.SystemdUnit
	case svc.ManualID != "":
		id = "manual:" + svc.ManualID
	case svc.PID > 0:
		h := fnv.New32a()
		_, _ = h.Write([]byte(strings.TrimSpace(svc.Cmdline)))
		id = fmt.Sprintf("pid:%d:%08x", svc.PID, h.Sum32())
	default:
		id = svc.ID
	}
	return strings.TrimSpace(svc.NodeID) + "|" + id
}

func aiSampleFromMetrics(ts int64, m *protocol.AIMetricsSnapshot) aiHistSample {
	if m == nil {
		return aiHistSample{T: ts}
	}
	s := aiHistSample{
		T:       ts,
		Valid:   m.SampleValid,
		Gen:     m.GenToksPerSec,
		Prompt:  m.PromptToksPerSec,
		TTFT:    m.AvgTTFTMs,
		TPOT:    m.AvgTPOTMs,
		E2E:     m.AvgE2EMs,
		QTime:   m.AvgQueueTimeMs,
		Prefill: m.AvgPrefillMs,
		Run:     m.RequestsRunning,
		Wait:    m.RequestsWaiting,
		KV:      m.KVCacheUsagePct,
		Prefix:  m.PrefixCacheHitRatePct,
		Preempt: m.PreemptionTotal,
		ReqT:    m.RequestsTotal,
		ErrT:    m.RequestErrorsTotal,
		ObsVer:  1,
	}
	// R21-P1-03：显式窗口计数为 0 的 idle 采样（Agent 报 lifetime 均值回退）
	// 不构成新鲜 TTFT/TPOT 观测；计数缺失（legacy nil）或 >0 且均值为正才是。
	if m.SampleValid {
		s.TTFTObs = m.AvgTTFTMs > 0 && (m.TTFTSampleCount == nil || *m.TTFTSampleCount > 0)
		s.TPOTObs = m.AvgTPOTMs > 0 && (m.TPOTSampleCount == nil || *m.TPOTSampleCount > 0)
		// R21-P1-05：generation 计数器在场（GenToksValid）即有测量源，测得
		// 0 速率的停滞区间同样计入；legacy Agent 回退正值观测。
		s.GenObs = m.GenToksValid || m.GenToksPerSec > 0
		// R21-P1-04：排队 gauge 在场（WaitingValid，含观测到 0）或正值。
		s.WaitObs = m.WaitingValid || m.RequestsWaiting > 0
		// R22-P1-07：抢占计数器在场（PreemptValid，含观测到 0）或正值。
		s.PreemptObs = m.PreemptValid || m.PreemptionTotal > 0
		// R22-P1-03：显式窗口计数 0 的 idle 采样只报 lifetime 均值回退，
		// 回退值不得进入 TTFT/TPOT 求和（否则 idle lifetime 值混入回归
		// 分子：15×100 fresh + 15×100 idle fallback → 均值 200ms 伪回归）。
		if m.TTFTSampleCount != nil && *m.TTFTSampleCount == 0 {
			s.TTFT = 0
		}
		if m.TPOTSampleCount != nil && *m.TPOTSampleCount == 0 {
			s.TPOT = 0
		}
	}
	return s
}

// recordSnapshot 归档一次节点轮询结果：出现的服务落采样，上轮出现但本轮缺失的服务落 gap 采样。
func (s *aiHistoryStore) recordSnapshot(nodeID string, svcs []protocol.AIServiceRecord, now time.Time) {
	if s == nil || nodeID == "" {
		return
	}
	nowUnix := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	if s.snapGen == nil {
		s.snapGen = make(map[string]uint64)
	}
	s.snapGen[nodeID]++
	snapGen := s.snapGen[nodeID]

	seen := make(map[string]struct{}, len(svcs))
	for _, svc := range svcs {
		key := aiServiceHistoryKey(svc)
		seen[key] = struct{}{}
		se := s.data[key]
		if se == nil {
			se = &aiHistorySeries{NodeID: nodeID, Key: key}
			s.data[key] = se
		}
		se.Name = svc.Name
		se.Engine = svc.Engine
		se.Role = svc.Role
		se.Source = svc.Source
		se.RecordID = svc.ID
		se.UpdatedAt = nowUnix
		se.LastSnapGen = snapGen
		samp := aiSampleFromMetrics(nowUnix, svc.Metrics)
		if svc.Metrics != nil {
			// P1-01（R3/R4）：有效指标观测时间戳独立于 UpdatedAt（后者随记录出现
			// 即推进，含无指标载荷轮次），恢复证据新鲜度判定用。SampleValid=false
			// 的载荷不推进 LastValidTS；LastGwValidTS 仅在归档出有效网关观测
			// 且遥测通过网关兼容性资格判定（R10-P1-01）时推进。
			samp.Preempt = aiPreemptSampleDelta(se, svc.Metrics)
			// S1 网关请求/错误同样按窗口增量归档（复位/间隔过大/不一致区间
			// 标记为无网关观测，绝不把累计总量归入首个区间）。
			samp.GatewayValid, samp.GatewayRequests, samp.GatewayErrors = aiGatewaySampleDelta(se, svc.Metrics, nowUnix)
			if svc.Metrics.SampleValid {
				se.LastValidTS = nowUnix
				// R19-P1-04 / R21-P1-03 / R21-P1-05：分指标有效观测时间戳。
				// 目标指标消失（存 0）或 idle 窗口（显式窗口计数 0，仅 lifetime
				// 均值回退）时不推进，回归告警恢复按指标核对新鲜证据；
				// generation 计数器在场的测得 0 速率区间同样推进（R21-P1-05）。
				if samp.TTFTObs {
					se.LastTTFTValidTS = nowUnix
				}
				if samp.TPOTObs {
					se.LastTPOTValidTS = nowUnix
				}
				if samp.GenObs {
					se.LastGenValidTS = nowUnix
				}
				// R22-P1-04 / R22-P1-07：排队 gauge / 抢占计数器各自最近
				// 一次在场观测时间戳（含观测到 0）。
				if samp.WaitObs {
					se.LastQueueValidTS = nowUnix
				}
				if samp.PreemptObs {
					se.LastPreemptValidTS = nowUnix
				}
			}
			// R10-P1-01：恢复证据资格与网关聚合的兼容性谓词同口径：新 Agent
			// 显式 GatewayCountersValid，或旧 Agent 回退 SampleValid + 非零累计
			// 计数器。旧 Agent 持续健康流量正常推进 LastGwValidTS，告警可自动
			// 恢复；显式无效遥测（SampleValid=false / 累计全零 / 无效增量）
			// 仍不推进。
			if samp.GatewayValid && aiGatewayTelemetryEligible(svc.Metrics) {
				se.LastGwValidTS = nowUnix
			}
		}
		s.appendSample(se, samp)
		if s.lastSeen[nodeID] == nil {
			s.lastSeen[nodeID] = make(map[string]int64)
		}
		s.lastSeen[nodeID][key] = nowUnix
	}
	// 缺失即 gap：仅对最近 10 分钟内出现过的服务补记，避免为陈旧身份无限补洞。
	for key, last := range s.lastSeen[nodeID] {
		if _, ok := seen[key]; ok {
			continue
		}
		if nowUnix-last > 10*60 {
			delete(s.lastSeen[nodeID], key)
			continue
		}
		se := s.data[key]
		if se == nil {
			continue
		}
		s.appendSample(se, aiHistSample{T: nowUnix, Gap: true})
	}
	s.evictLocked()
	s.persistLocked()
}

// aiPreemptSampleDelta 计算本次采样落入历史的抢占增量：优先用 Agent 上报的窗口增量
// （preemptions_delta，已做复位处理）；旧 Agent 缺省时按累计值自行求差并处理复位
// （回退取新值，首个累计观测记 0，避免重启/首采产生人为尖刺）。
func aiPreemptSampleDelta(se *aiHistorySeries, m *protocol.AIMetricsSnapshot) float64 {
	if m.PreemptionsDelta > 0 {
		if m.PreemptionTotal > 0 {
			se.preemptCum = m.PreemptionTotal
			se.hasPreemptCum = true
		}
		return m.PreemptionsDelta
	}
	if m.PreemptionTotal <= 0 {
		return 0
	}
	if se.hasPreemptCum {
		d := m.PreemptionTotal - se.preemptCum
		if d < 0 {
			d = m.PreemptionTotal // 计数器复位：取新值，不产生负增量
		}
		se.preemptCum = m.PreemptionTotal
		return d
	}
	se.preemptCum = m.PreemptionTotal
	se.hasPreemptCum = true
	return 0
}

// aiGatewayTelemetryEligible 网关遥测兼容性资格判定（R10-P1-01）：新 Agent
// 显式标记 GatewayCountersValid（含零值 idle），旧 Agent（pre-S1，无该字段）
// 回退为非零累计计数器（SampleValid 且 RequestsTotal/RequestErrorsTotal 至少
// 一个非零）。LastGwValidTS 推进与告警恢复证据（alert_ai.go）共用该谓词，
// 显式无效遥测（!SampleValid 且 !GatewayCountersValid，或累计全零）不得推进。
func aiGatewayTelemetryEligible(m *protocol.AIMetricsSnapshot) bool {
	if m == nil {
		return false
	}
	return m.GatewayCountersValid || (m.SampleValid && (m.RequestsTotal > 0 || m.RequestErrorsTotal > 0))
}

// aiGatewayCounterMaxGapSec 网关累计计数器两次观测的最大允许间隔：超过即重新
// 基线化且该区间不计入网关观测（缺失 != 零），绝不把整个间隔的累计增量归入
// 单个采样。15s 轮询周期下 5 分钟已覆盖约 20 个周期。
const aiGatewayCounterMaxGapSec = 300

// aiGatewaySampleDelta 计算本次采样落入历史的网关请求/错误窗口增量。
// 有效性判定：Agent 显式标记 gateway_counters_valid（含零值），或旧 Agent 回退
// 为非零累计计数器。区间处理（比抢占计数器更严格的复位边界）：
//   - 首个观测：建立基线，不计流量（有效 idle 零）；
//   - 单调不减：归档 current - previous；
//   - 双计数器不变：有效 idle 区间，零请求；
//   - 任一复位：重新基线，区间标记不可用（GatewayValid=false）；
//   - errors > requests：区间不一致，拒绝（GatewayValid=false）；
//   - 观测间隔过大：重新基线，区间不可用。
func aiGatewaySampleDelta(se *aiHistorySeries, m *protocol.AIMetricsSnapshot, nowTS int64) (gwValid bool, req, errs float64) {
	if m == nil {
		return false, 0, 0
	}
	if !m.GatewayCountersValid && m.RequestsTotal <= 0 {
		return false, 0, 0 // 无网关观测（旧 Agent 且累计为零）
	}
	if m.RequestErrorsTotal > m.RequestsTotal {
		return false, 0, 0 // 不一致区间：errors 超过 requests
	}
	if !se.GWHasCum {
		se.GWCumReq, se.GWCumErr = m.RequestsTotal, m.RequestErrorsTotal
		se.GWHasCum = true
		se.GWCumTS = nowTS
		return true, 0, 0 // 首观测建立基线，不计流量
	}
	if nowTS-se.GWCumTS > aiGatewayCounterMaxGapSec {
		// 间隔过大：重新基线，整个间隔不归入任何采样。
		se.GWCumReq, se.GWCumErr = m.RequestsTotal, m.RequestErrorsTotal
		se.GWHasCum = true
		se.GWCumTS = nowTS
		return false, 0, 0
	}
	dReq := m.RequestsTotal - se.GWCumReq
	dErr := m.RequestErrorsTotal - se.GWCumErr
	if dReq < 0 || dErr < 0 || dErr > dReq {
		// 计数器复位（或不一致增量）：重新基线，区间不可用。
		se.GWCumReq, se.GWCumErr = m.RequestsTotal, m.RequestErrorsTotal
		se.GWHasCum = true
		se.GWCumTS = nowTS
		return false, 0, 0
	}
	se.GWCumReq, se.GWCumErr = m.RequestsTotal, m.RequestErrorsTotal
	se.GWHasCum = true
	se.GWCumTS = nowTS
	return true, dReq, dErr
}

// recordNodePollFailed 在节点轮询失败时为其全部已知服务补记 gap 采样（缺失 != 零）。
func (s *aiHistoryStore) recordNodePollFailed(nodeID string, now time.Time) {
	if s == nil || nodeID == "" {
		return
	}
	nowUnix := now.Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	for key, last := range s.lastSeen[nodeID] {
		if nowUnix-last > 10*60 {
			delete(s.lastSeen[nodeID], key)
			continue
		}
		se := s.data[key]
		if se == nil {
			continue
		}
		s.appendSample(se, aiHistSample{T: nowUnix, Gap: true})
	}
	s.persistLocked()
}

// appendSample 追加原始采样并把已收口的分钟/15 分钟开放桶折叠进环形缓冲（调用方持锁）。
// 开放桶用指针表示且随盘持久化：折叠只发生在窗口推进时，flush 不再触碰开放桶，
// 因此桶时间戳严格唯一（折叠后的桶 T 小于新开放桶 T）。
func (s *aiHistoryStore) appendSample(se *aiHistorySeries, samp aiHistSample) {
	se.Fine = append(se.Fine, samp)
	if len(se.Fine) > aiHistFineMaxSamples {
		se.Fine = se.Fine[len(se.Fine)-aiHistFineMaxSamples:]
	}
	minT := samp.T / aiHistMinBucketSec * aiHistMinBucketSec
	if se.MinOpen != nil && minT > se.MinOpen.T {
		se.Minute = append(se.Minute, *se.MinOpen)
		if len(se.Minute) > aiHistMinMaxBuckets {
			se.Minute = se.Minute[len(se.Minute)-aiHistMinMaxBuckets:]
		}
		se.MinOpen = nil
	}
	if se.MinOpen == nil {
		se.MinOpen = &aiHistBucket{T: minT}
	}
	se.MinOpen.fold(samp)

	coarseT := samp.T / aiHistCoarseBucketSec * aiHistCoarseBucketSec
	if se.CoarseOpen != nil && coarseT > se.CoarseOpen.T {
		se.Coarse = append(se.Coarse, *se.CoarseOpen)
		if len(se.Coarse) > aiHistCoarseMaxBuckets {
			se.Coarse = se.Coarse[len(se.Coarse)-aiHistCoarseMaxBuckets:]
		}
		se.CoarseOpen = nil
	}
	if se.CoarseOpen == nil {
		se.CoarseOpen = &aiHistBucket{T: coarseT}
	}
	se.CoarseOpen.fold(samp)

	// 淘汰超出保留窗口的数据。
	fineCutoff := samp.T - aiHistFineRetentionSec
	if len(se.Fine) > 0 && se.Fine[len(se.Fine)-1].T > fineCutoff {
		i := 0
		for i < len(se.Fine) && se.Fine[i].T < fineCutoff {
			i++
		}
		if i > 0 {
			se.Fine = se.Fine[i:]
		}
	}
	trimBuckets(&se.Minute, samp.T-aiHistMinRetentionSec)
	trimBuckets(&se.Coarse, samp.T-aiHistCoarseRetentionSec)
}

func trimBuckets(bs *[]aiHistBucket, cutoff int64) {
	if len(*bs) == 0 || (*bs)[len(*bs)-1].T <= cutoff {
		return
	}
	i := 0
	for i < len(*bs) && (*bs)[i].T < cutoff {
		i++
	}
	if i > 0 {
		*bs = (*bs)[i:]
	}
}

func (s *aiHistoryStore) evictLocked() {
	if len(s.data) <= aiHistMaxSeries {
		return
	}
	type entry struct {
		key string
		t   int64
	}
	entries := make([]entry, 0, len(s.data))
	for k, se := range s.data {
		entries = append(entries, entry{k, se.UpdatedAt})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].t < entries[j].t })
	for _, e := range entries {
		if len(s.data) <= aiHistMaxSeries {
			break
		}
		delete(s.data, e.key)
	}
}

// persistLocked 标记脏数据并按节流异步落盘（调用方持锁）。序列化与磁盘 I/O
// 在锁外进行：锁内仅构建不可变快照；落盘失败保留 dirty，等待下次节流重试。
func (s *aiHistoryStore) persistLocked() {
	s.dirty = true
	if s.path == "" || s.flushing {
		return
	}
	if time.Since(s.lastSave) < aiHistPersistEvery {
		return
	}
	s.flushing = true
	gen := s.gen
	s.writers.Add(1)
	go func() {
		defer s.writers.Done()
		s.writeSnapshot(gen)
	}()
}

// snapshotDocLocked 在持锁期间构建落盘文档的不可变快照（调用方持锁）。
func (s *aiHistoryStore) snapshotDocLocked() aiHistoryFileDoc {
	doc := aiHistoryFileDoc{Series: make(map[string]*aiHistorySeries, len(s.data))}
	for k, se := range s.data {
		if len(se.Fine) == 0 && len(se.Minute) == 0 && len(se.Coarse) == 0 &&
			se.MinOpen == nil && se.CoarseOpen == nil {
			continue
		}
		cp := *se
		cp.Fine = append([]aiHistSample(nil), se.Fine...)
		cp.Minute = append([]aiHistBucket(nil), se.Minute...)
		cp.Coarse = append([]aiHistBucket(nil), se.Coarse...)
		if se.MinOpen != nil {
			open := *se.MinOpen
			cp.MinOpen = &open
		}
		if se.CoarseOpen != nil {
			open := *se.CoarseOpen
			cp.CoarseOpen = &open
		}
		doc.Series[k] = &cp
	}
	return doc
}

// writeSnapshot 序列化快照并原子写盘；整段「marshal + writeFileAtomic」在
// persistMu 内串行执行：并发（含 Flush 同步路径）写入按获取锁的顺序落盘，
// 后发起的写入必然携带更新的数据，older async flush 不可能覆盖 newer Flush()。
// 成功后仅当期间无新采样（gen 未变）才清除 dirty，写盘期间的新采样保持 dirty
// 待下轮落盘。
func (s *aiHistoryStore) writeSnapshot(gen uint64) {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	doc := s.snapshotDocLocked()
	path := s.path
	s.mu.Unlock()

	var writeErr error
	raw, err := json.Marshal(doc)
	if err == nil {
		writeErr = writeFileAtomic(path, raw)
	}

	s.mu.Lock()
	s.flushing = false
	if err == nil && writeErr == nil {
		s.lastSave = time.Now()
		if s.gen == gen {
			s.dirty = false
		}
	}
	s.mu.Unlock()
}

// Flush 供 Close 时强制落盘（同步执行）。先等待在途异步落盘结束（writers），
// 再同步写当前快照：Close 返回后不再有任何写盘活动，且同步写必然携带最新数据。
func (s *aiHistoryStore) Flush() {
	if s == nil {
		return
	}
	s.writers.Wait()
	s.mu.Lock()
	if s.path == "" || !s.dirty {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	gen := s.gen
	s.mu.Unlock()
	s.writeSnapshot(gen)
}

// collectTieredSamples 收集序列在 [from, to) 内全部采样，按「原始层优先」的无损
// 分层算法（P1-08 / R5-E P1-06 / R6-A P1-01）：fine 原始采样优先使用（保留窗口内
// 最精确）；fine 覆盖不到的时段由 minute 桶补齐；minute 也覆盖不到的更早时段由
// coarse 桶补齐。层归属以「更细层实际覆盖区间」划界，任意非对齐偏移（如 +15s
// 相位）下保证 [from, to) 内每条物理采样恰好被计一次（无双计、无丢失）：
//   - fine 层：[from, to) 内全部原始采样，覆盖 [fineLo, fineHi]。
//   - minute 层：桶起点 T 落在 [minuteLo, min(to, minuteFineBound)) 的已收口桶
//     （含开放桶）。minuteFineBound = alignBucketUp(fineLo, 60)（fine 无覆盖时
//     +Inf）。跨越 fineLo 的边界桶（fineLo 落在桶内）整桶计入后，减去与 fine
//     重叠 [max(b.T, fineLo), min(b.T+60, fineHi+1)) 内的采样计数与加权和——这些
//     采样由 fine 层计入，桶只保留 fine 未覆盖的 remainder（如 :00 采样），fine
//     计入 :15/:30/:45；跨越窗口下界 from 的桶再按 fine 未覆盖时长比例扣除窗口外
//     部分（aiHistBucketProportionalOutside）。
//   - coarse 层：桶起点 T 落在 [coarseLo, min(to, coarseBound)) 的已收口桶（含
//     开放桶）。coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute
//     层时 minuteLo，否则 fineLo；均无时 +Inf。每个计入的 coarse 桶减去更细层覆盖
//     的采样：minute 覆盖 [minuteLo, minuteHi) 与桶范围 [b.T, b.T+900) 的重叠
//     （扣除落在重叠内的 minute 桶整桶累计），以及 minute 桶未覆盖（被驱逐）的
//     fine 采样（桶范围内 minute bucket 不在重叠内的 fine 采样）；再按 minute 未
//     覆盖时长比例扣除跨越窗口边界 [from, to) 的部分。这样跨越 minuteLo 或窗口
//     边界的 coarse 桶不会把更细层已覆盖的采样泄漏进当前窗口（如基线窗口吞掉
//     当前窗口的 9 条采样）。
//
// 开放桶（MinOpen/CoarseOpen）与已收口桶同等对待。每桶/采样按窗口起点 T 确定性
// 归属查询桶 i=(T-from)/step；调用方负责按各自聚合结构 fold（foldBucket/
// foldSample）。这是 queryAIHistory 与 aggregateWindow 共用的唯一分层算法，保证
// 两者对同一窗口的样本计数完全一致且无丢失、无双计。
func collectTieredSamples(se *aiHistorySeries, from, to int64,
	foldBucket func(aiHistBucket), foldSample func(aiHistSample)) {
	// fine 覆盖 [fineLo, fineHi]（含端点）；无原始层时为哨兵（fineLo=+Inf, fineHi=-Inf）。
	fineLo := int64(math.MaxInt64)
	fineHi := int64(math.MinInt64)
	if len(se.Fine) > 0 {
		fineLo = se.Fine[0].T
		fineHi = se.Fine[len(se.Fine)-1].T
	}
	// minute 覆盖 [minuteLo, minuteHi)：minuteHi 为开放桶右界（exclusive）。
	minuteLo := int64(math.MaxInt64)
	if len(se.Minute) > 0 {
		minuteLo = se.Minute[0].T
	}
	minuteHi := int64(math.MinInt64)
	if se.MinOpen != nil {
		minuteHi = se.MinOpen.T + aiHistMinBucketSec
	} else if len(se.Minute) > 0 {
		minuteHi = se.Minute[len(se.Minute)-1].T + aiHistMinBucketSec
	}

	// fine 层：全部落在 [from, to) 的原始采样。
	for _, samp := range se.Fine {
		if samp.T < from || samp.T >= to {
			continue
		}
		foldSample(samp)
	}

	// minute 层：计 fine 未完整覆盖的桶 [minuteLo, min(to, minuteFineBound))。
	// 跨越 fineLo 的边界桶整桶计入后减去 fine 重叠（aiHistBucketMinusFine）；跨越
	// 窗口下界 from 的桶再按 fine 未覆盖时长比例扣除 [b.T, from) 外的部分。
	minuteFineBound := alignBucketUp(fineLo, aiHistMinBucketSec)
	minuteTo := min64(to, minuteFineBound)
	foldMinute := func(b aiHistBucket) {
		eff := aiHistBucketMinusFine(se.Fine, b, fineLo, fineHi)
		// fine 覆盖范围（桶内）：[fineLo, fineHi+1)，clamp 到 [b.T, b.T+60]。
		hiExc := b.T + aiHistMinBucketSec
		if fineHi != math.MinInt64 {
			hiExc = fineHi + 1
		}
		fLo, fHi := aiHistClampCoverage(b.T, aiHistMinBucketSec, fineLo, hiExc)
		foldBucket(aiHistBucketProportionalOutside(eff, b.T, aiHistMinBucketSec, fLo, fHi, from, to))
	}
	for _, b := range se.Minute {
		if b.T >= minuteLo && b.T < minuteTo {
			foldMinute(b)
		}
	}
	if se.MinOpen != nil && se.MinOpen.T >= minuteLo && se.MinOpen.T < minuteTo {
		foldMinute(*se.MinOpen)
	}

	// coarse 层：计更细层未完整覆盖的桶 [coarseLo, min(to, coarseBound))。
	// coarseBound 取更细层实际覆盖起点向上对齐到 15 分钟格点：有 minute 层时
	// minuteLo，否则 fineLo；均无时 +Inf。每个计入的 coarse 桶减去更细层覆盖的
	// 采样（aiHistBucketMinusFiner），再按 minute 未覆盖时长比例扣除跨越窗口
	// 边界 [from, to) 的部分，防止泄漏双计。
	coarseLo := int64(math.MaxInt64)
	if len(se.Coarse) > 0 {
		coarseLo = se.Coarse[0].T
	}
	coarseBound := int64(math.MaxInt64)
	if minuteLo != math.MaxInt64 {
		coarseBound = alignBucketUp(minuteLo, aiHistCoarseBucketSec)
	} else if fineLo != math.MaxInt64 {
		coarseBound = alignBucketUp(fineLo, aiHistCoarseBucketSec)
	}
	coarseTo := min64(to, coarseBound)
	foldCoarse := func(b aiHistBucket) {
		eff := aiHistBucketMinusFiner(se, b, minuteLo, minuteHi, fineLo, fineHi)
		// minute 覆盖范围（桶内）：[minuteLo, minuteHi)，clamp 到 [b.T, b.T+900]。
		fLo, fHi := aiHistClampCoverage(b.T, aiHistCoarseBucketSec, minuteLo, minuteHi)
		foldBucket(aiHistBucketProportionalOutside(eff, b.T, aiHistCoarseBucketSec, fLo, fHi, from, to))
	}
	for _, b := range se.Coarse {
		if b.T >= coarseLo && b.T < coarseTo {
			foldCoarse(b)
		}
	}
	if se.CoarseOpen != nil && se.CoarseOpen.T >= coarseLo && se.CoarseOpen.T < coarseTo {
		foldCoarse(*se.CoarseOpen)
	}
}

// aiHistClampCoverage 把更细层覆盖区间 [lo, hiExc) clamp 到桶 [bT, bT+dur]：
// lo 超出桶右界时取桶右界，hiExc 超出桶右界时取桶右界、早于桶左界时取桶左界，
// 最终保证 bT <= fLo <= fHi <= bT+dur（无覆盖时 fLo == fHi）。
func aiHistClampCoverage(bT, dur, lo, hiExc int64) (int64, int64) {
	bEnd := bT + dur
	fLo := lo
	if fLo > bEnd {
		fLo = bEnd
	}
	fHi := hiExc
	if fHi > bEnd {
		fHi = bEnd
	}
	if fHi < bT {
		fHi = bT
	}
	if fHi < fLo {
		fHi = fLo
	}
	return fLo, fHi
}

// aiHistBucketProportionalOutside 把已减去更细层重叠的桶 eff 按「更细层未覆盖
// 采样中落在窗口 [from, to) 之内」的占比精确划分（R7-A P1-01）。桶 [b.T, b.T+dur)
// 中 [fLo, fHi) 由更细层覆盖，未覆盖采样为 T < fLo 或 T >= fHi 的样本。划分用
// 确定性 cum 划分：cum(x) 单调不减，x <= b.FirstTS 时为 0、x > b.LastTS 时为
// eff.N；窗口内计数 = cum(to) - cum(from)，且 countLeft + countRight == eff.N 对
// 任意划分精确成立（不再对两侧独立四舍五入造成双计，如 1 条采样 T=30、桶
// [0,60)、窗口 [0,30)/[30,60) 旧版两侧各得 round(1*0.5)=1 → 合计 2）。无
// FirstTS/LastTS 的旧数据回退均匀比例划分。MaxTTFT/MaxGen 保留原值（查询层近似）。
func aiHistBucketProportionalOutside(eff aiHistBucket, bT, dur, fLo, fHi, from, to int64) aiHistBucket {
	bEnd := bT + dur
	var kept int
	var sLo, sHi int64
	if eff.FirstTS != 0 && eff.LastTS != 0 && eff.FirstTS <= eff.LastTS {
		// cum 精确划分：eff（未覆盖 remainder）中 T < x 的计数。整桶保留（无
		// subtract 扣减）时 FirstTS/LastTS 与样本集精确一致：N 条采样均匀占据
		// 闭区间 [FirstTS, LastTS] 的 N-1 个等距间隔，cum(x) = 起点 <= x-1 的
		// 采样数 = ceil((N-1)*(x-FirstTS)/(LastTS-FirstTS))（x 半开右界）：
		// x <= FirstTS 为 0、x > LastTS 为 N、x == LastTS 为 N-1（半开区间
		// [a, LastTS) 必须排除位于 LastTS 的末条采样）。均匀采样 0/15/30/45
		// （N=4）：x=0→0、x=15→1、x=30→2、x=45→3、x=46→4。单样本桶
		// （FirstTS==LastTS）阶跃在 FirstTS：x <= FirstTS 为 0、x > FirstTS
		// 为 N。ceil 保证单调不减且 x 越过 FirstTS 后至少计 1（round/floor
		// 会把小偏移抹零：1*20/45=0）。
		cum := func(x int64) int64 {
			if eff.LastTS == eff.FirstTS {
				if x <= eff.FirstTS {
					return 0
				}
				return int64(eff.N)
			}
			if x <= eff.FirstTS {
				return 0
			}
			if x > eff.LastTS {
				return int64(eff.N)
			}
			span := eff.LastTS - eff.FirstTS
			return int64((int64(eff.N-1)*(x-eff.FirstTS) + span - 1) / span)
		}
		// 窗口内计数 = [from, to) 内未覆盖采样数 = cum(to) - cum(from)。
		cumFrom, cumTo := cum(from), cum(to)
		sLo, sHi = cumFrom, cumTo
		in := cumTo - cumFrom
		if in < 0 {
			in = 0
		}
		if in > int64(eff.N) {
			in = int64(eff.N)
		}
		kept = int(in)
	} else {
		// 无 FirstTS/LastTS（旧数据或 subtract 清 0 后的 remainder）：按未覆盖
		// 时长比例划分（近似）。bT < from 的裁剪边界桶（R8-A P1-01）：未覆盖段
		// [bT, fLo) 的首条采样 T == bT < from 落在窗口外，[fHi, bEnd) 段在窗口
		// 内。用确定性 cum'（首条钉在 bT）代替时长比例：cum'(x) = x <= bT 为 0、
		// x > bT+dur 为 eff.N、bT < x <= bT+dur 为 ceil((N-1)*(x-bT)/dur)。
		// N==1 时 ceil((N-1)*...) 恒为 0，首条在 from 之后（from < bEnd）计 1、
		// 否则 0（cum' 语义 T < x：首条 T == bT < from 落在窗口外，但 subtract
		// 清 0 后无法区分首条与后续样本，用 from < bEnd 判定首条在窗口内）。
		if bT < from {
			if from < bEnd && eff.N > 0 {
				// 首条采样 T == bT < from 落在窗口外；[fHi, bEnd) 段在窗口内。
				// eff.N==1 时首条即全部：首条在窗口内（from < bEnd）kept=1，
				// 否则（from >= bEnd，桶整体在窗口外）kept=0。eff.N>1 时 cum'
				// 内插（to 超出 bEnd 时 cum'(to)=eff.N）。
				if eff.N == 1 {
					// 首条采样 T == bT < from：to <= bEnd（窗口右界在桶内，
					// 裁剪边界桶 from 在桶中部、to 未超出桶）时首条在窗口内
					// → kept=1；to > bEnd（窗口右界超出桶，mid-bucket split）
					// 时首条落在窗口外 → kept=0。
					if to <= bEnd {
						kept = 1
					} else {
						kept = 0
					}
				} else {
					cum2 := func(x int64) int64 {
						if x <= bT {
							return 0
						}
						if x > bEnd {
							return int64(eff.N)
						}
						return int64((int64(eff.N-1)*(x-bT) + dur - 1) / dur)
					}
					in := cum2(to) - cum2(from)
					if in < 0 {
						in = 0
					}
					if in > int64(eff.N) {
						in = int64(eff.N)
					}
					kept = int(in)
				}
			}
		} else {
			var uncDur, inUncDur int64
			addFrag := func(lo, hi int64) {
				if hi <= lo {
					return
				}
				uncDur += hi - lo
				oLo, oHi := max64(lo, from), min64(hi, to)
				if oLo < oHi {
					inUncDur += oHi - oLo
				}
			}
			addFrag(bT, fLo)
			addFrag(fHi, bEnd)
			if uncDur <= 0 || inUncDur <= 0 {
				return eff
			}
			frac := float64(inUncDur) / float64(uncDur)
			kept = max0i(int(float64(eff.N)*frac + 0.5))
			if kept > eff.N {
				kept = eff.N
			}
		}
		// R23-P1-01：被细层/分钟层减除后的边界剩余（FirstTS==0）禁止使用 slotApprox()
		// 按 bT 整段比例截断——直接从 kept 与有效窗口侧推导槽位区间，避免整数除法
		// 把剩余采样数截成 0 进而清零分指标计数与和。
		if bT < from {
			sLo, sHi = int64(eff.N-kept), int64(eff.N)
		} else {
			sLo, sHi = 0, int64(kept)
		}
	}
	out := aiHistBucketScale(eff, kept, sLo, sHi)
	return out
}

// aiHistBucketScale 把桶 eff 按 kept/eff.N 的比例精确缩放到 kept 条采样：N 取
// kept，各计数/加权和按 frac = kept/N 缩放（N==0 时全零）。sLo/sHi 是窗口覆盖
// 的采样槽位区间 [sLo, sHi)（aiHistBucketProportionalOutside 的 cum 划分结果）。
func aiHistBucketScale(eff aiHistBucket, kept int, sLo, sHi int64) aiHistBucket {
	var out aiHistBucket
	if eff.N <= 0 || kept <= 0 {
		out.T = eff.T
		return out
	}
	frac := float64(kept) / float64(eff.N)
	out.T = eff.T
	out.N = kept
	out.ObsVer = eff.ObsVer
	// Valid/Gaps 按 kept/eff.N 比例用同一 cum 确定性划分（round(k*V/N) 语义），
	// 不再对两侧独立四舍五入（旧版各取 round(V*frac)，2 样本桶可两侧各得
	// 1 valid + 1 gap → 合计超出 b.Valid/b.Gaps）。round 无偏，AGG 层面
	// left+right 的 valid 合计精确守恒；keptValid+keptGaps <= kept 由 clamp 保证。
	// cumCnt(k, m, n) = round(k*m/n)：把 k/kept 比例的 m 个取整到 n 分母。
	cumCnt := func(k, m, n int) int {
		if m <= 0 || n <= 0 {
			return 0
		}
		return int((int64(k)*int64(m) + int64(n)/2) / int64(n))
	}
	keptValid := cumCnt(kept, eff.Valid, eff.N)
	if keptValid > kept {
		keptValid = kept
	}
	// Gaps 用同一 round 划分语义但基于非 valid 计数（Gaps + invalid，即 eff.N -
	// eff.Valid，subtract clamp 后 eff.Gaps 可能低估）：keptNonValid =
	// round(kept*(N-Valid)/N)；keptGaps = keptNonValid - (eff.Valid - keptValid)
	// （eff 中非 valid = Gaps + invalid；keptGaps 即窗口内的 gap 数）。
	keptNonValid := cumCnt(kept, eff.N-eff.Valid, eff.N)
	keptGaps := keptNonValid - (eff.Valid - keptValid)
	if keptGaps < 0 {
		keptGaps = 0
	}
	if keptGaps > eff.Gaps {
		keptGaps = eff.Gaps
	}
	if keptGaps > kept-keptValid {
		keptGaps = kept - keptValid
	}
	out.Valid = keptValid
	out.Gaps = keptGaps
	out.MaxTTFT = eff.MaxTTFT
	out.MaxGen = eff.MaxGen
	// R22-P1-02：分指标观测数用确定性槽位划分：观测视为占据桶尾部 eff.<m>Count
	// 个采样槽位（槽位 i 均匀占据 [FirstTS, LastTS]），窗口取 [sLo, sHi) 内的
	// 槽位。相邻窗口在同一边界拆分同一桶时计数严格守恒（left+right == eff 计数，
	// 不再两侧独立 round 把 1 条观测双计成 2 条分母贡献），对应和按观测数占比
	// 分配（sumW = sum × nW/cnt，cnt==0 时按 frac 比例）。
	clampSlot := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		if v > int64(eff.N) {
			return int64(eff.N)
		}
		return v
	}
	sa, sb := clampSlot(sLo), clampSlot(sHi)
	slotCnt := func(cnt int) int {
		if cnt <= 0 {
			return 0
		}
		if cnt > eff.N {
			cnt = eff.N
		}
		lo := int64(eff.N) - int64(cnt)
		if sa > lo {
			lo = sa
		}
		v := sb - lo
		if v < 0 {
			v = 0
		}
		if v > int64(cnt) {
			v = int64(cnt)
		}
		return int(v)
	}
	scaleMetric := func(cnt int, sum float64) (int, float64) {
		n := slotCnt(cnt)
		if cnt > 0 {
			return n, sum * float64(n) / float64(cnt)
		}
		return n, sum * frac
	}
	ttftN, ttftSum := scaleMetric(eff.TTFTCount, eff.SumTTFT)
	tpotN, tpotSum := scaleMetric(eff.TPOTCount, eff.SumTPOT)
	genN, genSum := scaleMetric(eff.GenCount, eff.SumGen)
	preN, preSum := scaleMetric(eff.PreemptCount, eff.SumPre)
	out.SumGen = max0f(genSum)
	out.SumPrompt = max0f(eff.SumPrompt * frac)
	out.SumTTFT = max0f(ttftSum)
	out.SumTPOT = max0f(tpotSum)
	out.SumE2E = max0f(eff.SumE2E * frac)
	out.SumQTime = max0f(eff.SumQTime * frac)
	out.SumPre = max0f(preSum)
	out.SumPrefill = max0f(eff.SumPrefill * frac)
	out.SumKV = max0f(eff.SumKV * frac)
	out.SumPrefix = max0f(eff.SumPrefix * frac)
	out.RunSum = max0i(int(float64(eff.RunSum)*frac + 0.5))
	// R23-P1-02：ObsVer>0 桶的 WaitSum 按 QueueCount 槽位比例缩放，确保与
	// out.QueueCount 一致（仅旧版 ObsVer==0 桶回退 frac）。
	if eff.ObsVer > 0 {
		qN, qSum := scaleMetric(eff.QueueCount, float64(eff.WaitSum))
		out.QueueCount = qN
		out.WaitSum = max0i(int(qSum + 0.5))
	} else {
		out.WaitSum = max0i(int(float64(eff.WaitSum)*frac + 0.5))
		out.QueueCount = slotCnt(eff.QueueCount)
	}
	out.TTFTCount = ttftN
	out.TPOTCount = tpotN
	out.GenCount = genN
	out.PreemptCount = preN
	// 网关有效采样数按同一 cum 确定性划分缩放（与 Valid/Gaps 同语义）。
	keptGwValid := cumCnt(kept, eff.GwValid, eff.N)
	if keptGwValid > kept {
		keptGwValid = kept
	}
	out.GwValid = keptGwValid
	out.SumGwReq = max0f(eff.SumGwReq * frac)
	out.SumGwErr = max0f(eff.SumGwErr * frac)
	return out
}

// aiHistBucketMinusFine 把分钟桶 b 减去与 fine 采样重叠的部分（各计数与加权和
// clamp >=0）。fine 覆盖 [fineLo, fineHi]；桶 [b.T, b.T+60) 与 fine 的重叠
// [max(b.T, fineLo), min(b.T+60, fineHi+1)) 内的采样从桶中扣除——这些采样由
// fine 层计入，桶只保留 fine 未覆盖的 remainder。MaxTTFT/MaxGen 保留桶原值
// （无法精确还原非重叠采样的最大值，查询层近似）。
func aiHistBucketMinusFine(fine []aiHistSample, b aiHistBucket, fineLo, fineHi int64) aiHistBucket {
	lo := max64(b.T, fineLo)
	hi := b.T + aiHistMinBucketSec
	if fineHi != math.MinInt64 && hi > fineHi+1 {
		hi = fineHi + 1
	}
	if lo >= hi {
		return b
	}
	var sub aiHistBucket
	for _, s := range fine {
		if s.T < lo {
			continue
		}
		if s.T >= hi {
			break
		}
		sub.fold(s)
	}
	return aiHistBucketSubtract(b, sub)
}

// aiHistBucketMinusFiner 把 coarse 桶 b 减去更细层覆盖的部分（clamp >=0）：
//   - minute 覆盖 [minuteLo, minuteHi) 与桶 [b.T, b.T+900) 的重叠 [mLo, mHi)：
//     扣除落在重叠内的 minute 桶整桶累计（这些采样由 minute 层计入）；
//   - minute 桶未覆盖（被驱逐）的 fine 采样：桶范围内 minute bucket
//     floor(T/60)*60 不在 [mLo, mHi) 内的 fine 采样（由 fine 层计入）。
//
// 这样跨越 minuteLo 或窗口边界 [from, to) 的 coarse 桶不会把更细层已覆盖的采样
// 泄漏进当前窗口。MaxTTFT/MaxGen 保留桶原值（查询层近似）。
func aiHistBucketMinusFiner(se *aiHistorySeries, b aiHistBucket, minuteLo, minuteHi, fineLo, fineHi int64) aiHistBucket {
	cStart := b.T
	cEnd := b.T + aiHistCoarseBucketSec
	var sub aiHistBucket
	// minute 桶重叠：[max(cStart, minuteLo), min(cEnd, minuteHi))。
	mLo := max64(cStart, minuteLo)
	mHi := min64(cEnd, minuteHi)
	if mLo < mHi {
		for _, mb := range se.Minute {
			if mb.T < mLo {
				continue
			}
			if mb.T >= mHi {
				break
			}
			mergeAIBuckets(&sub, mb)
		}
		if se.MinOpen != nil && se.MinOpen.T >= mLo && se.MinOpen.T < mHi {
			mergeAIBuckets(&sub, *se.MinOpen)
		}
	}
	// un-bucketed fine：桶范围内 minute 桶未覆盖的 fine 采样。
	if fineLo != math.MaxInt64 {
		for _, s := range se.Fine {
			if s.T < cStart {
				continue
			}
			if s.T >= cEnd {
				break
			}
			mbT := s.T / aiHistMinBucketSec * aiHistMinBucketSec
			if mbT >= mLo && mbT < mHi {
				continue // 已由 minute 桶整桶扣除
			}
			sub.fold(s)
		}
	}
	return aiHistBucketSubtract(b, sub)
}

// aiHistBucketSubtract 把 sub 从 b 扣除：各计数与加权和 clamp >=0（防负）。
// MaxTTFT/MaxGen 保留 b 原值（无法精确还原非重叠采样的最大值）。FirstTS/LastTS
// 仅在 N 实际变化（有样本被扣除、remainder 时间跨度不再与 b 一致）时清 0：
// N 未变（无重叠可扣）时保留原时间戳，aiHistBucketProportionalOutside 的 cum
// 划分继续精确生效；N 变化时清 0 干净回退均匀比例划分，避免钉在已驱逐的
// 极值时间戳上。
func aiHistBucketSubtract(b, sub aiHistBucket) aiHistBucket {
	eff := b
	eff.N = max0i(b.N - sub.N)
	eff.Valid = max0i(b.Valid - sub.Valid)
	eff.Gaps = max0i(b.Gaps - sub.Gaps)
	if eff.N != b.N {
		eff.FirstTS = 0
		eff.LastTS = 0
	}
	eff.SumGen = max0f(b.SumGen - sub.SumGen)
	eff.SumPrompt = max0f(b.SumPrompt - sub.SumPrompt)
	eff.SumTTFT = max0f(b.SumTTFT - sub.SumTTFT)
	eff.SumTPOT = max0f(b.SumTPOT - sub.SumTPOT)
	eff.SumE2E = max0f(b.SumE2E - sub.SumE2E)
	eff.SumQTime = max0f(b.SumQTime - sub.SumQTime)
	eff.SumPre = max0f(b.SumPre - sub.SumPre)
	eff.SumPrefill = max0f(b.SumPrefill - sub.SumPrefill)
	eff.SumKV = max0f(b.SumKV - sub.SumKV)
	eff.SumPrefix = max0f(b.SumPrefix - sub.SumPrefix)
	eff.RunSum = max0i(b.RunSum - sub.RunSum)
	eff.WaitSum = max0i(b.WaitSum - sub.WaitSum)
	eff.TTFTCount = max0i(b.TTFTCount - sub.TTFTCount)
	eff.TPOTCount = max0i(b.TPOTCount - sub.TPOTCount)
	eff.GenCount = max0i(b.GenCount - sub.GenCount)
	eff.QueueCount = max0i(b.QueueCount - sub.QueueCount)
	eff.PreemptCount = max0i(b.PreemptCount - sub.PreemptCount)
	eff.ObsVer = b.ObsVer
	eff.GwValid = max0i(b.GwValid - sub.GwValid)
	eff.SumGwReq = max0f(b.SumGwReq - sub.SumGwReq)
	eff.SumGwErr = max0f(b.SumGwErr - sub.SumGwErr)
	return eff
}

func max0i(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func max0f(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// alignBucketUp 把时间戳 t 向上对齐到 bucketSec 格点（t 已对齐时原样返回；
// t=+Inf 时原样返回 +Inf，作为「无覆盖层」哨兵）。
func alignBucketUp(t, bucketSec int64) int64 {
	if t == math.MaxInt64 {
		return t
	}
	if r := t % bucketSec; r != 0 {
		return t + (bucketSec - r)
	}
	return t
}

// gatewayWindowAggs 返回节点各服务序列在 [from, to) 的网关请求/错误窗口聚合
// （含服务名与在场/有效网关观测时间，key 确定性排序；serviceID 非空时精确过滤）。
// S1 告警错误率判定用：节点级错误率 = 100 × Σerrors / Σrequests，绝不平均各服务
// 百分比。present = 服务出现在最近一次节点快照（P1-01 R3：消失服务不得凭历史
// 流量与旧时间戳充当恢复证据）；lastGwValid = 最近一次有效网关观测时间。
func (s *aiHistoryStore) gatewayWindowAggs(nodeID, serviceID string, from, to int64) []aiGatewaySvcAgg {
	s.mu.Lock()
	keys := make([]string, 0, len(s.data))
	for k, se := range s.data {
		if se.NodeID != nodeID || se.UpdatedAt < from {
			continue
		}
		if !aiServiceMatchesFilter(se, serviceID) {
			continue
		}
		keys = append(keys, k)
	}
	names := make(map[string]string, len(s.data))
	updated := make(map[string]int64, len(s.data))
	present := make(map[string]bool, len(s.data))
	gwValid := make(map[string]int64, len(s.data))
	lastGen := s.snapGen[nodeID]
	for k, se := range s.data {
		if se.NodeID == nodeID {
			names[k] = se.Name
			updated[k] = se.UpdatedAt
			present[k] = lastGen != 0 && se.LastSnapGen == lastGen
			gwValid[k] = se.LastGwValidTS
		}
	}
	s.mu.Unlock()
	sort.Strings(keys)
	out := make([]aiGatewaySvcAgg, 0, len(keys))
	for _, k := range keys {
		agg := s.aggregateWindow(k, from, to)
		out = append(out, aiGatewaySvcAgg{key: k, name: names[k], valid: agg.gwValid, req: agg.gwReq, errs: agg.gwErr, updatedAt: updated[k], present: present[k], lastGwValid: gwValid[k]})
	}
	return out
}

// nodeRegressionTargets 返回节点当前监控的回归目标（key 确定性排序，无上限；
// serviceID 非空时精确过滤）。minUpdatedAt 非 0 时排除最后观测早于该时刻的
// 退役序列（P1-02：与 HTTP 回归端点 se.UpdatedAt < baseFrom 过滤同口径，
// 历史保留期内已退役的无关服务不参与当前监控集判定）。S1 告警回归判定用——
// HTTP 端点的 64 上限是展示截断，告警必须覆盖全部服务。present/lastValid
// 携带在场与最近有效指标观测时间（P1-01 R3 恢复证据判定）。
func (s *aiHistoryStore) nodeRegressionTargets(nodeID, serviceID string, minUpdatedAt int64) []aiRegressionTarget {
	s.mu.Lock()
	defer s.mu.Unlock()
	lastGen := s.snapGen[nodeID]
	var out []aiRegressionTarget
	for _, se := range s.data {
		if se.NodeID != nodeID {
			continue
		}
		if minUpdatedAt > 0 && se.UpdatedAt < minUpdatedAt {
			continue
		}
		if !aiServiceMatchesFilter(se, serviceID) {
			continue
		}
		out = append(out, nodeRegressionTargetsFrom(se, lastGen))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// seriesPresent 报告序列是否出现在该节点最近一次快照中（P1-01 R3/R4 在场判定：
// 快照代号相等，秒级时间戳相等判定无法区分同一秒内的两次快照）。
// 调用方持有 s.mu。
func (s *aiHistoryStore) seriesPresent(se *aiHistorySeries) bool {
	gen := s.snapGen[se.NodeID]
	return gen != 0 && se.LastSnapGen == gen
}

// seriesKeysByName 返回节点上显示名恰好为 name 的全部序列 history key（确定性
// 排序）。R3-P1-01 跨版本迁移用：把遗留持久化的显示名身份映射回稳定 key。
func (s *aiHistoryStore) seriesKeysByName(nodeID, name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, se := range s.data {
		if se.NodeID == nodeID && se.Name == name {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// queryAIHistory 按 step 桶聚合若干序列在 [from,to] 区间的数据；三层采样来源由
// collectTieredSamples 无损划界（fine 优先 → minute 补 → coarse 补，无丢失无双计），
// 开放桶按已收口桶同等对待；空桶输出 gap 点（missing != zero）。
func (s *aiHistoryStore) queryAIHistory(nodeID, serviceID string, from, to int64, step int64) []aiHistoryPoint {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var series []*aiHistorySeries
	for _, se := range s.data {
		if nodeID != "" && se.NodeID != nodeID {
			continue
		}
		if serviceID != "" &&
			se.RecordID != serviceID &&
			se.Key != nodeID+"|"+serviceID &&
			!strings.HasSuffix(se.Key, "|"+serviceID) {
			continue
		}
		if se.UpdatedAt < from-step {
			continue
		}
		series = append(series, se)
	}
	sort.Slice(series, func(i, j int) bool { return series[i].Key < series[j].Key })

	// 点数与 handleAIHistory / aiHistoryScopedParams 同口径上界：输出点数
	// = floor((to-from)/step)+1，步长保证 ≥ ceil(range/(maxPoints-1)) 时点数
	// ≤ maxPoints；此处再收敛一次防御性上限（如 7d + step=300 的调用方）。
	nb := int((to-from)/step) + 1
	if nb > aiHistoryMaxPoints {
		nb = aiHistoryMaxPoints
	}
	accs := make([]aiHistAgg, nb)

	foldBucket := func(a *aiHistAgg, b aiHistBucket) {
		a.n += b.N
		a.valid += b.Valid
		a.gaps += b.Gaps
		a.genSum += b.SumGen
		a.promptSum += b.SumPrompt
		a.ttftSum += b.SumTTFT
		a.tpotSum += b.SumTPOT
		a.e2eSum += b.SumE2E
		a.qtimeSum += b.SumQTime
		a.prefillSum += b.SumPrefill
		a.kvSum += b.SumKV
		a.prefixSum += b.SumPrefix
		a.preemptSum += b.SumPre
		a.runSum += b.RunSum
		a.waitSum += b.WaitSum
		a.gwValid += b.GwValid
		a.gwReq += b.SumGwReq
		a.gwErr += b.SumGwErr
		if b.MaxTTFT > a.maxTTFT {
			a.maxTTFT = b.MaxTTFT
		}
		a.seen = true
	}
	foldSample := func(a *aiHistAgg, samp aiHistSample) {
		a.n++
		a.seen = true
		if samp.Gap {
			a.gaps++
			return
		}
		if samp.Valid {
			a.valid++
		}
		a.genSum += samp.Gen
		a.promptSum += samp.Prompt
		a.ttftSum += samp.TTFT
		a.tpotSum += samp.TPOT
		a.e2eSum += samp.E2E
		a.qtimeSum += samp.QTime
		a.prefillSum += samp.Prefill
		a.kvSum += samp.KV
		a.prefixSum += samp.Prefix
		a.preemptSum += samp.Preempt
		a.runSum += samp.Run
		a.waitSum += samp.Wait
		if samp.GatewayValid {
			a.gwValid++
			a.gwReq += samp.GatewayRequests
			a.gwErr += samp.GatewayErrors
		}
		if samp.TTFT > a.maxTTFT {
			a.maxTTFT = samp.TTFT
		}
	}

	for _, se := range series {
		collectTieredSamples(se, from, to,
			func(b aiHistBucket) {
				// 跨越窗口下界 from 的边界桶（b.T < from 且 b.T+dur > from，窗口内
				// 有 contribution）：有效时间戳 clamp 到 max(b.T, from) = from，归入
				// 首个输出桶 [from, from+step)，而非按 b.T 落负索引被整体丢弃。
				i := int((b.T - from) / step)
				if b.T < from && i < 0 {
					i = 0
				}
				if i >= 0 && i < nb {
					foldBucket(&accs[i], b)
				}
			},
			func(samp aiHistSample) {
				i := int((samp.T - from) / step)
				if i >= 0 && i < nb {
					foldSample(&accs[i], samp)
				}
			})
	}

	out := make([]aiHistoryPoint, 0, nb)
	for i := 0; i < nb; i++ {
		a := accs[i]
		pt := aiHistoryPoint{TimestampUnix: from + int64(i)*step}
		if !a.seen || a.n == 0 {
			pt.Gap = true
			out = append(out, pt)
			continue
		}
		pt.SampleCount = a.n
		pt.ValidSamples = a.valid
		pt.CoveragePct = round1(float64(a.valid) * 100 / float64(a.n))
		den := float64(a.n)
		if a.valid > 0 {
			vd := float64(a.valid)
			pt.AvgTTFTMs = round1(a.ttftSum / vd)
			pt.MaxTTFTMs = round1(a.maxTTFT)
			pt.AvgTPOTMs = round1(a.tpotSum / vd)
			pt.AvgE2EMs = round1(a.e2eSum / vd)
			pt.AvgPrefillMs = round1(a.prefillSum / vd)
			pt.AvgQueueMs = round1(a.qtimeSum / vd)
			pt.KVCachePct = round1(a.kvSum / vd)
			pt.PrefixHitPct = round1(a.prefixSum / vd)
		}
		pt.GenToksPerSec = round1(a.genSum / den)
		pt.PromptToksSec = round1(a.promptSum / den)
		pt.RunAvg = round1(float64(a.runSum) / den)
		pt.WaitAvg = round1(float64(a.waitSum) / den)
		pt.PreemptTotal = round1(a.preemptSum)
		pt.GatewayValidSamples = a.gwValid
		pt.RequestsDelta = a.gwReq
		pt.RequestErrorsDelta = a.gwErr
		if a.gwReq > 0 {
			rate := round1(a.gwErr * 100 / a.gwReq)
			pt.ErrorRatePct = &rate
		}
		if a.gaps > 0 && a.valid == 0 {
			pt.Gap = true
		}
		out = append(out, pt)
	}
	return out
}

// aiHistoryPoint 是查询层输出点。
type aiHistoryPoint struct {
	TimestampUnix int64   `json:"timestamp_unix"`
	SampleCount   int     `json:"sample_count"`
	ValidSamples  int     `json:"valid_samples"`
	CoveragePct   float64 `json:"coverage_pct"`
	Gap           bool    `json:"gap,omitempty"`
	AvgTTFTMs     float64 `json:"avg_ttft_ms,omitempty"`
	MaxTTFTMs     float64 `json:"max_ttft_ms,omitempty"`
	AvgTPOTMs     float64 `json:"avg_tpot_ms,omitempty"`
	AvgE2EMs      float64 `json:"avg_e2e_ms,omitempty"`
	AvgPrefillMs  float64 `json:"avg_prefill_ms,omitempty"`
	AvgQueueMs    float64 `json:"avg_queue_time_ms,omitempty"`
	GenToksPerSec float64 `json:"gen_toks_per_sec,omitempty"`
	PromptToksSec float64 `json:"prompt_toks_per_sec,omitempty"`
	RunAvg        float64 `json:"requests_running,omitempty"`
	WaitAvg       float64 `json:"requests_waiting,omitempty"`
	KVCachePct    float64 `json:"kv_cache_usage_pct,omitempty"`
	PrefixHitPct  float64 `json:"prefix_cache_hit_rate_pct,omitempty"`
	PreemptTotal  float64 `json:"preemption_total,omitempty"`
	// S1 网关请求/错误窗口增量与错误率：GatewayValidSamples 为网关有效采样数；
	// ErrorRatePct 用指针区分「零错误率」与「无网关数据」（分母为零时缺省）。
	GatewayValidSamples int      `json:"gateway_valid_samples,omitempty"`
	RequestsDelta       float64  `json:"requests_delta,omitempty"`
	RequestErrorsDelta  float64  `json:"request_errors_delta,omitempty"`
	ErrorRatePct        *float64 `json:"error_rate_pct,omitempty"`
}

// aiHistAgg 是查询聚合中间态。
type aiHistAgg struct {
	n, valid, gaps                      int
	genSum, promptSum, ttftSum, tpotSum float64
	e2eSum, qtimeSum, prefillSum        float64
	kvSum, prefixSum, preemptSum        float64
	runSum, waitSum                     int
	gwValid                             int
	gwReq, gwErr                        float64
	maxTTFT                             float64
	seen                                bool
}

// round1AIHist 查询聚合输出用的 0.1 精度舍入（复用 ai_monitor.go 的 round1）。
