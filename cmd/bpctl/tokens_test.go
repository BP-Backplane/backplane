package main

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

type recordedReq struct {
	Method string
	Path   string
	Query  string
	Body   string
}

func readBody(t *testing.T, r *http.Request) string {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(data)
}

func TestTokensList(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tokens":[{"id":"t1","name":"ci","role":"admin"}]}`))
	})
	code, out, _ := runBpctl(t, srv, "--json tokens list")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/auth/tokens" {
		t.Fatalf("requests = %+v", reqs)
	}
	var doc struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, out)
	}
	if len(doc.Tokens) != 1 || doc.Tokens[0]["id"] != "t1" {
		t.Errorf("tokens = %+v", doc.Tokens)
	}
}

func TestTokensCreateRestrictedPolicyBody(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path, Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":{"id":"t2","name":"ai-monitor","role":"viewer"},"secret":"bp_pat_secret_once"}`))
	})
	code, out, _ := runBpctl(t, srv, "--json tokens create --name ai-monitor --role viewer --ttl-days 30 --permissions nodes.read,ai.read --groups inference")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/v1/auth/tokens" {
		t.Fatalf("requests = %+v", reqs)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("body invalid JSON: %v: %s", err, reqs[0].Body)
	}
	if body["name"] != "ai-monitor" || body["role"] != "viewer" || body["ttl_days"].(float64) != 30 {
		t.Errorf("body = %+v", body)
	}
	policy, ok := body["policy"].(map[string]any)
	if !ok {
		t.Fatalf("policy missing: %+v", body)
	}
	perms, _ := policy["permissions"].([]any)
	groups, _ := policy["groups"].([]any)
	nodes, _ := policy["node_ids"].([]any)
	if len(perms) != 2 || perms[0] != "nodes.read" || perms[1] != "ai.read" {
		t.Errorf("permissions = %+v", policy["permissions"])
	}
	if len(groups) != 1 || groups[0] != "inference" {
		t.Errorf("groups = %+v", policy["groups"])
	}
	// 显式空数组必须序列化为 []（区分「省略 policy=无限制」）。
	if nodes == nil || len(nodes) != 0 {
		t.Errorf("node_ids must be explicit empty array, got %#v", policy["node_ids"])
	}
	var doc struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Secret != "bp_pat_secret_once" {
		t.Errorf("secret passthrough failed: %q err=%v", out, err)
	}
}

func TestTokensCreateUnrestrictedOmitsPolicy(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":{"id":"t3"},"secret":"bp_pat_x"}`))
	})
	code, _, _ := runBpctl(t, srv, "--json tokens create --name ci-admin --role admin --ttl-days 365 --unrestricted")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if _, has := body["policy"]; has {
		t.Errorf("unrestricted must omit policy: %+v", body)
	}
}

func TestTokensCreateRequiresPolicyOrUnrestricted(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, errOut := runBpctl(t, srv, "--json tokens create --name x --role viewer")
	if code != 2 {
		t.Fatalf("exit=%d err=%q", code, errOut)
	}
}

func TestTokensCreateRejectsUnknownPermission(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, _ := runBpctl(t, srv, "--json tokens create --name x --role viewer --permissions nodes.read,superuser")
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}

func TestTokensCreateRejectsUnrestrictedWithPolicy(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, _ := runBpctl(t, srv, "--json tokens create --name x --role admin --unrestricted --permissions nodes.read")
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}

func TestTokensRevoke204(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path})
		w.WriteHeader(http.StatusNoContent)
	})
	code, out, _ := runBpctl(t, srv, "--json tokens revoke t9")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodDelete || reqs[0].Path != "/api/v1/auth/tokens/t9" {
		t.Fatalf("requests = %+v", reqs)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["ok"] != true || doc["id"] != "t9" {
		t.Errorf("doc = %q err=%v", out, err)
	}
}

func TestTokensRevokeMissingID(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, _ := runBpctl(t, srv, "--json tokens revoke")
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}
