package master

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type httptestServerAlias = httptest.Server

// patCreateUser 创建控制台用户并登录返回会话 Cookie。
func patCreateUser(t *testing.T, ts *httptest.Server, admin *http.Cookie, username, role, password string) *http.Cookie {
	t.Helper()
	body := `{"username":"` + username + `","role":"` + role + `","password":"` + password + `"}`
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/auth/users", body, admin)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create user: %d %s", resp.StatusCode, raw)
	}
	login := `{"username":"` + username + `","password":"` + password + `"}`
	lresp, lraw := patDoJSON(t, ts, http.MethodPost, "/api/v1/auth/login", login)
	if lresp.StatusCode != http.StatusOK {
		t.Fatalf("login %s: %d %s", username, lresp.StatusCode, lraw)
	}
	cookies := lresp.Cookies()
	if len(cookies) == 0 {
		t.Fatalf("login returned no cookie: %s", lraw)
	}
	return cookies[0]
}

// patDoJSONBodyHeader 与 patDoJSONBody 相同，附加自定义请求头。
func patDoJSONBodyHeader(t *testing.T, ts *httptest.Server, method, path, body string, cookie *http.Cookie, headerKey, headerVal string) (*http.Response, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	req.Header.Set(headerKey, headerVal)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(raw)
}

// jobStatus 发起带 Cookie 会话的请求并返回状态码。
func jobStatus(t *testing.T, ts *httptestServerAlias, method, path, body string, cookie *http.Cookie) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, body, cookie)
	return resp.StatusCode
}

// jobStatusBearer 以 Bearer PAT 发起请求并返回状态码。
func jobStatusBearer(t *testing.T, ts *httptestServerAlias, method, path, body, bearer string) int {
	t.Helper()
	resp, _ := patDoJSONBody(t, ts, method, path, body, nil, bearer)
	return resp.StatusCode
}

func jobHTTPTestServer(t *testing.T, exec CommandExecutor) (*Server, *httptestServerAlias, *http.Cookie) {
	t.Helper()
	srv, ts, _ := patScopeTestServer(t, exec)
	srv.aiMonitor.SetExecutor(exec)
	for _, n := range []NodeRecord{
		{ID: "j1", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-01"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "j2", Status: graph.StatusOffline, Host: protocol.HostSummary{Hostname: "gpu-02"}, Meta: NodeMeta{Group: "prod"}},
		{ID: "j3", Status: graph.StatusOnline, Host: protocol.HostSummary{Hostname: "gpu-03"}, Meta: NodeMeta{Group: "dev"}},
	} {
		if err := srv.store.SaveNode(&n); err != nil {
			t.Fatal(err)
		}
	}
	admin := patScopeLogin(t, ts)
	return srv, ts, admin
}

func TestJobCreateValidation(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	_ = srv
	cases := []struct {
		body string
		want int
	}{
		{`{"type":"bogus","group":"prod"}`, 400},
		{`{"type":"hardware_snapshot","group":""}`, 400},
		{`{"type":"hardware_snapshot","group":"nosuch"}`, 400},
		{`{"type":"hardware_snapshot","group":"prod","extra":1}`, 400},
		{`{"type":"hardware_snapshot","group":"prod"}{"type":"hardware_snapshot","group":"prod"}`, 400},
		{`{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"stop"}}`, 400},
		{`{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"restart"},"confirm":true,"concurrency":0}`, 202},
		{`{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"restart"},"confirm":true,"concurrency":17}`, 400},
		{`{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"restart"},"confirm":true,"timeout_sec":4}`, 400},
		{`{"type":"service_control","group":"prod","params":{"unit":"","operation":"start"}}`, 400},
	}
	for _, c := range cases {
		resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", c.body, admin)
		patRequireCode(t, resp.StatusCode, c.want)
		_ = raw
	}
	// 超大请求体（>16KiB）413。
	big := `{"type":"hardware_snapshot","group":"prod","params":{"unit":"` + strings.Repeat("a", 17*1024) + `","operation":"start"}}`
	resp, _ := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", big, admin)
	patRequireCode(t, resp.StatusCode, http.StatusRequestEntityTooLarge)
}

func TestJobRoleMatrix(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	_ = srv
	// viewer 创建被拒。
	viewer := patCreateUser(t, ts, admin, "jobviewer", "viewer", "job-viewer-password-1")
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, viewer)
	patRequireCode(t, resp.StatusCode, http.StatusForbidden)
	_ = raw
	// operator 可建 service_control，不可建 package_check（admin）。
	operator := patCreateUser(t, ts, admin, "jobop", "operator", "job-operator-password-1")
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"start"}}`, operator), http.StatusAccepted)
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"package_check","group":"prod"}`, operator), http.StatusForbidden)
	// admin 可建 package_check。
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"package_check","group":"prod"}`, admin), http.StatusAccepted)
	// viewer 可查看列表/详情（GET 路由 viewer）。
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs", "", viewer), http.StatusOK)
}

func TestJobPATScopeAndVisibility(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	_ = srv
	// 受限 PAT：inspections.run 全套 + 仅 j1。
	secret := patCreateToken(t, ts, admin, `{"name":"jobpat","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1"]}}`)
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, nil, secret)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	// 作用域过滤：group prod 命中 j1+j2（node_ids OR groups 语义），dev/j3 排除。
	if created.Job.Progress.Total != 2 {
		t.Fatalf("scope filter failed: %+v", created.Job.Progress)
	}
	// service_control 与 package_check 对受限 PAT 拒绝。
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"start"}}`, secret), http.StatusForbidden)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"package_check","group":"prod"}`, secret), http.StatusForbidden)
	// 导出只含作用域内节点（j3/dev 泄漏即失败）。
	exportResp, exportRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs/"+created.Job.ID+"/export?format=json", "", nil, secret)
	patRequireCode(t, exportResp.StatusCode, http.StatusOK)
	if strings.Contains(exportRaw, `"j3"`) || strings.Contains(exportRaw, "gpu-03") {
		t.Fatalf("out-of-scope node leaked in export: %s", exportRaw)
	}
	if !strings.Contains(exportRaw, `"j1"`) {
		t.Fatalf("scoped node missing in export: %s", exportRaw)
	}
	// 缺 inspections.run 的令牌 403。
	secret2 := patCreateToken(t, ts, admin, `{"name":"jobpat2","role":"operator","ttl_days":1,"policy":{"permissions":["nodes.read"],"groups":[],"node_ids":["j1"]}}`)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, secret2), http.StatusForbidden)
	// 另一个受限 PAT 看不到别人创建的任务。
	secret3 := patCreateToken(t, ts, admin, `{"name":"jobpat3","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1","j2"]}}`)
	listResp, listRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", nil, secret3)
	patRequireCode(t, listResp.StatusCode, http.StatusOK)
	if strings.Contains(listRaw, created.Job.ID) {
		t.Fatalf("other user's job visible: %s", listRaw)
	}
}

func TestJobNodeAndCancelAndExport(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	jobID := created.Job.ID
	// 单节点输出。
	nodeResp, nodeRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID+"/nodes/j1", "", admin)
	patRequireCode(t, nodeResp.StatusCode, http.StatusOK)
	if !strings.Contains(nodeRaw, "j1") {
		t.Fatalf("bad node payload: %s", nodeRaw)
	}
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID+"/nodes/nope", "", admin), http.StatusNotFound)
	// CSV 导出。
	csvResp, csvRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID+"/export?format=csv", "", admin)
	patRequireCode(t, csvResp.StatusCode, http.StatusOK)
	if !strings.Contains(csvRaw, "job_id,job_type") || !strings.Contains(csvRaw, "hardware_snapshot") {
		t.Fatalf("bad csv: %s", csvRaw)
	}
	// 取消：非提交者 operator 拒绝。
	operator := patCreateUser(t, ts, admin, "jobop2", "operator", "job-operator-password-2")
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", operator), http.StatusForbidden)
	// 提交者（admin）取消。
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", admin), http.StatusAccepted)
	close(exec.block)
	_ = srv
}

func TestJobIdempotencyKey(t *testing.T) {
	_, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	body := `{"type":"hardware_snapshot","group":"prod"}`
	req1, raw1 := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, admin, "Idempotency-Key", "idem-1")
	patRequireCode(t, req1.StatusCode, http.StatusAccepted)
	req2, raw2 := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, admin, "Idempotency-Key", "idem-1")
	patRequireCode(t, req2.StatusCode, http.StatusAccepted)
	if !strings.Contains(raw1, `"id":"job_`) || !strings.Contains(raw2, `"id":"job_`) {
		t.Fatalf("bad create payloads: %s %s", raw1, raw2)
	}
	var j1, j2 struct {
		Job BatchJob `json:"job"`
	}
	_ = json.Unmarshal([]byte(raw1), &j1)
	_ = json.Unmarshal([]byte(raw2), &j2)
	if j1.Job.ID != j2.Job.ID {
		t.Fatalf("idempotency retry created new job: %s vs %s", j1.Job.ID, j2.Job.ID)
	}
	// 同键不同体 409。
	conflictResp, _ := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"ai_snapshot","group":"prod"}`, admin, "Idempotency-Key", "idem-1")
	patRequireCode(t, conflictResp.StatusCode, http.StatusConflict)
}
