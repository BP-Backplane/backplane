package master_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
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
