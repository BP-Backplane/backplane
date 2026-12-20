package master

// jobs_types.go — S3 分组批量任务中心（Job Center）数据契约。
//
// 持久化形态：每任务一个版本化 JSON 文档（<DataDir>/jobs/job_<id>.json），
// 公共 API 对象（BatchJob）与私有授权元数据（jobAuthMeta）分字段存放。

import (
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// 任务类型（冻结常量）。
const (
	JobServiceControl   = "service_control"
	JobHardwareSnapshot = "hardware_snapshot"
	JobAISnapshot       = "ai_snapshot"
	JobPackageCheck     = "package_check"
)

// 任务状态。
const (
	JobStatusQueued      = "queued"
	JobStatusRunning     = "running"
	JobStatusSucceeded   = "succeeded"
	JobStatusPartial     = "partial"
	JobStatusFailed      = "failed"
	JobStatusCancelling  = "cancelling"
	JobStatusCancelled   = "cancelled"
	JobStatusInterrupted = "interrupted"
)

// 单节点执行状态。
const (
	JobNodePending     = "pending"
	JobNodeRunning     = "running"
	JobNodeSucceeded   = "succeeded"
	JobNodeFailed      = "failed"
	JobNodeTimedOut    = "timed_out"
	JobNodeOffline     = "offline"
	JobNodeUnsupported = "unsupported"
	JobNodeCancelled   = "cancelled"
	JobNodeInterrupted = "interrupted"
)

// 任务限额（与规格 3.4 对齐）。
const (
	jobsMaxRequestBody     = 16 * 1024
	jobsMaxGroupLen        = 128
	jobsMaxTargets         = 256
	jobsDefaultConcurrency = 6
	jobsMinConcurrency     = 1
	jobsMaxConcurrency     = 16
	jobsGlobalConcurrency  = 32
	jobsMaxActiveJobs      = 16
	jobsQueueCapacity      = 100
	jobsDefaultTimeoutSec  = 60
	jobsMinTimeoutSec      = 5
	jobsMaxTimeoutSec      = 300
	jobsMaxUnitLen         = 256
	jobsMaxNodeOutput      = 64 * 1024
	jobsRetentionDays      = 30
	jobsRetentionTerminal  = 500
	// jobsDocVersion 是任务文档落盘版本号。v2 起 mutation_audited 字段具备
	// 明确语义（P1-16/R8/R9）：v1 历史文档在加载时只升版本号，MutationAudited
	// 保持持久化原值（e897098 排队取消写入的 FinalAudited=true 且
	// MutationAudited=false 是真实未完成义务，绝不盲目提升）；MutationAudited=
	// false 的终态服务任务重启后仍受保留保护并由周期对账重建一次。
	jobsDocVersion = 2
	// jobsSaveRetries 是状态落盘的有界重试次数（P1-09：持久化失败不静默）。
	jobsSaveRetries = 3
	// jobsRecoveryInterval 是待恢复迁移队列的重试周期（P1-09）。
	jobsRecoveryInterval = 30 * time.Second
	// jobsIdemWaitTimeout 是并发同键请求等待既有预留完成的上限（P1-11）。
	jobsIdemWaitTimeout = 5 * time.Second
	// jobsAuditedMapLimit 是终态审计去重表的有界上限（P1-13：进程本地表绝不无界增长）。
	jobsAuditedMapLimit = 4096
)

// jobsSaveRecoveryMaxAttempts 是单条待恢复迁移的重试观测阈值（P1-09：超过后
// 仍绝不丢弃，保留至持久化/恢复；var 供测试压缩观测）。
var jobsSaveRecoveryMaxAttempts = 20

// JobProgress 是任务进度计数（completed = 已结束节点数）。
type JobProgress struct {
	Total     int `json:"total"`
	Pending   int `json:"pending"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Completed int `json:"completed"`
}

// JobParams 是任务参数（按类型取用）。
type JobParams struct {
	Unit      string `json:"unit,omitempty"`
	Operation string `json:"operation,omitempty"`
	Manager   string `json:"manager,omitempty"`
}

// JobNodeData 是节点结果的结构化载荷（各类型专属，已脱敏）。
type JobNodeData struct {
	Service  *JobServiceData              `json:"service,omitempty"`
	Hardware *JobHardwareData             `json:"hardware,omitempty"`
	AI       *JobAISnapshotData           `json:"ai,omitempty"`
	Package  *protocol.PackageUpdateCheck `json:"package,omitempty"`
}

// JobServiceData 是 service_control 节点结果。
type JobServiceData struct {
	Unit      string `json:"unit"`
	Operation string `json:"operation"`
	// Confirmed 表示 Agent 返回了确认状态；false 表示仅接受异步操作或结果未知。
	Confirmed bool `json:"confirmed,omitempty"`
	// Outcome 是状态与操作语义的精确分类（P1-14）：confirmed（目标态达成）/
	// async（activating/deactivating 过渡态，仅异步接受）/ contradictory
	// （状态与操作矛盾，如 start 后 inactive）/ unknown（状态缺失或无法判定）。
	Outcome string `json:"outcome,omitempty"`
	State   string `json:"state,omitempty"`
}

// JobHardwareData 是 hardware_snapshot 节点结果。
type JobHardwareData struct {
	// TopologyCollectedAtUnix 保留拓扑报告的原始采集时间（缓存报告绝不冒充新鲜观测）。
	TopologyCollectedAtUnix int64                      `json:"topology_collected_at_unix,omitempty"`
	Health                  []inspectionHealthCoverage `json:"health,omitempty"`
	Findings                []nodeInspectionFinding    `json:"findings,omitempty"`
	// GPUs 是加速卡显式摘要（温度/显存/ECC，来自拓扑报告 GPUMetrics）。
	GPUs []JobAIGPUData `json:"gpus,omitempty"`
}

// JobAIServiceData 是 ai_snapshot 的单个服务摘要（不含凭据/头部/命令行/客户端 IP）。
type JobAIServiceData struct {
	Name         string  `json:"name,omitempty"`
	Engine       string  `json:"engine,omitempty"`
	Health       string  `json:"health,omitempty"`
	Ready        bool    `json:"ready,omitempty"`
	ModelCount   int     `json:"model_count,omitempty"`
	RequestsRun  int     `json:"requests_running,omitempty"`
	RequestsWait int     `json:"requests_waiting,omitempty"`
	TTFTMs       float64 `json:"ttft_ms,omitempty"`
	TPOTMs       float64 `json:"tpot_ms,omitempty"`
	Throughput   float64 `json:"throughput_tps,omitempty"`
	KVCachePct   float64 `json:"kv_cache_pct,omitempty"`
	GatewayMode  string  `json:"gateway_mode,omitempty"`
	// 网关请求/错误窗口摘要（P1-14：共享历史窗口增量，绝非网关生命周期累计计数）。
	GatewayActive       int     `json:"gateway_active,omitempty"`
	GatewayRequests     float64 `json:"gateway_requests,omitempty"`
	GatewayErrors       float64 `json:"gateway_errors,omitempty"`
	GatewayErrorRatePct float64 `json:"gateway_error_rate_pct,omitempty"`
	GatewayWindowSec    int64   `json:"gateway_window_sec,omitempty"`
}

// JobAIRegressionData 是 ai_snapshot 附带的既有回归发现摘要（历史足够时才出现）。
type JobAIRegressionData struct {
	ServiceID   string  `json:"service_id,omitempty"`
	ServiceName string  `json:"service_name,omitempty"`
	Metric      string  `json:"metric"`
	Severity    string  `json:"severity"`
	Current     float64 `json:"current"`
	Baseline    float64 `json:"baseline"`
	ChangePct   float64 `json:"change_pct"`
	Message     string  `json:"message,omitempty"`
}

// JobAIGPUData 是 ai_snapshot 的单卡摘要。
type JobAIGPUData struct {
	Name       string  `json:"name,omitempty"`
	UtilPct    float64 `json:"util_pct,omitempty"`
	MemUsedMB  uint64  `json:"mem_used_mb,omitempty"`
	MemTotalMB uint64  `json:"mem_total_mb,omitempty"`
	ECCErr     uint64  `json:"ecc_errors,omitempty"`
	TempC      float64 `json:"temp_c,omitempty"`
}

// JobAISnapshotData 是 ai_snapshot 节点结果。
type JobAISnapshotData struct {
	CollectedAtUnix int64                 `json:"collected_at_unix"`
	Services        []JobAIServiceData    `json:"services,omitempty"`
	GPUs            []JobAIGPUData        `json:"gpus,omitempty"`
	Regressions     []JobAIRegressionData `json:"regressions,omitempty"`
}

// JobNodeResult 是单节点执行结果。
type JobNodeResult struct {
	NodeID         string       `json:"node_id"`
	Hostname       string       `json:"hostname,omitempty"`
	Status         string       `json:"status"`
	StartedAtUnix  int64        `json:"started_at_unix,omitempty"`
	FinishedAtUnix int64        `json:"finished_at_unix,omitempty"`
	DurationMs     int64        `json:"duration_ms,omitempty"`
	Output         string       `json:"output,omitempty"`
	ErrorCode      string       `json:"error_code,omitempty"`
	Error          string       `json:"error,omitempty"`
	Truncated      bool         `json:"truncated,omitempty"`
	Data           *JobNodeData `json:"data,omitempty"`
}

// BatchJob 是公共 API 对象（不含授权元数据）。
type BatchJob struct {
	ID             string          `json:"id"`
	Type           string          `json:"type"`
	Group          string          `json:"group"`
	Status         string          `json:"status"`
	CreatedBy      string          `json:"created_by"`
	CreatedAtUnix  int64           `json:"created_at_unix"`
	StartedAtUnix  int64           `json:"started_at_unix,omitempty"`
	FinishedAtUnix int64           `json:"finished_at_unix,omitempty"`
	Concurrency    int             `json:"concurrency"`
	TimeoutSec     int             `json:"timeout_sec"`
	Params         JobParams       `json:"params"`
	Progress       JobProgress     `json:"progress"`
	Results        []JobNodeResult `json:"results,omitempty"`
}

// JobNodeSummary 是列表/详情中的节点摘要（省略完整输出）。
type JobNodeSummary struct {
	NodeID     string `json:"node_id"`
	Hostname   string `json:"hostname,omitempty"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// jobAuthMeta 是私有授权元数据（随任务文档落盘，绝不出现在公共 API）。
// AccountID 绑定 Cookie 会话的稳定账号生成身份（P0-01：账号删除重建后
// 同名新账号绝不继承历史任务的归属与幂等所有权）。
type jobAuthMeta struct {
	Actor        string   `json:"actor"`
	AccountID    string   `json:"account_id,omitempty"`
	AuthMethod   string   `json:"auth_method"` // cookie | pat
	CredentialID string   `json:"credential_id,omitempty"`
	Restricted   bool     `json:"restricted"`
	Role         string   `json:"role"`
	ScopeGroups  []string `json:"scope_groups,omitempty"`
	ScopeNodeIDs []string `json:"scope_node_ids,omitempty"`
}

// jobStoreDoc 是 <DataDir>/jobs/job_<id>.json 的落盘文档。
// Revision 是单调修订号：存储拒绝旧修订覆盖新修订（P1-09 串行化状态迁移）。
// FinalAudited 是终态审计补记的持久化幂等标记（P1-13/P1-16：重启后不重复补记，
// 审计写入失败时不落标记，下次启动可重放）。
// MutationAudited 是逐目标变更审计义务的完成标记（P1-16：周期对账只重建尚未
// 完成变更审计对账的终态服务任务，绝不重放全部保留任务）。
type jobStoreDoc struct {
	Version         int         `json:"version"`
	Revision        int64       `json:"revision,omitempty"`
	Job             BatchJob    `json:"job"`
	Auth            jobAuthMeta `json:"auth"`
	FinalAudited    bool        `json:"final_audited,omitempty"`
	MutationAudited bool        `json:"mutation_audited,omitempty"`
}

// BatchJobCreateRequest 是 POST /api/v1/jobs 的请求体。
type BatchJobCreateRequest struct {
	Type        string    `json:"type"`
	Group       string    `json:"group"`
	Concurrency int       `json:"concurrency,omitempty"`
	TimeoutSec  int       `json:"timeout_sec,omitempty"`
	Params      JobParams `json:"params,omitempty"`
	Confirm     bool      `json:"confirm,omitempty"`
}

// isJobTerminalStatus 判断任务是否已到终态（保留策略只清理终态任务）。
func isJobTerminalStatus(status string) bool {
	switch status {
	case JobStatusSucceeded, JobStatusPartial, JobStatusFailed, JobStatusCancelled, JobStatusInterrupted:
		return true
	}
	return false
}

// isJobNodeTerminalStatus 判断节点结果是否终态。
func isJobNodeTerminalStatus(status string) bool {
	switch status {
	case JobNodeSucceeded, JobNodeFailed, JobNodeTimedOut, JobNodeOffline, JobNodeUnsupported, JobNodeCancelled, JobNodeInterrupted:
		return true
	}
	return false
}

// jobTerminalSummary 计算任务终态：全部成功 → succeeded；有成功也有失败 → partial；
// 全失败 → failed；取消/中断优先。
func jobTerminalSummary(job BatchJob) string {
	if job.Status == JobStatusCancelling {
		return JobStatusCancelled
	}
	if job.Status == JobStatusInterrupted {
		return JobStatusInterrupted
	}
	var succeeded, unsuccessful int
	for _, res := range job.Results {
		if res.Status == JobNodeSucceeded {
			succeeded++
		} else {
			unsuccessful++
		}
	}
	switch {
	case succeeded > 0 && unsuccessful == 0:
		return JobStatusSucceeded
	case succeeded > 0:
		return JobStatusPartial
	default:
		return JobStatusFailed
	}
}

// recomputeJobProgress 由节点结果重算进度（过滤后调用亦成立）。
func recomputeJobProgress(job *BatchJob) {
	p := JobProgress{Total: len(job.Results)}
	for _, res := range job.Results {
		switch {
		case res.Status == JobNodePending:
			p.Pending++
		case res.Status == JobNodeRunning:
			p.Running++
		case res.Status == JobNodeSucceeded:
			p.Succeeded++
		case isJobNodeTerminalStatus(res.Status):
			p.Failed++
		}
		if isJobNodeTerminalStatus(res.Status) {
			p.Completed++
		}
	}
	job.Progress = p
}
