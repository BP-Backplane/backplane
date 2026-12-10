package master

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestBatchAgentUpdateRequiresExplicitTargets(t *testing.T) {
	srv := NewServer(Config{DataDir: t.TempDir()}, nil, nil, nil)
	defer func() { _ = srv.Close() }()
	for _, body := range []string{`{}`, `{"node_ids":[]}`, `{"node_ids":["", "  "]}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system/update/agents", bytes.NewBufferString(body))
		res := httptest.NewRecorder()
		srv.handleBatchUpdateAgents(res, req)
		if res.Code != http.StatusBadRequest {
			t.Errorf("request %s returned %d, want 400: %s", body, res.Code, res.Body)
		}
	}
}

func TestBatchAgentUpdateRejectsOversizedTargetList(t *testing.T) {
	srv := NewServer(Config{DataDir: t.TempDir()}, nil, nil, nil)
	defer func() { _ = srv.Close() }()
	var body bytes.Buffer
	body.WriteString(`{"node_ids":[`)
	for i := 0; i < 513; i++ {
		if i > 0 {
			body.WriteByte(',')
		}
		body.WriteString(`"node-`)
		body.WriteString(strconv.Itoa(i))
		body.WriteByte('"')
	}
	body.WriteString(`]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/update/agents", &body)
	res := httptest.NewRecorder()
	srv.handleBatchUpdateAgents(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("oversized target list returned %d, want 400: %s", res.Code, res.Body)
	}
}
