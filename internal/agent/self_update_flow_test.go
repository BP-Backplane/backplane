package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestIntParam(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]any
		key    string
		want   int
	}{
		{name: "nil params", params: nil, key: "k", want: 0},
		{name: "missing key", params: map[string]any{"other": 1.0}, key: "k", want: 0},
		{name: "float64", params: map[string]any{"k": 12.0}, key: "k", want: 12},
		{name: "int", params: map[string]any{"k": 3}, key: "k", want: 3},
		{name: "int64", params: map[string]any{"k": int64(45)}, key: "k", want: 45},
		{name: "wrong type", params: map[string]any{"k": "12"}, key: "k", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := intParam(tc.params, tc.key); got != tc.want {
				t.Errorf("intParam = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestHandleConfigUpdate(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		cctx    *CommandContext
		params  map[string]any
		wantErr string
	}{
		{name: "nil context", cctx: nil, wantErr: "内部客户端上下文不可用"},
		{name: "nil client", cctx: &CommandContext{}, wantErr: "内部客户端上下文不可用"},
		{name: "no intervals", cctx: &CommandContext{Client: client}, params: map[string]any{}, wantErr: "未提供有效"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := handleConfigUpdate(context.Background(), protocol.CommandRequest{Action: protocol.ActionConfigUpdate, Params: tc.params}, tc.cctx)
			if tc.wantErr != "" {
				if resp.OK || !strings.Contains(resp.Error, tc.wantErr) {
					t.Fatalf("resp = %+v, want error containing %q", resp, tc.wantErr)
				}
				return
			}
		})
	}

	// Valid update: heartbeat and topology intervals applied via UpdateIntervals.
	client.topoIntervalSec.Store(30)
	resp := handleConfigUpdate(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionConfigUpdate,
		Params: map[string]any{"heartbeat_interval_sec": 9.0, "topology_interval_sec": 60.0},
	}, &CommandContext{Client: client})
	if !resp.OK || !strings.Contains(resp.Output, "已更新运行周期") {
		t.Fatalf("resp = %+v, want ok", resp)
	}
	if got := client.hbIntervalSec.Load(); got != 9 {
		t.Errorf("hbIntervalSec = %d, want 9", got)
	}
	if got := client.topoIntervalSec.Load(); got != 60 {
		t.Errorf("topoIntervalSec = %d, want 60", got)
	}
	<-client.hbReloadCh
	<-client.topoReloadCh
}

// selfUpdateTestServer serves an "agent binary" plus optional checksum helpers.
func selfUpdateTestServer(t *testing.T, body string, shaBody string, shaStatus int) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	defaultSHA := hex.EncodeToString(sum[:])
	mux := http.NewServeMux()
	mux.HandleFunc("/bin", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/bin.sha256", func(w http.ResponseWriter, _ *http.Request) {
		content := defaultSHA
		if shaBody != "" {
			content = shaBody
		}
		if shaStatus != 0 {
			w.WriteHeader(shaStatus)
		}
		_, _ = fmt.Fprint(w, content)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestHandleAgentSelfUpdateFullFlows(t *testing.T) {
	origStage := stageAgentUpdateFn
	t.Cleanup(func() { stageAgentUpdateFn = origStage })

	binary := "fake-agent-binary-v2"
	server := selfUpdateTestServer(t, binary, "", 0)
	wantSHA := func() string {
		s := sha256.Sum256([]byte(binary))
		return hex.EncodeToString(s[:])
	}()

	t.Run("success via relative sha url", func(t *testing.T) {
		client, err := NewClient(Config{MasterURL: server.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		var stagedPath string
		var stagedClient *Client
		stageAgentUpdateFn = func(tmp string, c *Client) error {
			stagedPath = tmp
			stagedClient = c
			return nil
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{
				"download_url": "/bin",
				"sha256_url":   "/bin.sha256",
			},
		}, &CommandContext{Client: client})
		if !resp.OK {
			t.Fatalf("resp = %+v, want ok", resp)
		}
		if resp.Data["sha256"] != wantSHA {
			t.Errorf("data sha256 = %v, want %s", resp.Data["sha256"], wantSHA)
		}
		if stagedClient != client {
			t.Error("staging called with unexpected client")
		}
		got, err := os.ReadFile(stagedPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != binary {
			t.Errorf("staged content = %q, want %q", got, binary)
		}
		_ = os.Remove(stagedPath)
	})

	t.Run("staging failure removes temp file", func(t *testing.T) {
		client, err := NewClient(Config{MasterURL: server.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		stageAgentUpdateFn = func(tmp string, _ *Client) error {
			_ = os.Remove(tmp)
			return fmt.Errorf("替换可执行文件失败 (simulated)")
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{
				"download_url":    "/bin",
				"expected_sha256": wantSHA,
			},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "替换可执行文件失败") {
			t.Fatalf("resp = %+v, want staging error", resp)
		}
	})

	t.Run("checksum file http error", func(t *testing.T) {
		badServer := selfUpdateTestServer(t, binary, "", http.StatusNotFound)
		client, err := NewClient(Config{MasterURL: badServer.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{"download_url": "/bin", "sha256_url": "/bin.sha256"},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "下载 SHA-256 校验失败: HTTP 404") {
			t.Fatalf("resp = %+v, want sha http error", resp)
		}
	})

	t.Run("malformed checksum file content", func(t *testing.T) {
		badServer := selfUpdateTestServer(t, binary, "not-a-sha-value", http.StatusOK)
		client, err := NewClient(Config{MasterURL: badServer.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{"download_url": "/bin", "sha256_url": "/bin.sha256"},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "SHA-256 格式无效") {
			t.Fatalf("resp = %+v, want invalid sha format", resp)
		}
	})

	t.Run("checksum mismatch against fetched sha", func(t *testing.T) {
		badServer := selfUpdateTestServer(t, binary, strings.Repeat("ab", 32), http.StatusOK)
		client, err := NewClient(Config{MasterURL: badServer.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{"download_url": "/bin", "sha256_url": "/bin.sha256"},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "SHA-256 校验失败") {
			t.Fatalf("resp = %+v, want checksum mismatch", resp)
		}
	})

	t.Run("download http error", func(t *testing.T) {
		client, err := NewClient(Config{MasterURL: server.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{"download_url": "/missing", "expected_sha256": wantSHA},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "下载更新包失败: HTTP 404") {
			t.Fatalf("resp = %+v, want download http error", resp)
		}
	})

	t.Run("missing download url", func(t *testing.T) {
		client, err := NewClient(Config{MasterURL: server.URL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{
			Action: protocol.ActionAgentSelfUpdate,
			Params: map[string]any{},
		}, &CommandContext{Client: client})
		if resp.OK || !strings.Contains(resp.Error, "缺少下载地址") {
			t.Fatalf("resp = %+v, want missing download url", resp)
		}
	})

	t.Run("nil client context", func(t *testing.T) {
		resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{}, &CommandContext{})
		if resp.OK || !strings.Contains(resp.Error, "内部客户端上下文不可用") {
			t.Fatalf("resp = %+v, want missing client context", resp)
		}
	})
}

func TestDownloadAgentBinaryToTemp(t *testing.T) {
	body := "binary-bytes"
	sum := sha256.Sum256([]byte(body))
	wantSHA := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bin" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	t.Run("success", func(t *testing.T) {
		tmpPath, gotSHA, err := downloadAgentBinaryToTemp(context.Background(), server.Client(), server.URL+"/bin")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(tmpPath) }()
		if gotSHA != wantSHA {
			t.Errorf("sha = %s, want %s", gotSHA, wantSHA)
		}
		got, err := os.ReadFile(tmpPath)
		if err != nil || string(got) != body {
			t.Errorf("content = %q (err %v), want %q", got, err, body)
		}
	})

	t.Run("http error", func(t *testing.T) {
		_, _, err := downloadAgentBinaryToTemp(context.Background(), server.Client(), server.URL+"/notfound")
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("err = %v, want 404", err)
		}
	})

	t.Run("invalid url", func(t *testing.T) {
		_, _, err := downloadAgentBinaryToTemp(context.Background(), server.Client(), "ht tp://bad")
		if err == nil || !strings.Contains(err.Error(), "构造下载请求失败") {
			t.Fatalf("err = %v, want build request error", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := downloadAgentBinaryToTemp(ctx, server.Client(), server.URL+"/bin")
		if err == nil || !strings.Contains(err.Error(), "下载更新包失败") {
			t.Fatalf("err = %v, want download failure on cancelled ctx", err)
		}
	})
}
