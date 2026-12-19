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

func TestRunJobNodeServiceControlSuccess(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Output: "restarted", Data: map[string]any{"confirmed": true, "state": "active"}}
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
	if err := validateJobParams(JobPackageCheck, JobParams{Manager: "npm"}); err == nil {
		t.Fatal("unknown manager accepted")
	}
	if err := validateJobParams("bogus", JobParams{}); err == nil {
		t.Fatal("unknown type accepted")
	}
}
