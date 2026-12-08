package master_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/agent"
	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestStoreOneTimeTokenAndPersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	tok, err := store.CreateToken(false, time.Minute)
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
	ok, err := store.ValidateAndConsumeToken(tok)
	if err != nil || !ok {
		t.Fatalf("expected first token validation to succeed, ok=%v err=%v", ok, err)
	}
	ok, err = store.ValidateAndConsumeToken(tok)
	if err != nil || ok {
		t.Fatalf("expected one-time token reuse to fail, ok=%v err=%v", ok, err)
	}

	// Reload from disk to confirm persistence.
	reloaded, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("reload FileStore: %v", err)
	}
	if ok, _ := reloaded.ValidateAndConsumeToken(tok); ok {
		t.Fatalf("consumed token must remain invalid after reload")
	}
}

func TestEndToEndEnrollHeartbeatAndReconnect(t *testing.T) {
	masterDir := t.TempDir()
	agentDir := t.TempDir()
	var logBuf syncLogBuffer
	testLog := log.New(&logBuf, "", log.LstdFlags)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("captured logs:\n%s", logBuf.String())
		}
	})

	store, err := master.NewFileStore(masterDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	token, err := store.EnsureInitialToken("bp_test_token", false)
	if err != nil {
		t.Fatalf("EnsureInitialToken: %v", err)
	}

	hub := master.NewHub(store, testLog)
	srv := master.NewServer(master.Config{
		HeartbeatInterval: 100 * time.Millisecond,
		HeartbeatTimeout:  400 * time.Millisecond,
	}, store, hub, testLog)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer hub.CloseAll()

	// Start agent with enrollment token.
	client1, err := agent.NewClient(agent.Config{
		MasterURL:         ts.URL,
		EnrollToken:       token,
		StateDir:          agentDir,
		HeartbeatInterval: 60 * time.Millisecond,
		Logger:            testLog,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() {
		err := client1.Run(ctx1)
		if err != nil && ctx1.Err() == nil {
			t.Logf("client1 exited unexpectedly: %v", err)
		}
		done1 <- err
	}()

	// Wait until node appears online via REST API.
	nodeID := waitForNodeStatus(t, ts.URL, graph.StatusOnline, 3*time.Second)

	// Verify /api/v1/topology returns valid graph containing this node.
	resp, err := http.Get(ts.URL + "/api/v1/topology")
	if err != nil {
		t.Fatalf("GET /api/v1/topology: %v", err)
	}
	var topo graph.TopologyGraph
	if err := json.NewDecoder(resp.Body).Decode(&topo); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	resp.Body.Close()
	if err := topo.Validate(); err != nil {
		t.Fatalf("topology invalid: %v", err)
	}
	if len(topo.Nodes) != 1 || topo.Nodes[0].ID != nodeID {
		t.Fatalf("unexpected topology nodes: %+v", topo.Nodes)
	}

	// Verify /api/v1/nodes/{id}/topology receives the node's hardware subgraph.
	waitForNodeTopology(t, ts.URL, nodeID, 3*time.Second)

	// Save custom layout override and verify it is returned on subsequent GET.
	req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/nodes/"+nodeID+"/topology/layout",
		strings.NewReader(`{"`+nodeID+`:cpu:0":{"x":120,"y":80,"label":"Socket-0"}}`))
	if err != nil {
		t.Fatalf("NewRequest layout: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	putResp, err := http.DefaultClient.Do(req)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT layout failed: status=%v err=%v", putResp, err)
	}
	putResp.Body.Close()

	getTopoResp, err := http.Get(ts.URL + "/api/v1/nodes/" + nodeID + "/topology")
	if err != nil {
		t.Fatalf("GET node topology after layout: %v", err)
	}
	var withLayout struct {
		Layout map[string]master.NodeLayoutOverride `json:"layout"`
	}
	_ = json.NewDecoder(getTopoResp.Body).Decode(&withLayout)
	getTopoResp.Body.Close()
	if ov, ok := withLayout.Layout[nodeID+":cpu:0"]; !ok || ov.Label != "Socket-0" || ov.X != 120 {
		t.Fatalf("expected persisted layout override, got %+v", withLayout.Layout)
	}

	// Disconnect agent and ensure Master transitions node to offline.
	cancel1()
	<-done1
	waitForNodeStatus(t, ts.URL, graph.StatusOffline, 3*time.Second)

	// Reconnect WITHOUT token using persisted agent credentials.
	client2, err := agent.NewClient(agent.Config{
		MasterURL:         ts.URL,
		StateDir:          agentDir,
		HeartbeatInterval: 60 * time.Millisecond,
		Logger:            testLog,
	})
	if err != nil {
		t.Fatalf("NewClient reconnect: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go func() { _ = client2.Run(ctx2) }()

	reconnectedID := waitForNodeStatus(t, ts.URL, graph.StatusOnline, 3*time.Second)
	if reconnectedID != nodeID {
		t.Fatalf("expected same node ID on reconnect: got %s want %s", reconnectedID, nodeID)
	}
}

func TestClusterSummaryAggregation(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := master.NewHub(store, log.Default())
	srv := master.NewServer(master.Config{}, store, hub, log.Default())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	saveNode := func(id, host, cpu string, cores int, cpuPct float64, memTot, memUsed, stTot, stUsed uint64, rx, tx float64, sockets, gpus int, gpuModel string) {
		if err := store.SaveNode(&master.NodeRecord{
			ID:     id,
			Status: graph.StatusOnline,
			Host: protocol.HostSummary{
				Hostname:      host,
				CPUModel:      cpu,
				CPUCores:      cores,
				MemTotalBytes: memTot,
				MemUsedBytes:  memUsed,
			},
			LastHeartbeat: protocol.HeartbeatPayload{
				NodeID:            id,
				CPUUsagePct:       cpuPct,
				MemUsedBytes:      memUsed,
				StorageTotalBytes: stTot,
				StorageUsedBytes:  stUsed,
				NetRxBps:          rx,
				NetTxBps:          tx,
			},
		}); err != nil {
			t.Fatalf("SaveNode: %v", err)
		}
		var nodes []graph.Node
		for i := 0; i < sockets; i++ {
			nodes = append(nodes, graph.Node{ID: id + ":cpu:" + string(rune('0'+i)), Kind: graph.KindCPUSocket, Name: "CPU"})
		}
		for i := 0; i < gpus; i++ {
			nodes = append(nodes, graph.Node{
				ID:       id + ":gpu:" + string(rune('0'+i)),
				Kind:     graph.KindGPU,
				Name:     gpuModel,
				Metadata: map[string]any{"vendor": "nvidia"},
			})
		}
		if err := store.SaveTopologyReport(id, protocol.NodeTopologyReport{
			NodeID: id,
			Graph:  graph.TopologyGraph{Nodes: nodes},
		}); err != nil {
			t.Fatalf("SaveTopologyReport: %v", err)
		}
	}

	saveNode("n1", "h1", "Xeon 8259CL", 100, 10, 1000, 200, 2000, 500, 1000, 500, 2, 8, "Tesla V100")
	saveNode("n2", "h2", "Kunpeng 920", 100, 30, 1000, 400, 2000, 1500, 2000, 1000, 4, 5, "MetaX C500")

	resp, err := http.Get(ts.URL + "/api/v1/cluster/summary")
	if err != nil {
		t.Fatalf("GET /api/v1/cluster/summary: %v", err)
	}
	defer resp.Body.Close()

	var got master.ClusterSummary
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	if got.NodesTotal != 2 || got.NodesOnline != 2 || got.CPUCoresTotal != 200 {
		t.Fatalf("unexpected counts: %+v", got)
	}
	if got.CPUUsagePct != 20.0 {
		t.Fatalf("expected weighted CPUUsagePct 20.0, got %v", got.CPUUsagePct)
	}
	if got.StorageTotalBytes != 4000 || got.StorageUsedBytes != 2000 {
		t.Fatalf("unexpected storage: %+v", got)
	}
	if got.NetRxBps != 3000 || got.NetTxBps != 1500 {
		t.Fatalf("unexpected net throughput: rx=%v tx=%v", got.NetRxBps, got.NetTxBps)
	}
	if len(got.CPUModels) != 2 || got.CPUModels[0].Model != "Kunpeng 920" || got.CPUModels[0].Count != 4 {
		t.Fatalf("expected Kunpeng 920 sorted first with 4 sockets, got %+v", got.CPUModels)
	}
	if len(got.GPUModels) != 2 || got.GPUModels[0].Model != "Tesla V100" || got.GPUModels[0].Count != 8 {
		t.Fatalf("expected Tesla V100 sorted first with 8 cards, got %+v", got.GPUModels)
	}
}

func TestNodeStatusHistoryRecording(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:       "n1",
		Status:   graph.StatusOnline,
		LastSeen: time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	if err := store.UpdateHeartbeat("n1", protocol.HeartbeatPayload{NodeID: "n1", LatencyMs: 0.45}); err != nil {
		t.Fatalf("UpdateHeartbeat: %v", err)
	}
	rec, ok := store.GetNode("n1")
	if !ok || len(rec.StatusHistory) != 1 || !rec.StatusHistory[0].Up {
		t.Fatalf("expected 1 online bucket, got %+v", rec)
	}

	if err := store.SetNodeStatus("n1", graph.StatusOffline); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}
	rec2, _ := store.GetNode("n1")
	if len(rec2.StatusHistory) != 1 || rec2.StatusHistory[0].Up {
		t.Fatalf("expected offline transition to flip current minute bucket to false, got %+v", rec2.StatusHistory)
	}
	if err := store.UpdateHeartbeat("n1", protocol.HeartbeatPayload{NodeID: "n1"}); err != nil {
		t.Fatalf("UpdateHeartbeat recovery: %v", err)
	}
	rec3, _ := store.GetNode("n1")
	if len(rec3.StatusHistory) != 1 || !rec3.StatusHistory[0].Up {
		t.Fatalf("expected immediate reconnect heartbeat to recover current minute bucket, got %+v", rec3.StatusHistory)
	}

	if err := store.SaveTopologyReport("n1", protocol.NodeTopologyReport{
		NodeID:      "n1",
		CollectedAt: 1700000000,
		Sensors:     []protocol.SensorReading{{Name: "coretemp: Package id 0", Kind: "temp", Value: 48.5, Unit: "C"}},
		GPUMetrics:  []protocol.GPUDynamicMetric{{Index: 0, Name: "Tesla V100", TempC: 61}},
	}); err != nil {
		t.Fatalf("SaveTopologyReport: %v", err)
	}
	sh := store.GetSensorHistory("n1")
	if len(sh) != 1 || len(sh[0].Temps) != 2 {
		t.Fatalf("expected 2 temperature points in sensor history, got %+v", sh)
	}

	// Add a second sample > 15 min later and verify 24h merged history preserves 2-min bucketed earlier sample
	if err := store.SaveTopologyReport("n1", protocol.NodeTopologyReport{
		NodeID:      "n1",
		CollectedAt: 1700001200,
		Sensors:     []protocol.SensorReading{{Name: "coretemp: Package id 0", Kind: "temp", Value: 50.0, Unit: "C"}},
	}); err != nil {
		t.Fatalf("SaveTopologyReport #2: %v", err)
	}
	sh24 := store.GetSensorHistory24h("n1")
	if len(sh24) != 2 {
		t.Fatalf("expected 2 points in 24h sensor history, got %d", len(sh24))
	}

	// Verify 24h node resource/disk/net metrics history is rolled up and queryable via sinceTS
	tBase := time.Now().Unix() + 10
	if err := store.UpdateHeartbeat("n1", protocol.HeartbeatPayload{
		NodeID:        "n1",
		TimestampUnix: tBase,
		CPUUsagePct:   25.0,
		MemUsedBytes:  512 * 1024 * 1024,
		NetRxBps:      1000,
		DiskReadBps:   4096,
	}); err != nil {
		t.Fatalf("UpdateHeartbeat #1: %v", err)
	}
	if err := store.UpdateHeartbeat("n1", protocol.HeartbeatPayload{
		NodeID:        "n1",
		TimestampUnix: tBase + 5,
		CPUUsagePct:   35.0,
		MemUsedBytes:  512 * 1024 * 1024,
		NetRxBps:      3000,
		DiskReadBps:   8192,
	}); err != nil {
		t.Fatalf("UpdateHeartbeat #2: %v", err)
	}
	mhAll := store.GetNodeMetricsHistory("n1", 0)
	if len(mhAll) < 2 {
		t.Fatalf("expected >= 2 metric history points, got %d", len(mhAll))
	}
	mhInc := store.GetNodeMetricsHistory("n1", tBase)
	if len(mhInc) != 1 || mhInc[0].DiskReadBps != 8192 {
		t.Fatalf("expected 1 incremental point with DiskReadBps=8192, got %+v", mhInc)
	}
}

func TestMergeKernelLogEntriesAndPersistence(t *testing.T) {
	e1 := protocol.DmesgEntry{Level: "info", Time: "t1", Message: "boot step 1"}
	e2 := protocol.DmesgEntry{Level: "warn", Time: "t2", Message: "step 2"}
	e3 := protocol.DmesgEntry{Level: "err", Time: "t3", Message: "step 3"}
	e4 := protocol.DmesgEntry{Level: "info", Time: "t4", Message: "step 4"}

	// First batch: e1, e2, e3; second snapshot wraps e1 out and adds e4: e2, e3, e4
	merged := master.MergeKernelLogEntries(
		[]protocol.DmesgEntry{e1, e2, e3},
		[]protocol.DmesgEntry{e2, e3, e4},
	)
	if len(merged) != 4 || merged[0].Message != "boot step 1" || merged[3].Message != "step 4" {
		t.Fatalf("unexpected merged logs: %+v", merged)
	}

	dir := t.TempDir()
	store, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{ID: "n1", Secret: "sec", Status: graph.StatusOnline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	if _, err := store.MergeNodeKernelLogs("n1", []protocol.DmesgEntry{e1, e2, e3}); err != nil {
		t.Fatalf("MergeNodeKernelLogs #1: %v", err)
	}
	out, err := store.MergeNodeKernelLogs("n1", []protocol.DmesgEntry{e2, e3, e4})
	if err != nil {
		t.Fatalf("MergeNodeKernelLogs #2: %v", err)
	}
	if len(out) != 4 {
		t.Fatalf("expected 4 merged entries, got %d", len(out))
	}

	reloaded, err := master.NewFileStore(dir)
	if err != nil {
		t.Fatalf("reload FileStore: %v", err)
	}
	persisted := reloaded.GetNodeKernelLogs("n1")
	if len(persisted) != 4 || persisted[0].Message != "boot step 1" || persisted[3].Message != "step 4" {
		t.Fatalf("unexpected reloaded kernel logs: %+v", persisted)
	}

	// Single-line match with different timestamp must NOT be deduplicated as overlap.
	a := protocol.DmesgEntry{Level: "info", Time: "100.0", Message: "link up"}
	b := protocol.DmesgEntry{Level: "info", Time: "200.0", Message: "link up"}
	noOverlap := master.MergeKernelLogEntries([]protocol.DmesgEntry{a}, []protocol.DmesgEntry{b})
	if len(noOverlap) != 2 {
		t.Fatalf("expected 2 entries when timestamps differ, got %d", len(noOverlap))
	}

	// Verify incremental GET /api/v1/nodes/{id}/kernel-logs?since_idx=2 and /api/v1/health counts
	hub := master.NewHub(reloaded, log.Default())
	srv := master.NewServer(master.Config{}, reloaded, hub, log.Default())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	hResp, err := http.Get(ts.URL + "/api/v1/health")
	if err != nil {
		t.Fatalf("GET /api/v1/health: %v", err)
	}
	defer hResp.Body.Close()
	var health map[string]any
	if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if int(health["online_nodes"].(float64)) != 1 || int(health["total_nodes"].(float64)) != 1 {
		t.Fatalf("unexpected health counts: %+v", health)
	}

	kResp, err := http.Get(ts.URL + "/api/v1/nodes/n1/kernel-logs?since_idx=2")
	if err != nil {
		t.Fatalf("GET /api/v1/nodes/n1/kernel-logs?since_idx=2: %v", err)
	}
	defer kResp.Body.Close()
	var kBody struct {
		Entries     []protocol.DmesgEntry `json:"entries"`
		Total       int                   `json:"total"`
		Incremental bool                  `json:"incremental"`
	}
	if err := json.NewDecoder(kResp.Body).Decode(&kBody); err != nil {
		t.Fatalf("decode kernel logs: %v", err)
	}
	if !kBody.Incremental || kBody.Total != 4 || len(kBody.Entries) != 2 || kBody.Entries[0].Message != "step 3" {
		t.Fatalf("unexpected incremental kernel logs response: %+v", kBody)
	}
}

func TestBatchProbeBMCConcurrencyLimitAndOverLimit(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host:   protocol.HostSummary{Hostname: "h1", PrimaryIPs: []string{"10.0.0.5"}},
	}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServer(master.Config{}, store, hub, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 无在线代理时所有目标直接失败，用于验证超限拒绝与空列表拒绝。
	post := func(body string) *http.Response {
		resp, err := http.Post(ts.URL+"/api/v1/bmc/probe-batch", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST probe-batch: %v", err)
		}
		return resp
	}

	// IP 超限（65 个）必须返回 400。
	ips := make([]string, 0, 65)
	for i := range 65 {
		ips = append(ips, fmt.Sprintf("10.9.%d.%d", i/256, i%256))
	}
	overBody, _ := json.Marshal(map[string]any{"ips": ips})
	overResp := post(string(overBody))
	defer overResp.Body.Close()
	if overResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for >64 IPs, got %d", overResp.StatusCode)
	}

	// 空/全空白 IP 列表也必须拒绝。
	emptyResp := post(`{"ips":["", "  "]}`)
	defer emptyResp.Body.Close()
	if emptyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty IP list, got %d", emptyResp.StatusCode)
	}

	// 20 个 IP 全部在线可代理：验证结果完整性与并发上限 ≤8。
	fake := &fakeExecutor{delay: 60 * time.Millisecond}
	srv2 := master.NewServerWithExecutor(master.Config{}, store, hub, fake, log.New(io.Discard, "", 0))
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()

	batchIPs := make([]string, 0, 20)
	for i := range 20 {
		batchIPs = append(batchIPs, fmt.Sprintf("10.8.0.%d", i+1))
	}
	batchBody, _ := json.Marshal(map[string]any{"ips": batchIPs})
	bResp, err := http.Post(ts2.URL+"/api/v1/bmc/probe-batch", "application/json", strings.NewReader(string(batchBody)))
	if err != nil {
		t.Fatalf("POST probe-batch #2: %v", err)
	}
	defer bResp.Body.Close()
	if bResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", bResp.StatusCode)
	}
	var batch protocol.BmcBatchProbeResponse
	if err := json.NewDecoder(bResp.Body).Decode(&batch); err != nil {
		t.Fatalf("decode batch response: %v", err)
	}
	if len(batch.Results) != len(batchIPs) {
		t.Fatalf("expected %d results, got %d", len(batchIPs), len(batch.Results))
	}
	for i, item := range batch.Results {
		if item.IP != batchIPs[i] {
			t.Fatalf("result %d IP mismatch: got %s want %s", i, item.IP, batchIPs[i])
		}
		if item.ElapsedMs <= 0 {
			t.Fatalf("item %d missing elapsed_ms: %+v", i, item)
		}
		// 以 .9 结尾的假目标返回 401，应被分类为 auth；其余成功。
		if strings.HasSuffix(item.IP, ".9") {
			if item.OK || item.ErrorKind != protocol.BmcErrorAuth {
				t.Fatalf("expected auth failure for %s, got %+v", item.IP, item)
			}
		} else if !item.OK || item.ErrorKind != "" {
			t.Fatalf("unexpected item %+v", item)
		}
	}
	fake.mu.Lock()
	maxConc := fake.maxConc
	callCount := fake.calls
	fake.mu.Unlock()
	if maxConc > 8 || maxConc < 2 {
		t.Fatalf("expected concurrency within (1, 8], got max %d", maxConc)
	}
	if callCount != 20 {
		t.Fatalf("expected 20 executor calls, got %d", callCount)
	}
}

func TestClassifyBMCProbeError(t *testing.T) {
	cases := []struct {
		msg  string
		want protocol.BmcErrorKind
	}{
		{"等待节点执行指令超时: context deadline exceeded", protocol.BmcErrorTimeout},
		{"probe failed: context deadline exceeded", protocol.BmcErrorTimeout},
		{"dial tcp 10.0.0.9:443: i/o timeout", protocol.BmcErrorTimeout},
		{"redfish login failed: HTTP 401 Unauthorized", protocol.BmcErrorAuth},
		{"authentication failed for user root", protocol.BmcErrorAuth},
		{"dial tcp 10.0.0.9:443: connect: connection refused", protocol.BmcErrorUnreachable},
		{"no route to host", protocol.BmcErrorUnreachable},
		{"target unreachable", protocol.BmcErrorUnreachable},
		{"tls: failed to verify certificate: x509: certificate signed by unknown authority", protocol.BmcErrorTLS},
		{"unexpected EOF from redfish service", protocol.BmcErrorOther},
		{"", protocol.BmcErrorOther},
	}
	for _, c := range cases {
		if got := master.ClassifyBMCProbeError(c.msg); got != c.want {
			t.Errorf("classify(%q) = %q, want %q", c.msg, got, c.want)
		}
	}
}

func TestParseAgentDownloadFilename(t *testing.T) {
	cases := []struct {
		filename string
		osName   string
		arch     string
		wantSHA  bool
		ok       bool
	}{
		// 新命名：6 平台组合
		{"bp-agent-linux-amd64", "linux", "amd64", false, true},
		{"bp-agent-linux-arm64", "linux", "arm64", false, true},
		{"bp-agent-darwin-amd64", "darwin", "amd64", false, true},
		{"bp-agent-darwin-arm64", "darwin", "arm64", false, true},
		{"bp-agent-windows-amd64.exe", "windows", "amd64", false, true},
		{"bp-agent-windows-arm64.exe", "windows", "arm64", false, true},
		// .sha256 后缀
		{"bp-agent-linux-amd64.sha256", "linux", "amd64", true, true},
		{"bp-agent-darwin-arm64.sha256", "darwin", "arm64", true, true},
		{"bp-agent-windows-amd64.exe.sha256", "windows", "amd64", true, true},
		// 非法名拒绝
		{"bp-agent-linux-ppc64", "", "", false, false},
		{"bp-agent-freebsd-amd64", "", "", false, false},
		{"bp-agent-linux-amd64.exe", "", "", false, false},
		{"bp-agent-darwin-amd64.exe", "", "", false, false},
		{"bp-agent-linux-riscv64", "", "", false, false},
		{"bp-agent-windows-riscv64.exe", "", "", false, false},
		{"bp-agent.exe", "", "", false, false},
		{"bp-agent", "", "", false, false},
		{"evil-agent-linux-amd64", "", "", false, false},
		{"bp-agent-linux-amd64.sha256.exe", "", "", false, false},
	}
	for _, c := range cases {
		gotOS, gotArch, gotSHA, gotOK := master.ParseAgentDownloadFilename(c.filename)
		if gotOK != c.ok || gotOS != c.osName || gotArch != c.arch || gotSHA != c.wantSHA {
			t.Errorf("ParseAgentDownloadFilename(%q) = (%q, %q, %v, %v), want (%q, %q, %v, %v)",
				c.filename, gotOS, gotArch, gotSHA, gotOK, c.osName, c.arch, c.wantSHA, c.ok)
		}
	}
}

func TestDownloadAgentBinaryCrossPlatformNames(t *testing.T) {
	binDir := t.TempDir()
	winPayload := []byte("fake-windows-amd64-binary")
	winPath := filepath.Join(binDir, "bp-agent-windows-amd64.exe")
	if err := os.WriteFile(winPath, winPayload, 0o755); err != nil {
		t.Fatalf("write fake windows agent bin: %v", err)
	}

	store, _ := master.NewFileStore("")
	hub := master.NewHub(store, log.New(io.Discard, "", 0))
	srv := master.NewServer(master.Config{AgentBinDir: binDir}, store, hub, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 新命名直接命中
	bResp, err := http.Get(ts.URL + "/downloads/bp-agent-windows-amd64.exe")
	if err != nil {
		t.Fatalf("GET windows bin: %v", err)
	}
	defer bResp.Body.Close()
	gotBin, _ := io.ReadAll(bResp.Body)
	if bResp.StatusCode != http.StatusOK || !bytes.Equal(gotBin, winPayload) {
		t.Fatalf("windows bin download mismatch: status=%d body=%q", bResp.StatusCode, string(gotBin))
	}

	// 旧命名 bp-agent-linux-amd64 在仅托管 windows 二进制时应 404（不同平台不得误匹配）
	legacyResp, err := http.Get(ts.URL + "/downloads/bp-agent-linux-amd64")
	if err != nil {
		t.Fatalf("GET legacy linux bin: %v", err)
	}
	defer legacyResp.Body.Close()
	if legacyResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for legacy linux name when only windows bin exists, got %d", legacyResp.StatusCode)
	}
}

func TestInstallAgentScriptAndDownloads(t *testing.T) {
	binDir := t.TempDir()
	amdPayload := []byte("fake-elf-amd64-binary")
	amdPath := filepath.Join(binDir, "bp-agent-linux-amd64")
	if err := os.WriteFile(amdPath, amdPayload, 0o755); err != nil {
		t.Fatalf("write fake agent bin: %v", err)
	}
	wantSum := sha256.Sum256(amdPayload)

	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := master.NewHub(store, log.Default())
	srv := master.NewServer(master.Config{AgentBinDir: binDir}, store, hub, log.Default())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. /install-agent.sh returns shell script referencing Master origin and systemd setup
	sResp, err := http.Get(ts.URL + "/install-agent.sh")
	if err != nil {
		t.Fatalf("GET /install-agent.sh: %v", err)
	}
	defer sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d", sResp.StatusCode)
	}
	scriptBytes, _ := io.ReadAll(sResp.Body)
	script := string(scriptBytes)
	if !strings.HasPrefix(script, "#!/usr/bin/env bash") || !strings.Contains(script, "/downloads/bp-agent-linux-") || !strings.Contains(script, "bp-agent.service") {
		t.Fatalf("unexpected install script body: %q", script[:min(len(script), 200)])
	}

	// 2. /downloads/bp-agent-linux-amd64 serves binary
	bResp, err := http.Get(ts.URL + "/downloads/bp-agent-linux-amd64")
	if err != nil {
		t.Fatalf("GET binary: %v", err)
	}
	defer bResp.Body.Close()
	gotBin, _ := io.ReadAll(bResp.Body)
	if bResp.StatusCode != http.StatusOK || !bytes.Equal(gotBin, amdPayload) {
		t.Fatalf("binary download mismatch: status=%d body=%q", bResp.StatusCode, string(gotBin))
	}

	// 3. /downloads/bp-agent-linux-amd64.sha256 serves checksum matching binary
	shaResp, err := http.Get(ts.URL + "/downloads/bp-agent-linux-amd64.sha256")
	if err != nil {
		t.Fatalf("GET sha256: %v", err)
	}
	defer shaResp.Body.Close()
	gotSHA, _ := io.ReadAll(shaResp.Body)
	if !strings.HasPrefix(string(gotSHA), hex.EncodeToString(wantSum[:])) {
		t.Fatalf("unexpected sha256 response: %q", string(gotSHA))
	}

	// 4. Unsupported/missing binary returns 404 JSON error instead of SPA HTML
	badResp, err := http.Get(ts.URL + "/downloads/../../etc/passwd")
	if err != nil {
		t.Fatalf("GET bad path: %v", err)
	}
	defer badResp.Body.Close()
	if badResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid path, got %d", badResp.StatusCode)
	}
	missResp, err := http.Get(ts.URL + "/downloads/bp-agent-linux-arm64")
	if err != nil {
		t.Fatalf("GET missing arm64: %v", err)
	}
	defer missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing arm64 binary, got %d", missResp.StatusCode)
	}
}

func waitForNodeStatus(t *testing.T, baseURL string, want graph.NodeStatus, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/v1/nodes")
		if err == nil {
			var body struct {
				Nodes []master.NodeRecord `json:"nodes"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if len(body.Nodes) == 1 && body.Nodes[0].Status == want {
				if body.Nodes[0].Secret != "" {
					t.Fatalf("node secret must not be exposed in /api/v1/nodes")
				}
				return body.Nodes[0].ID
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for node status %q", want)
	return ""
}

func waitForNodeTopology(t *testing.T, baseURL, nodeID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/v1/nodes/" + nodeID + "/topology")
		if err == nil {
			var rep protocol.NodeTopologyReport
			_ = json.NewDecoder(resp.Body).Decode(&rep)
			resp.Body.Close()
			if len(rep.Graph.Nodes) >= 2 && rep.TopologyHash != "" {
				if err := rep.Graph.Validate(); err != nil {
					t.Fatalf("reported node topology invalid: %v", err)
				}
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for node %s topology report", nodeID)
}

func TestTopologyNon24CIDRAndProxySelection(t *testing.T) {
	store, err := master.NewFileStore("")
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	hub := master.NewHub(store, log.Default())
	srv := master.NewServer(master.Config{}, store, hub, log.Default())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	_ = store.SaveNode(&master.NodeRecord{
		ID:     "n1",
		Status: graph.StatusOnline,
		Host: protocol.HostSummary{
			Hostname:     "h1",
			PrimaryIPs:   []string{"10.20.0.5"},
			PrimaryCIDRs: []string{"10.20.0.5/22"},
		},
	})
	_ = store.SaveNode(&master.NodeRecord{
		ID:     "n2",
		Status: graph.StatusOnline,
		Host: protocol.HostSummary{
			Hostname:     "h2",
			PrimaryIPs:   []string{"10.20.3.9"},
			PrimaryCIDRs: []string{"10.20.3.9/22"},
		},
	})

	resp, err := http.Get(ts.URL + "/api/v1/topology")
	if err != nil {
		t.Fatalf("GET /api/v1/topology: %v", err)
	}
	defer resp.Body.Close()

	var g graph.TopologyGraph
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	foundHub := false
	for _, n := range g.Nodes {
		if n.Kind == graph.KindVirtualHub && n.Name == "10.20.0.0/22" {
			foundHub = true
		}
	}
	if !foundHub {
		t.Fatalf("expected shared /22 hub 10.20.0.0/22 across 10.20.0.5 and 10.20.3.9, got nodes: %+v", g.Nodes)
	}
}

// fakeExecutor 实现 master.CommandExecutor，用于在不拉起真实 Agent 会话的情况下
// 验证批量探测的并发上限、失败分类与缓存回写行为。
type fakeExecutor struct {
	mu       sync.Mutex
	delay    time.Duration
	calls    int
	inFlight int
	maxConc  int
}

func (f *fakeExecutor) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	f.mu.Lock()
	f.calls++
	f.inFlight++
	if f.inFlight > f.maxConc {
		f.maxConc = f.inFlight
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	targetIP, _ := req.Params["target_ip"].(string)
	if strings.HasSuffix(targetIP, ".9") {
		return &protocol.CommandResponse{OK: false, Error: "HTTP 401 Unauthorized"}, nil
	}
	return &protocol.CommandResponse{OK: true, Data: map[string]any{"redfish": map[string]any{"model": "fake"}}}, nil
}

func (f *fakeExecutor) HasSession(nodeID string) bool { return true }

func (f *fakeExecutor) ActiveCount() int { return 1 }
