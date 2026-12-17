package master_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"mime/multipart"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

// startFilesE2E 启动 Master + 真实 Agent，返回测试服务器与已上线节点 ID。
func startFilesE2E(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	masterDir := t.TempDir()
	agentDir := t.TempDir()

	store, err := master.NewFileStore(masterDir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	token, err := store.EnsureInitialToken("bp_files_e2e", false)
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
	return ts, nodeID
}

func uploadToNode(t *testing.T, ts *httptest.Server, nodeID, query, contentType string, body []byte) *http.Response {
	t.Helper()
	uURL := ts.URL + "/api/v1/nodes/" + nodeID + "/files/upload?" + query
	req, err := http.NewRequest(http.MethodPost, uURL, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST upload: %v", err)
	}
	return resp
}

func readBodyAndClose(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestNodeFilesMultipartChunkedEmptyUploads 覆盖 P1-04：raw / multipart / chunked / 空文件
// 上传全部成功且内容精确。
func TestNodeFilesMultipartChunkedEmptyUploads(t *testing.T) {
	ts, nodeID := startFilesE2E(t)
	workDir := t.TempDir()

	// 1. multipart：file part + 额外字段 part，整体 ContentLength 含边界与字段。
	var mpBody bytes.Buffer
	mw := multipart.NewWriter(&mpBody)
	filePart, err := mw.CreateFormFile("file", "mp-artifact.bin")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	mpPayload := bytes.Repeat([]byte("MULTIPART-"), 5000)
	if _, err := filePart.Write(mpPayload); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.WriteField("note", "extra-field-with-longer-content"); err != nil {
		t.Fatalf("WriteField: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	mpDest := filepath.Join(workDir, "mp-artifact.bin")
	mpCT := "multipart/form-data; boundary=" + string(mw.Boundary())
	mpResp := uploadToNode(t, ts, nodeID, "target_type=host&path="+url.QueryEscape(mpDest), mpCT, mpBody.Bytes())
	if mpResp.StatusCode != http.StatusOK {
		t.Fatalf("multipart upload status=%d body=%s", mpResp.StatusCode, readBodyAndClose(t, mpResp))
	}
	_ = mpResp.Body.Close()
	gotMP, err := os.ReadFile(mpDest)
	if err != nil || !bytes.Equal(gotMP, mpPayload) {
		t.Fatalf("multipart content mismatch: got %d bytes err=%v", len(gotMP), err)
	}

	// 2. chunked：ContentLength 未知（LimitReader 包装），依赖显式结束哨兵。
	chunkDest := filepath.Join(workDir, "chunked.bin")
	chunkPayload := bytes.Repeat([]byte("CHUNKED-"), 9000)
	chunkResp := uploadToNode(t, ts, nodeID, "target_type=host&path="+url.QueryEscape(chunkDest), "application/octet-stream", chunkPayload)
	// http.NewRequest 对 bytes.Reader 会带 ContentLength；再构造一个真正 chunked 的请求。
	chunkURL := ts.URL + "/api/v1/nodes/" + nodeID + "/files/upload?target_type=host&path=" + url.QueryEscape(chunkDest)
	chunkReq, err := http.NewRequest(http.MethodPost, chunkURL, io.LimitReader(bytes.NewReader(chunkPayload), int64(len(chunkPayload))))
	if err != nil {
		t.Fatalf("chunked NewRequest: %v", err)
	}
	chunkReq.Header.Set("Content-Type", "application/octet-stream")
	chunkReq.ContentLength = -1
	chunkReq.TransferEncoding = []string{"chunked"}
	chunkResp2, err := http.DefaultClient.Do(chunkReq)
	if err != nil {
		t.Fatalf("chunked POST: %v", err)
	}
	if chunkResp2.StatusCode != http.StatusOK {
		t.Fatalf("chunked upload status=%d body=%s", chunkResp2.StatusCode, readBodyAndClose(t, chunkResp2))
	}
	_ = chunkResp2.Body.Close()
	_ = chunkResp.Body.Close()
	gotChunk, err := os.ReadFile(chunkDest)
	if err != nil || !bytes.Equal(gotChunk, chunkPayload) {
		t.Fatalf("chunked content mismatch: got %d bytes err=%v", len(gotChunk), err)
	}

	// 3. 空文件（raw，ContentLength=0）。
	emptyDest := filepath.Join(workDir, "empty.bin")
	emptyResp := uploadToNode(t, ts, nodeID, "target_type=host&path="+url.QueryEscape(emptyDest), "application/octet-stream", nil)
	if emptyResp.StatusCode != http.StatusOK {
		t.Fatalf("empty upload status=%d body=%s", emptyResp.StatusCode, readBodyAndClose(t, emptyResp))
	}
	_ = emptyResp.Body.Close()
	gotEmpty, err := os.ReadFile(emptyDest)
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("empty file mismatch: got %d bytes err=%v", len(gotEmpty), err)
	}

	// 4. 空文件（multipart）。
	var mpEmpty bytes.Buffer
	mw2 := multipart.NewWriter(&mpEmpty)
	if _, err := mw2.CreateFormFile("file", "empty2.bin"); err != nil {
		t.Fatalf("CreateFormFile empty: %v", err)
	}
	if err := mw2.Close(); err != nil {
		t.Fatalf("multipart empty close: %v", err)
	}
	empty2Dest := filepath.Join(workDir, "empty2.bin")
	mp2CT := "multipart/form-data; boundary=" + string(mw2.Boundary())
	empty2Resp := uploadToNode(t, ts, nodeID, "target_type=host&path="+url.QueryEscape(empty2Dest), mp2CT, mpEmpty.Bytes())
	if empty2Resp.StatusCode != http.StatusOK {
		t.Fatalf("empty multipart upload status=%d body=%s", empty2Resp.StatusCode, readBodyAndClose(t, empty2Resp))
	}
	_ = empty2Resp.Body.Close()
	gotEmpty2, err := os.ReadFile(empty2Dest)
	if err != nil || len(gotEmpty2) != 0 {
		t.Fatalf("empty multipart file mismatch: got %d bytes err=%v", len(gotEmpty2), err)
	}
}

// TestNodeFilesInterruptedUploadsPreserveOriginal 覆盖 P1-03/04 中断场景：
// multipart 与 raw 已知大小上传中途断连，已有文件保持原样且无残留临时文件。
func TestNodeFilesInterruptedUploadsPreserveOriginal(t *testing.T) {
	ts, nodeID := startFilesE2E(t)
	workDir := t.TempDir()

	original := bytes.Repeat([]byte("PRESERVE-ME-"), 3000)

	// multipart 中断：声明完整 multipart 体，只发送前半段后断开 TCP。
	var mpBody bytes.Buffer
	mw := multipart.NewWriter(&mpBody)
	fp, err := mw.CreateFormFile("file", "interrupted.bin")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	big := bytes.Repeat([]byte("JUNK"), 200000)
	if _, err := fp.Write(big); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}
	full := mpBody.Bytes()
	half := full[:len(full)/2]

	dest := filepath.Join(workDir, "interrupted.bin")
	if err := os.WriteFile(dest, original, 0o644); err != nil {
		t.Fatalf("write original: %v", err)
	}

	// 原始 TCP：写请求头 + 半截 multipart 体，然后直接断开。
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse ts url: %v", err)
	}
	mpCT := "multipart/form-data; boundary=" + string(mw.Boundary())
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	reqHead := fmt.Sprintf(
		"POST /api/v1/nodes/%s/files/upload?target_type=host&path=%s HTTP/1.1\r\nHost: %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n",
		nodeID, url.QueryEscape(dest), u.Host, mpCT, len(full),
	)
	if _, err := conn.Write([]byte(reqHead)); err != nil {
		t.Fatalf("write head: %v", err)
	}
	if _, err := conn.Write(half); err != nil {
		t.Fatalf("write half body: %v", err)
	}
	_ = conn.Close()

	// 给 Agent 一点时间处理断流（读错误 -> 保留原文件）。
	deadline := time.Now().Add(5 * time.Second)
	var got []byte
	for time.Now().Before(deadline) {
		got, _ = os.ReadFile(dest)
		if len(got) == len(original) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("original clobbered by interrupted multipart upload: got %d bytes", len(got))
	}
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}

	// raw 已知大小中断：声明 1MB，只写 100KB 后断开。
	rawDest := filepath.Join(workDir, "raw-interrupted.bin")
	if err := os.WriteFile(rawDest, original, 0o644); err != nil {
		t.Fatalf("write raw original: %v", err)
	}
	conn2, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial2: %v", err)
	}
	rawHead := fmt.Sprintf(
		"POST /api/v1/nodes/%s/files/upload?target_type=host&path=%s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/octet-stream\r\nContent-Length: 1048576\r\nConnection: close\r\n\r\n",
		nodeID, url.QueryEscape(rawDest), u.Host,
	)
	if _, err := conn2.Write([]byte(rawHead)); err != nil {
		t.Fatalf("write raw head: %v", err)
	}
	if _, err := conn2.Write(bytes.Repeat([]byte("R"), 102400)); err != nil {
		t.Fatalf("write raw body: %v", err)
	}
	_ = conn2.Close()

	deadline = time.Now().Add(5 * time.Second)
	got = nil
	for time.Now().Before(deadline) {
		got, _ = os.ReadFile(rawDest)
		if len(got) == len(original) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("original clobbered by interrupted raw upload: got %d bytes", len(got))
	}
}
