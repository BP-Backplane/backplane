package master_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/agent"
	"git.itouc.cn/Backplane/backplane/internal/master"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

func TestNodeFilesStreamingUploadDownloadAndFSCommands(t *testing.T) {
	masterDir := t.TempDir()
	agentDir := t.TempDir()
	workDir := t.TempDir()

	store, err := master.NewFileStore(masterDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	token, err := store.EnsureInitialToken("bp_files_test", false)
	if err != nil {
		t.Fatalf("EnsureInitialToken: %v", err)
	}

	events := master.NewEventBroadcaster()
	hub := master.NewHub(store, log.New(io.Discard, "", 0), events)
	srv := master.NewServer(master.Config{
		DataDir:           masterDir,
		HeartbeatInterval: 2 * time.Second,
		HeartbeatTimeout:  10 * time.Second,
	}, store, hub, log.New(io.Discard, "", 0), events)
	ts := httptest.NewServer(srv.Handler())

	ctx, cancel := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		hub.CloseAll()
		ts.Close()
		<-agentDone
		_ = srv.Close()
		_ = store.Close()
	})

	c, err := agent.NewClient(agent.Config{
		MasterURL:         ts.URL,
		EnrollToken:       token,
		StateDir:          agentDir,
		AgentVersion:      "0.1.0-test",
		HeartbeatInterval: 200 * time.Millisecond,
		Logger:            log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("agent.NewClient: %v", err)
	}
	go func() {
		defer close(agentDone)
		_ = c.Run(ctx)
	}()

	nodeID := waitForNodeStatus(t, ts.URL, graph.StatusOnline, 8*time.Second)

	// 1. Streaming raw upload (multi-chunk > 600 KiB) directly over Yamux -> Agent host fs.
	uploadPayload := bytes.Repeat([]byte("BACKPLANE-E2E-UPLOAD-"), 32000)
	destPath := filepath.Join(workDir, "nested", "artifact.bin")
	uURL := ts.URL + "/api/v1/nodes/" + nodeID + "/files/upload?target_type=host&path=" + url.QueryEscape(destPath)
	upResp, err := http.Post(uURL, "application/octet-stream", bytes.NewReader(uploadPayload))
	if err != nil {
		t.Fatalf("POST upload: %v", err)
	}
	defer func() { _ = upResp.Body.Close() }()
	if upResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(upResp.Body)
		t.Fatalf("upload status=%d body=%s", upResp.StatusCode, string(b))
	}

	gotDisk, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("ReadFile uploaded: %v", err)
	}
	if !bytes.Equal(gotDisk, uploadPayload) {
		t.Fatalf("uploaded file mismatch: disk=%d want=%d", len(gotDisk), len(uploadPayload))
	}

	// 2. Streaming download back over HTTP -> Yamux -> Agent.
	dlURL := ts.URL + "/api/v1/nodes/" + nodeID + "/files/download?target_type=host&path=" + url.QueryEscape(destPath)
	dlResp, err := http.Get(dlURL)
	if err != nil {
		t.Fatalf("GET download: %v", err)
	}
	defer func() { _ = dlResp.Body.Close() }()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download status=%d", dlResp.StatusCode)
	}
	gotDL, err := io.ReadAll(dlResp.Body)
	if err != nil {
		t.Fatalf("read download body: %v", err)
	}
	if !bytes.Equal(gotDL, uploadPayload) {
		t.Fatalf("downloaded payload mismatch: got=%d want=%d", len(gotDL), len(uploadPayload))
	}

	// 3. Exec targets list command.
	cmdBody, _ := json.Marshal(map[string]any{"action": "exec_targets_list"})
	cmdResp, err := http.Post(ts.URL+"/api/v1/nodes/"+nodeID+"/command", "application/json", bytes.NewReader(cmdBody))
	if err != nil {
		t.Fatalf("POST exec_targets_list: %v", err)
	}
	defer func() { _ = cmdResp.Body.Close() }()
	var parsedCmd struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.NewDecoder(cmdResp.Body).Decode(&parsedCmd); err != nil || !parsedCmd.OK {
		t.Fatalf("exec_targets_list failed: %+v err=%v", parsedCmd, err)
	}
}
