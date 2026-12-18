package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// TestHandleAIServiceBenchmarkRejectsRelativeEndpointWithKey 验证 R4-A P0-03
// 防御纵深：携带 API Key 时端点必须是带主机名的绝对 http(s) 地址，
// 相对/畸形目标一律拒绝（密钥绝不发往无法归属的主机）。
func TestHandleAIServiceBenchmarkRejectsRelativeEndpointWithKey(t *testing.T) {
	for _, endpoint := range []string{"//attacker.example", "attacker.example", "", "ftp://host:21"} {
		req := protocol.CommandRequest{
			Action: "ai_service_benchmark",
			Params: map[string]any{"endpoint": endpoint, "model": "m", "api_key": "sk-test"},
		}
		resp := handleAIServiceBenchmark(context.Background(), req, nil)
		if resp.OK {
			t.Fatalf("endpoint %q with key should be rejected, got %+v", endpoint, resp)
		}
		if resp.Error == "" {
			t.Fatalf("endpoint %q rejection should carry error", endpoint)
		}
	}
	// 对照：无 API Key 时相对端点沿用 runAIBenchmark 自身语义（此处显式给模型，
	// 直达传输层报错），不被 P0-03 校验拦截。
	req := protocol.CommandRequest{
		Action: "ai_service_benchmark",
		Params: map[string]any{"endpoint": "//attacker.example", "model": "m"},
	}
	resp := handleAIServiceBenchmark(context.Background(), req, nil)
	if resp.OK {
		t.Fatalf("relative endpoint without key should fail at transport, got %+v", resp)
	}
}

// TestHandleAIServiceBenchmarkSendsKeyToEndpoint 验证携带 API Key 的测速请求
// 把 Authorization: Bearer <key> 发往指定端点（Master 侧已把端点绑定到存储 URL）。
func TestHandleAIServiceBenchmarkSendsKeyToEndpoint(t *testing.T) {
	var gotAuth, gotModel string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/chat/completions":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotModel = body.Model
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	req := protocol.CommandRequest{
		Action: "ai_service_benchmark",
		Params: map[string]any{"endpoint": ts.URL, "model": "qwen-test", "api_key": "sk-test"},
	}
	resp := handleAIServiceBenchmark(context.Background(), req, nil)
	if !resp.OK {
		t.Fatalf("benchmark failed: %+v", resp)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("expected Authorization Bearer sk-test, got %q", gotAuth)
	}
	if gotModel != "qwen-test" {
		t.Fatalf("expected model qwen-test, got %q", gotModel)
	}
}
