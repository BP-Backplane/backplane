package master

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// jobTestExecutor 是可编程假执行器：按节点注入响应/错误/panic/阻塞。
type jobTestExecutor struct {
	mu        sync.Mutex
	inflight  int
	maxConcur int
	started   map[string]int
	resp      map[string]*protocol.CommandResponse
	err       map[string]error
	panicNode map[string]bool
	block     chan struct{} // 非 nil 时 ExecuteCommand 阻塞直到收到信号或 ctx 结束
	countAll  atomic.Int64
}

func newJobTestExecutor() *jobTestExecutor {
	return &jobTestExecutor{started: map[string]int{}, resp: map[string]*protocol.CommandResponse{}, err: map[string]error{}, panicNode: map[string]bool{}}
}

func (e *jobTestExecutor) HasSession(string) bool { return true }
func (e *jobTestExecutor) ActiveCount() int       { return 1 }

func (e *jobTestExecutor) ExecuteCommand(ctx context.Context, nodeID string, _ protocol.CommandRequest) (*protocol.CommandResponse, error) {
	e.mu.Lock()
	e.inflight++
	if e.inflight > e.maxConcur {
		e.maxConcur = e.inflight
	}
	e.started[nodeID]++
	e.mu.Unlock()
	e.countAll.Add(1)
	defer func() {
		e.mu.Lock()
		e.inflight--
		e.mu.Unlock()
	}()
	if e.panicNode[nodeID] {
		panic("boom " + nodeID)
	}
	if e.block != nil {
		select {
		case <-e.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err, ok := e.err[nodeID]; ok {
		return nil, err
	}
	if resp, ok := e.resp[nodeID]; ok {
		return resp, nil
	}
	return &protocol.CommandResponse{OK: true, Output: "ok"}, nil
}

func (e *jobTestExecutor) maxConcurrency() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.maxConcur
}

func jobTestServerWithNodes(t *testing.T, exec CommandExecutor, nodes ...NodeRecord) *Server {
	t.Helper()
	srv, _ := alertTestServer(t)
	srv.executor = exec
	srv.aiMonitor.SetExecutor(exec)
	for i := range nodes {
		if err := srv.store.SaveNode(&nodes[i]); err != nil {
			t.Fatal(err)
		}
	}
	return srv
}

// waitForNodeStart 等待执行器累计启动至少 n 个节点执行（阻塞执行器下任务
// 保持 running，供取消/终态断言使用）。
func waitForNodeStart(t *testing.T, exec *jobTestExecutor, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for exec.countAll.Load() < int64(n) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if exec.countAll.Load() < int64(n) {
		t.Fatalf("only %d node executions started, want %d", exec.countAll.Load(), n)
	}
}

func waitForJobTerminal(t *testing.T, srv *Server, jobID string) BatchJob {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := srv.jobManager.store.Get(jobID)
		if ok && isJobTerminalStatus(job.Status) {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s never reached terminal status", jobID)
	return BatchJob{}
}

func TestJobManagerAsyncLifecycle(t *testing.T) {
	exec := newJobTestExecutor()
	// P1-14：服务变更必须有操作后状态观测才可确认——提供 active 状态。
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "n1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "h1"}, Meta: NodeMeta{Group: "prod"}})
	job := BatchJob{
		ID: "job_async", Type: JobServiceControl, Group: "prod", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10,
		Params:  JobParams{Unit: "vllm.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}},
	}
	recomputeJobProgress(&job)
	if err := srv.jobManager.Submit(job, jobAuthMeta{Actor: "admin", AuthMethod: "cookie"}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_async")
	if final.Status != JobStatusSucceeded {
		t.Fatalf("expected succeeded, got %s (%+v)", final.Status, final.Results)
	}
	if final.StartedAtUnix == 0 || final.FinishedAtUnix == 0 {
		t.Fatalf("missing timestamps: %+v", final)
	}
	// 持久化：新存储实例从同一目录恢复后结果完好。
	st2, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	got, ok := st2.Get("job_async")
	if !ok || got.Status != JobStatusSucceeded || len(got.Results) != 1 {
		t.Fatalf("persistence broken: %+v", got)
	}
}

func TestJobManagerConcurrencyCaps(t *testing.T) {
	exec := newJobTestExecutor()
	var nodes []NodeRecord
	for i := range 50 {
		nodes = append(nodes, NodeRecord{ID: "n" + itoa(i), Status: graph.StatusOnline, Meta: NodeMeta{Group: "big"}})
	}
	srv := jobTestServerWithNodes(t, exec, nodes...)
	results := make([]JobNodeResult, 0, 50)
	for _, n := range nodes {
		results = append(results, JobNodeResult{NodeID: n.ID, Status: JobNodePending})
	}
	job := BatchJob{ID: "job_cap", Type: JobHardwareSnapshot, Group: "big", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 4, TimeoutSec: 10, Results: results}
	recomputeJobProgress(&job)
	if err := srv.jobManager.Submit(job, jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_cap")
	if final.Status != JobStatusSucceeded {
		t.Fatalf("expected succeeded, got %s", final.Status)
	}
	if got := exec.maxConcurrency(); got > 4 {
		t.Fatalf("per-job concurrency exceeded: %d", got)
	}
	if exec.countAll.Load() != 50 {
		t.Fatalf("expected 50 executions, got %d", exec.countAll.Load())
	}
}

func TestJobManagerIsolation(t *testing.T) {
	exec := newJobTestExecutor()
	exec.panicNode["n-panic"] = true
	exec.err["n-err"] = context.DeadlineExceeded
	exec.block = make(chan struct{})
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "n-panic", Status: graph.StatusOnline, Meta: NodeMeta{Group: "iso"}},
		NodeRecord{ID: "n-offline", Status: graph.StatusOffline, Meta: NodeMeta{Group: "iso"}},
		NodeRecord{ID: "n-err", Status: graph.StatusOnline, Meta: NodeMeta{Group: "iso"}},
		NodeRecord{ID: "n-ok", Status: graph.StatusOnline, Meta: NodeMeta{Group: "iso"}})
	results := []JobNodeResult{{NodeID: "n-panic"}, {NodeID: "n-offline"}, {NodeID: "n-err"}, {NodeID: "n-ok"}}
	// P1-14：服务变更需要状态观测才可确认——n-ok 提供 active 状态。
	exec.resp["n-ok"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	job := BatchJob{ID: "job_iso", Type: JobServiceControl, Group: "iso", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 4, TimeoutSec: 5, Results: results,
		Params: JobParams{Unit: "x.service", Operation: "restart"}}
	recomputeJobProgress(&job)
	if err := srv.jobManager.Submit(job, jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	close(exec.block)
	final := waitForJobTerminal(t, srv, "job_iso")
	byNode := map[string]JobNodeResult{}
	for _, r := range final.Results {
		byNode[r.NodeID] = r
	}
	if byNode["n-panic"].Status != JobNodeFailed || byNode["n-panic"].ErrorCode != "panic" {
		t.Fatalf("panic not isolated: %+v", byNode["n-panic"])
	}
	if byNode["n-offline"].Status != JobNodeOffline {
		t.Fatalf("offline node wrong: %+v", byNode["n-offline"])
	}
	if byNode["n-err"].Status != JobNodeTimedOut {
		t.Fatalf("timeout node wrong: %+v", byNode["n-err"])
	}
	if byNode["n-ok"].Status != JobNodeSucceeded {
		t.Fatalf("sibling success lost: %+v", byNode["n-ok"])
	}
	if final.Status != JobStatusPartial {
		t.Fatalf("expected partial, got %s", final.Status)
	}
}

func TestJobManagerCancellationPendingNeverStart(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	var nodes []NodeRecord
	for i := range 10 {
		nodes = append(nodes, NodeRecord{ID: "c" + itoa(i), Status: graph.StatusOnline, Meta: NodeMeta{Group: "cancel"}})
	}
	srv := jobTestServerWithNodes(t, exec, nodes...)
	results := make([]JobNodeResult, 0, 10)
	for _, n := range nodes {
		results = append(results, JobNodeResult{NodeID: n.ID, Status: JobNodePending})
	}
	job := BatchJob{ID: "job_cancel", Type: JobHardwareSnapshot, Group: "cancel", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10, Results: results}
	recomputeJobProgress(&job)
	if err := srv.jobManager.Submit(job, jobAuthMeta{Actor: "admin"}); err != nil {
		t.Fatal(err)
	}
	// 等第一个节点进入执行后取消。
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := srv.jobManager.Cancel("job_cancel"); err != nil {
		t.Fatal(err)
	}
	close(exec.block)
	final := waitForJobTerminal(t, srv, "job_cancel")
	if final.Status != JobStatusCancelled {
		t.Fatalf("expected cancelled, got %s", final.Status)
	}
	if exec.countAll.Load() >= 10 {
		t.Fatalf("pending nodes started after cancel: %d", exec.countAll.Load())
	}
	for _, r := range final.Results {
		if r.Status != JobNodeCancelled && r.Status != JobNodeSucceeded && r.Status != JobNodeInterrupted {
			t.Fatalf("unexpected node status %s", r.Status)
		}
	}
}

func TestJobManagerRevokedCredentialBlocksDispatch(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, auth := patScopeTestServer(t, exec)
	for _, n := range []NodeRecord{
		{ID: "rv1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "rev"}},
		{ID: "rv2", Status: graph.StatusOnline, Meta: NodeMeta{Group: "rev"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	admin := patScopeLogin(t, ts)
	secret := patCreateToken(t, ts, admin, `{"name":"jobrev","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["rev"],"node_ids":["rv1","rv2"]}}`)
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"rev","concurrency":1}`, nil, secret)
	if resp.StatusCode != 202 {
		t.Fatalf("create: %d %s", resp.StatusCode, raw)
	}
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	// 等 rv1 进入执行（rv2 因并发 1 排队），随后撤销令牌。
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if exec.countAll.Load() == 0 {
		t.Fatal("first node never started")
	}
	_, tokRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/auth/tokens", "", admin)
	var tokenList struct {
		Tokens []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(tokRaw), &tokenList); err != nil {
		t.Fatal(err)
	}
	var tokenID string
	for _, tok := range tokenList.Tokens {
		if tok.Name == "jobrev" {
			tokenID = tok.ID
		}
	}
	if tokenID == "" {
		t.Fatal("token not listed")
	}
	revResp, _ := patDoJSONBody(t, ts, http.MethodDelete, "/api/v1/auth/tokens/"+tokenID, "", admin)
	if revResp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke: %d", revResp.StatusCode)
	}
	close(exec.block)
	final := waitForJobTerminal(t, srv, created.Job.ID)
	// 并发 1：先派发的节点在撤销前已执行（成功），后派发的节点复核失败。
	if final.Status != JobStatusPartial {
		t.Fatalf("expected partial after revocation, got %s", final.Status)
	}
	succeeded, revoked := 0, 0
	for _, r := range final.Results {
		switch {
		case r.Status == JobNodeSucceeded:
			succeeded++
		case r.Status == JobNodeFailed && r.ErrorCode == "credential_revoked":
			revoked++
		default:
			t.Fatalf("unexpected node result: %+v", r)
		}
	}
	if succeeded != 1 || revoked != 1 {
		t.Fatalf("expected 1 succeeded + 1 revoked, got %+v", final.Results)
	}
	_ = auth
}
