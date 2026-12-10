package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

func TestAgentSelfUpdateRequiresValidSHA256(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		sha  string
		want string
	}{
		{name: "missing checksum", sha: "", want: "必须提供有效 SHA-256"},
		{name: "malformed checksum", sha: "xyz", want: "SHA-256 格式无效"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{Action: protocol.ActionAgentSelfUpdate, Params: map[string]any{
				"download_url": "http://127.0.0.1:1/agent", "expected_sha256": tc.sha,
			}}, &CommandContext{Client: client})
			if resp.OK || !strings.Contains(resp.Error, tc.want) {
				t.Fatalf("expected checksum rejection containing %q; got %+v", tc.want, resp)
			}
		})
	}
}

func TestAgentSelfUpdateRejectsDownloadedChecksumMismatch(t *testing.T) {
	client, err := NewClient(Config{MasterURL: "http://127.0.0.1:1", StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not-a-real-agent"))
	}))
	defer server.Close()
	resp := handleAgentSelfUpdate(context.Background(), protocol.CommandRequest{Action: protocol.ActionAgentSelfUpdate, Params: map[string]any{
		"download_url": server.URL + "/agent", "expected_sha256": strings.Repeat("0", 64),
	}}, &CommandContext{Client: client})
	if resp.OK || !strings.Contains(resp.Error, "SHA-256 校验失败") {
		t.Fatalf("expected downloaded bytes to fail checksum verification, got %+v", resp)
	}
}
