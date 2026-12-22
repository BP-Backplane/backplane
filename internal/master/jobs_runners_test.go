package master

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// runJobNode 执行单节点任务并返回终态结果（自行解析节点与会话）。仅测试使用：
// 生产路径经派发终界解析节点后走 runJobNodeWith。
func (s *Server) runJobNode(ctx context.Context, job BatchJob, target JobNodeResult) JobNodeResult {
	node, ok := s.store.GetNode(target.NodeID)
	if !ok {
		return JobNodeResult{NodeID: target.NodeID, Hostname: target.Hostname, Status: JobNodeOffline, Error: "节点不存在", ErrorCode: "node_missing"}
	}
	sessionOK := s.executor != nil && s.executor.HasSession(node.ID)
	return s.runJobNodeWith(ctx, job, target, *node, sessionOK, nil)
}

func TestRunJobNodeServiceControlSuccess(t *testing.T) {
	exec := newJobTestExecutor()
	// 真实 Linux Agent 形态：Data 嵌套 service（systemctl show 解析结果）。
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: "vllm.service：已重启", Data: map[string]any{
		"service": map[string]any{"name": "vllm.service", "active_state": "active", "sub_state": "running"},
	}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "vllm.service", Operation: "restart"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	if res.Data == nil || res.Data.Service == nil || !res.Data.Service.Confirmed || res.Data.Service.State != "active" {
		t.Fatalf("bad service data: %+v", res.Data)
	}
}

func TestRunJobNodeServiceControlAsyncAccepted(t *testing.T) {
	// 异步接受（--no-block 重启）：Agent 实际返回显式过渡态 activating
	// （P1-14：Linux/OpenRC/launchd/Windows 异步路径统一携带）→ Confirmed=false，
	// 仅异步接受（无状态观测的接受响应是 unknown，绝非异步接受）。
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: "已触发 vllm.service 重启，连接将在数秒内恢复",
		Data: map[string]any{"state": "activating"}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "vllm.service", Operation: "restart"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	if res.Data == nil || res.Data.Service == nil || res.Data.Service.Confirmed || res.Data.Service.Outcome != "async" {
		t.Fatalf("async acceptance must be unconfirmed async outcome: %+v", res.Data)
	}
}

func TestRunJobNodeServiceControlLegacyFlat(t *testing.T) {
	// 旧版扁平 confirmed/state 形态继续兼容。
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"confirmed": true, "state": "active"}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "start"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Data == nil || res.Data.Service == nil || !res.Data.Service.Confirmed || res.Data.Service.State != "active" {
		t.Fatalf("bad legacy service data: %+v", res.Data)
	}
}

func TestRunJobNodeServiceControlAgentError(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: false, Error: "unit not found"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "stop"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeFailed || res.Error != "unit not found" {
		t.Fatalf("bad result: %+v", res)
	}
}

func TestRunJobNodeServiceControlTimeoutAmbiguous(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 5, Params: JobParams{Unit: "x.service", Operation: "restart"}}
	start := time.Now()
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if time.Since(start) < 4*time.Second {
		t.Fatalf("timeout too fast: %v", time.Since(start))
	}
	if res.Status != JobNodeTimedOut || res.Output != "执行结果未知（超时后不自动重试）" {
		t.Fatalf("bad timeout result: %+v", res)
	}
}

func TestRunJobNodeHardwareSnapshotKeepsTopologyTimestamp(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"disk_management": map[string]any{
		"physical_disks": []map[string]any{{"device": "/dev/sda", "health_status": "FAILED"}},
	}}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	collected := time.Now().Add(-time.Hour).Unix()
	if err := srv.store.SaveTopologyReport("n1", protocol.NodeTopologyReport{NodeID: "n1", CollectedAt: collected, Graph: graph.TopologyGraph{}}); err != nil {
		t.Fatal(err)
	}
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	// 采集成功但硬件退化仍是成功节点（健康是独立维度）。
	if res.Status != JobNodeSucceeded {
		t.Fatalf("degraded hardware should still succeed: %+v", res)
	}
	if res.Data == nil || res.Data.Hardware == nil {
		t.Fatal("missing hardware data")
	}
	if res.Data.Hardware.TopologyCollectedAtUnix != collected {
		t.Fatalf("topology timestamp not preserved: %d", res.Data.Hardware.TopologyCollectedAtUnix)
	}
	var hasSmartDegraded bool
	for _, f := range res.Data.Hardware.Findings {
		if f.Check == "smart" {
			hasSmartDegraded = true
		}
	}
	if !hasSmartDegraded {
		t.Fatalf("smart degradation missing: %+v", res.Data.Hardware.Findings)
	}
}

func TestRunJobNodeHardwareSnapshotAccelerators(t *testing.T) {
	// 加速卡显式输出：温度/显存/ECC 来自拓扑报告 GPUMetrics（P1-14）。
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	if err := srv.store.SaveTopologyReport("n1", protocol.NodeTopologyReport{
		NodeID: "n1", CollectedAt: time.Now().Unix(),
		GPUMetrics: []protocol.GPUDynamicMetric{{
			Name: "GPU-0", UtilGPU: 55, MemUsedMB: 40000, MemTotalMB: 80000,
			TempC: 71.5, ECCCorrected: 2, ECCUncorrected: 1,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	if res.Data == nil || res.Data.Hardware == nil || len(res.Data.Hardware.GPUs) != 1 {
		t.Fatalf("missing accelerator data: %+v", res.Data)
	}
	gpu := res.Data.Hardware.GPUs[0]
	if gpu.TempC != 71.5 || gpu.MemUsedMB != 40000 || gpu.ECCErr != 3 {
		t.Fatalf("bad accelerator summary: %+v", gpu)
	}
}

func TestRunJobNodeHardwareSnapshotSmartAgentError(t *testing.T) {
	// P1-14：disk_smart 采集失败（agent 错误）→ 节点失败并显式记 finding，
	// 绝不再产出成功目标。
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: false, Error: "smartctl 不存在"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeFailed || res.ErrorCode != "smart_collect_failed" {
		t.Fatalf("smart collect failure must fail node: %+v", res)
	}
	var found bool
	for _, f := range res.Data.Hardware.Findings {
		if f.Check == "smart" && strings.Contains(f.Summary, "smartctl") {
			found = true
		}
	}
	if !found {
		t.Fatalf("smart agent error not surfaced: %+v", res.Data.Hardware.Findings)
	}
}

// TestRunJobNodeHardwareSnapshotSmartDeadline 验证 P1-14：SMART 采集超时
// 传播为 timed_out（绝非成功目标）。
func TestRunJobNodeHardwareSnapshotSmartDeadline(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 5}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeTimedOut || res.ErrorCode != "timeout" {
		t.Fatalf("smart deadline must time out: %+v", res)
	}
}

func TestRunJobNodeAISnapshotGatewayAndRegressions(t *testing.T) {
	// 网关窗口摘要（共享历史 1h 窗口增量，P1-14）+ 既有回归发现（历史足够时）。
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
		CollectedAtUnix: 12345,
		Services: []protocol.AIServiceRecord{{
			ID: "svc1", Name: "vllm", Engine: "vllm-pjh", Status: "healthy",
			Metrics: &protocol.AIMetricsSnapshot{
				RequestsRunning: 1, RequestsTotal: 100000, RequestErrorsTotal: 70000, ErrorRatePct: 70.0,
			},
			Gateway: &protocol.AIGatewayMonitor{Mode: "pjh", ActiveCount: 3},
		}},
	}}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	// 注入历史序列制造回归：TTFT 当前窗口显著恶化；网关窗口增量独立于累计计数
	// （累计 100000/70000 绝不冒充窗口摘要）。
	now := time.Now().Unix()
	minute := now - (now % 60)
	srv.aiMonitor.history.mu.Lock()
	srv.aiMonitor.history.data["n1|svc1"] = &aiHistorySeries{
		NodeID: "n1", Key: "n1|svc1", RecordID: "svc1", Name: "vllm", UpdatedAt: now,
		Minute: []aiHistBucket{
			{T: minute - 4200, N: 10, Valid: 10, SumGen: 1000, SumTTFT: 40, SumTPOT: 8, SumE2E: 100, SumQTime: 2, SumPrefill: 10, SumKV: 20, SumPrefix: 30, SumPre: 0, RunSum: 2, WaitSum: 1, MaxTTFT: 50, GwValid: 10, SumGwReq: 40, SumGwErr: 2},
			{T: minute - 120, N: 10, Valid: 10, SumGen: 400, SumTTFT: 400, SumTPOT: 80, SumE2E: 900, SumQTime: 20, SumPrefill: 90, SumKV: 90, SumPrefix: 5, SumPre: 0, RunSum: 8, WaitSum: 7, MaxTTFT: 900, GwValid: 10, SumGwReq: 60, SumGwErr: 5},
		},
	}
	srv.aiMonitor.history.mu.Unlock()
	job := BatchJob{Type: JobAISnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	svc := res.Data.AI.Services[0]
	if svc.GatewayActive != 3 || svc.GatewayMode != "pjh" {
		t.Fatalf("bad gateway summary: %+v", svc)
	}
	// 窗口增量：当前窗口（minute-120 桶）60 请求/5 错误；基线桶在窗口外不计。
	if svc.GatewayRequests != 60 || svc.GatewayErrors != 5 || svc.GatewayErrorRatePct != 5*100.0/60 {
		t.Fatalf("gateway window delta wrong (must exclude lifetime counters): %+v", svc)
	}
	if svc.GatewayWindowSec != 3600 {
		t.Fatalf("missing gateway window metadata: %+v", svc)
	}
	if len(res.Data.AI.Regressions) == 0 {
		t.Fatalf("expected regression findings, got %+v", res.Data.AI)
	}
}

// TestRunJobNodeAISnapshotMissingPayload 验证 P1-14：ai_snapshot 缺失绝不是
// 空成功快照。
func TestRunJobNodeAISnapshotMissingPayload(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: "ok"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobAISnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeFailed {
		t.Fatalf("missing ai_snapshot must fail: %+v", res)
	}
	if !strings.Contains(res.Error, "ai_snapshot") {
		t.Fatalf("bad error: %+v", res)
	}
}

// TestRunJobNodeAISnapshotInfoFindingsExcluded 验证 P1-14：覆盖不足的
// informational（info）发现绝不混入回归结果。
func TestRunJobNodeAISnapshotInfoFindingsExcluded(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
		CollectedAtUnix: time.Now().Unix(),
		Services: []protocol.AIServiceRecord{{
			ID: "svc-low", Name: "low", Engine: "vllm", Status: "healthy",
			Gateway: &protocol.AIGatewayMonitor{Mode: "pjh"},
		}},
	}}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	// 低覆盖序列：只产生 info 覆盖不足提示。
	now := time.Now().Unix()
	minute := now - (now % 60)
	srv.aiMonitor.history.mu.Lock()
	srv.aiMonitor.history.data["n1|svc-low"] = &aiHistorySeries{
		NodeID: "n1", Key: "n1|svc-low", RecordID: "svc-low", Name: "low", UpdatedAt: now,
		Minute: []aiHistBucket{{T: minute - 120, N: 10, Valid: 2, SumGen: 200, SumTTFT: 20, SumTPOT: 4, SumE2E: 50, SumQTime: 1, SumPrefill: 5, SumKV: 10, SumPrefix: 15, SumPre: 0, RunSum: 1, WaitSum: 0, MaxTTFT: 25}},
	}
	srv.aiMonitor.history.mu.Unlock()
	job := BatchJob{Type: JobAISnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	if len(res.Data.AI.Regressions) != 0 {
		t.Fatalf("info findings must be excluded: %+v", res.Data.AI.Regressions)
	}
}

func TestRunJobNodeHardwareSnapshotOffline(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOffline})
	job := BatchJob{Type: JobHardwareSnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeOffline {
		t.Fatalf("expected offline, got %s", res.Status)
	}
}

func TestRunJobNodeAISnapshotSanitized(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"ai_snapshot": protocol.AIServicesSnapshot{
		CollectedAtUnix: 12345,
		Services: []protocol.AIServiceRecord{{
			Name: "vllm", Engine: "vllm", Status: "healthy",
			Cmdline:  "vllm serve --api-key sk-secret",
			Models:   []protocol.AIModelInfo{{Name: "m1"}},
			Metrics:  &protocol.AIMetricsSnapshot{RequestsRunning: 2, KVCacheUsagePct: 40},
			Endpoint: "http://10.0.0.1:8000/v1",
			ManualID: "ep1",
		}},
	}}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobAISnapshot, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeSucceeded {
		t.Fatalf("status %s err %s", res.Status, res.Error)
	}
	svc := res.Data.AI.Services[0]
	if svc.Name != "vllm" || svc.ModelCount != 1 || svc.RequestsRun != 2 || svc.KVCachePct != 40 {
		t.Fatalf("bad service mapping: %+v", svc)
	}
	// 白名单字段之外绝不落盘：Cmdline/Endpoint/ManualID 不在结构体中。
	raw, _ := json.Marshal(res.Data.AI)
	if strings.Contains(string(raw), "sk-secret") || strings.Contains(string(raw), "10.0.0.1") || strings.Contains(string(raw), "ep1") {
		t.Fatalf("secret leaked into ai snapshot: %s", raw)
	}
}

func TestRunJobNodePackageCheck(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"pkg_check": protocol.PackageUpdateCheck{
		Manager: "apt", Supported: true, CheckedAtUnix: 1, AvailableCount: 2,
		Packages: []protocol.PackageUpdateItem{{Name: "a"}, {Name: "b"}},
	}}}
	exec.resp["n2"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"pkg_check": protocol.PackageUpdateCheck{
		Manager: "apt", Supported: false, UnavailableReason: "apt 不存在",
	}}}
	// n3：老 Agent 不识别动作（无 pkg_check 数据）。
	exec.resp["n3"] = &protocol.CommandResponse{OK: false, Error: "unknown action"}
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "n1", Status: graph.StatusOnline},
		NodeRecord{ID: "n2", Status: graph.StatusOnline},
		NodeRecord{ID: "n3", Status: graph.StatusOnline})
	job := BatchJob{Type: JobPackageCheck, TimeoutSec: 10}
	if res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"}); res.Status != JobNodeSucceeded || res.Data.Package.AvailableCount != 2 {
		t.Fatalf("supported check wrong: %+v", res)
	}
	if res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n2"}); res.Status != JobNodeUnsupported {
		t.Fatalf("unsupported platform wrong: %+v", res)
	}
	if res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n3"}); res.Status != JobNodeUnsupported {
		t.Fatalf("old agent wrong: %+v", res)
	}
}

func TestValidateJobParams(t *testing.T) {
	if err := validateJobParams(JobServiceControl, JobParams{Unit: "vllm.service", Operation: "restart"}); err != nil {
		t.Fatal(err)
	}
	if err := validateJobParams(JobServiceControl, JobParams{Unit: "x; rm -rf /", Operation: "restart"}); err == nil {
		t.Fatal("shell metachar unit accepted")
	}
	if err := validateJobParams(JobServiceControl, JobParams{Unit: "x.service", Operation: "enable"}); err == nil {
		t.Fatal("enable accepted")
	}
	if err := validateJobParams(JobPackageCheck, JobParams{Manager: "APT"}); err != nil {
		t.Fatal(err)
	}
	// P1-15：Master 接受的管理器与 Agent 执行路径对齐（无 yum 后端）。
	if err := validateJobParams(JobPackageCheck, JobParams{Manager: "yum"}); err == nil {
		t.Fatal("yum accepted without agent execution path")
	}
	if err := validateJobParams(JobPackageCheck, JobParams{Manager: "npm"}); err == nil {
		t.Fatal("unknown manager accepted")
	}
	if err := validateJobParams("bogus", JobParams{}); err == nil {
		t.Fatal("unknown type accepted")
	}
}

// TestRunJobNodeOutputTruncationFlag 验证 P1-14：输出截断时 Truncated 标志
// 真实赋值（文档化元数据绝不缺失）。
func TestRunJobNodeOutputTruncationFlag(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: strings.Repeat("x", jobsMaxNodeOutput+100)}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobServiceControl, TimeoutSec: 10, Params: JobParams{Unit: "x.service", Operation: "start"}}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if !res.Truncated {
		t.Fatalf("truncation flag missing: %+v", res)
	}
	// 未超限时不误标。
	exec2 := newJobTestExecutor()
	exec2.resp["n2"] = &protocol.CommandResponse{OK: true, Output: "short"}
	srv2 := jobTestServerWithNodes(t, exec2, NodeRecord{ID: "n2", Status: graph.StatusOnline})
	res2 := srv2.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n2"})
	if res2.Truncated {
		t.Fatalf("false truncation flag: %+v", res2)
	}
}

// TestRunJobNodePackageCheckExecFailureDistinct 验证 P1-15：Agent 报告的执行
// 失败（pkg_check_failed）记节点失败，与旧版本 unsupported 显式区分。
func TestRunJobNodePackageCheckExecFailureDistinct(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: false, Code: "pkg_check_failed", Error: "dnf check-update 退出码 1"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline})
	job := BatchJob{Type: JobPackageCheck, TimeoutSec: 10}
	res := srv.runJobNode(context.Background(), job, JobNodeResult{NodeID: "n1"})
	if res.Status != JobNodeFailed || res.ErrorCode != "check_failed" {
		t.Fatalf("exec failure must be node failure: %+v", res)
	}
}
