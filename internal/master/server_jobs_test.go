package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// ---------------- P0-01 · 归属与凭据绑定可见性权威矩阵 ----------------

// TestJobOwnershipMatrix 验证 P0-01：全部 Job Center 表示（列表/详情/节点/
// 取消/导出）× 全部凭据组合的归属裁决：owner-only + 管理员监督；PAT 任务
// 绑定凭据身份与落盘发起者。
func TestJobOwnershipMatrix(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	// admin（Cookie）创建任务。
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	jobID := created.Job.ID
	// 等首节点开始执行（exec.block 阻塞），任务保持 running 供取消断言。
	waitForNodeStart(t, exec, 1)
	// 另一 operator（Cookie）：全部表示不可见/403。
	other := patCreateUser(t, ts, admin, "jobother", "operator", "job-other-password-1")
	listResp, listRaw := patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", other)
	patRequireCode(t, listResp.StatusCode, http.StatusOK)
	if strings.Contains(listRaw, jobID) {
		t.Fatalf("other user sees admin job in list: %s", listRaw)
	}
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID, "", other), http.StatusForbidden)
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID+"/nodes/j1", "", other), http.StatusForbidden)
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", other), http.StatusForbidden)
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID+"/export?format=json", "", other), http.StatusForbidden)
	// 管理员监督：全部可见可取消（即使任务属 PAT/他人）。
	patRequireCode(t, jobStatus(t, ts, http.MethodGet, "/api/v1/jobs/"+jobID, "", admin), http.StatusOK)
	patRequireCode(t, jobStatus(t, ts, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", "", admin), http.StatusAccepted)
	// PAT 绑定：tokenA 创建，tokenB（同创建者、不同凭据）不可见，tokenA 可见。
	secretA := patCreateToken(t, ts, admin, `{"name":"ownA","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1"]}}`)
	secretB := patCreateToken(t, ts, admin, `{"name":"ownB","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1"]}}`)
	resp, raw = patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, nil, secretA)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	patJobID := created.Job.ID
	waitForNodeStart(t, exec, 2)
	resp, raw = patDoJSONBody(t, ts, http.MethodGet, "/api/v1/jobs", "", nil, secretB)
	patRequireCode(t, resp.StatusCode, http.StatusOK)
	if strings.Contains(raw, patJobID) {
		t.Fatalf("other credential sees PAT job: %s", raw)
	}
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodGet, "/api/v1/jobs/"+patJobID, "", secretB), http.StatusForbidden)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs/"+patJobID+"/cancel", "", secretB), http.StatusForbidden)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodGet, "/api/v1/jobs/"+patJobID, "", secretA), http.StatusOK)
	patRequireCode(t, jobStatusBearer(t, ts, http.MethodPost, "/api/v1/jobs/"+patJobID+"/cancel", "", secretA), http.StatusAccepted)
	_ = srv
}

// ---------------- P0-02 · 派发执行期授权生命周期 ----------------

// TestJobDispatchRoleChangeBlocks 验证 P0-02：运行期间账号角色降级 → 后续
// 派发复核失败（credential_revoked），已派发节点不受影响。
func TestJobDispatchRoleChangeBlocks(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	op := patCreateUser(t, ts, admin, "jobrole", "operator", "job-role-password-1")
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod","concurrency":1}`, op)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// 首节点已派发；降级账号角色。
	upResp, upRaw := patDoJSONBody(t, ts, http.MethodPut, "/api/v1/auth/users/jobrole", `{"role":"viewer"}`, admin)
	patRequireCode(t, upResp.StatusCode, http.StatusOK)
	_ = upRaw
	close(exec.block)
	final := waitForJobTerminal(t, srv, created.Job.ID)
	if final.Status != JobStatusPartial {
		t.Fatalf("expected partial after role change, got %s", final.Status)
	}
	var revoked bool
	for _, r := range final.Results {
		if r.Status == JobNodeFailed && r.ErrorCode == "credential_revoked" && strings.Contains(r.Error, "角色") {
			revoked = true
		}
	}
	if !revoked {
		t.Fatalf("role change not enforced at dispatch: %+v", final.Results)
	}
}

// TestJobDispatchGroupMembershipChange 验证 P0-02：节点移出目标分组 → 后续
// 派发复核失败（target_ineligible）。
func TestJobDispatchGroupMembershipChange(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	resp, raw := patDoJSONBody(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod","concurrency":1}`, admin)
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var created struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for exec.countAll.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// j2 移出 prod（prod 目标列表创建时固化为 j1+j2；j2 实时已离开）。
	nodePtr, ok := srv.store.GetNode("j2")
	if !ok {
		t.Fatal("j2 missing")
	}
	nodePtr.Meta.Group = "elsewhere"
	if err := srv.store.SaveNode(nodePtr); err != nil {
		t.Fatal(err)
	}
	close(exec.block)
	final := waitForJobTerminal(t, srv, created.Job.ID)
	if final.Status != JobStatusPartial {
		t.Fatalf("expected partial after group change, got %s", final.Status)
	}
	var ineligible bool
	for _, r := range final.Results {
		if r.Status == JobNodeFailed && r.ErrorCode == "target_ineligible" {
			ineligible = true
		}
	}
	if !ineligible {
		t.Fatalf("group membership not enforced at dispatch: %+v", final.Results)
	}
}

// ---------------- P0-03 · 统一授权感知响应投影 ----------------

// TestJobCreateAndIdempotentResponseProjection 验证 P0-03：创建响应、幂等
// 重放响应、取消响应全部走同一授权感知投影（作用域过滤 + 进度重算）。
func TestJobCreateAndIdempotentResponseProjection(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{})
	srv, ts, admin := jobHTTPTestServer(t, exec)
	_ = srv
	secret := patCreateToken(t, ts, admin, `{"name":"proj","role":"operator","ttl_days":1,"policy":{"permissions":["inspections.run","nodes.read","topology.read","metrics.read"],"groups":["prod"],"node_ids":["j1"]}}`)
	body := `{"type":"hardware_snapshot","group":"prod"}`
	// 用 Bearer 发起（带 idem key）。
	resp1, raw1 := patDoJSONBodyBearerHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, secret, "Idempotency-Key", "proj-1")
	patRequireCode(t, resp1.StatusCode, http.StatusAccepted)
	var j1 struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw1), &j1); err != nil {
		t.Fatal(err)
	}
	if j1.Job.Progress.Total != 2 || strings.Contains(raw1, `"j3"`) {
		t.Fatalf("create response not projected: %+v", j1.Job)
	}
	// 幂等重放：同一投影（进度重算 + 作用域过滤）。
	resp2, raw2 := patDoJSONBodyBearerHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, secret, "Idempotency-Key", "proj-1")
	patRequireCode(t, resp2.StatusCode, http.StatusAccepted)
	var j2 struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw2), &j2); err != nil {
		t.Fatal(err)
	}
	if j2.Job.ID != j1.Job.ID || j2.Job.Progress.Total != 2 || strings.Contains(raw2, `"j3"`) {
		t.Fatalf("idempotent replay not projected: %+v", j2.Job)
	}
	// 等节点开始执行（exec.block 阻塞），任务保持 running 供取消断言。
	waitForNodeStart(t, exec, 1)
	// 取消响应同样投影。
	resp3, raw3 := patDoJSONBodyBearerHeader(t, ts, http.MethodPost, "/api/v1/jobs/"+j1.Job.ID+"/cancel", "", secret, "Idempotency-Key", "")
	patRequireCode(t, resp3.StatusCode, http.StatusAccepted)
	var j3 struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw3), &j3); err != nil {
		t.Fatal(err)
	}
	if j3.Job.Progress.Total != 2 || strings.Contains(raw3, `"j3"`) {
		t.Fatalf("cancel response not projected: %+v", j3.Job)
	}
}

// patDoJSONBodyBearerHeader 以 Bearer PAT 发起请求并附加自定义请求头。
func patDoJSONBodyBearerHeader(t *testing.T, ts *httptestServerAlias, method, path, body, bearer, headerKey, headerVal string) (*http.Response, string) {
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
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(headerKey, headerVal)
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(raw)
}

// ---------------- P1-11 · 幂等：互斥锁所有权/并发同键/启动对账/淘汰保护 ----------------

// jobsCanonHash 复刻 handler 的规范化请求哈希（测试注入用）。
func jobsCanonHash(t *testing.T, req map[string]any) string {
	t.Helper()
	canon, err := json.Marshal(jobsCanonicalRequest{
		Type: req["type"].(string), Group: req["group"].(string), Concurrency: 6, TimeoutSec: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

// TestJobIdempotencyRetainedKeyRebuild 验证 P1-11：保留键对应任务被淘汰后
// 同键重建——锁所有权单一，绝不 double-unlock 崩溃。陈旧预留（任务已不在
// 存储）立即重建，不空等。
func TestJobIdempotencyRetainedKeyRebuild(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	_ = admin
	body := `{"type":"hardware_snapshot","group":"prod"}`
	hash := jobsCanonHash(t, map[string]any{"type": "hardware_snapshot", "group": "prod"})
	// P0-01：Cookie 主体的幂等键绑定账号生成身份（acc:<AccountID>）。
	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	idemKey := "acc:" + acctID + "|idem-rebuild"
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency[idemKey] = jobsIdempotencyEntry{
		BodyHash: hash, JobID: "job_gone", Principal: idemKey,
		CreatedAtUnix: time.Now().Add(-time.Hour).Unix(),
	}
	srv.jobsIdemMu.Unlock()
	resp, raw := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, admin, "Idempotency-Key", "idem-rebuild")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var out struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.Job.ID == "" || out.Job.ID == "job_gone" {
		t.Fatalf("retained-key rebuild must create new job: %s", raw)
	}
	// 映射已更新为新任务，且在途标志已清除。
	srv.jobsIdemMu.Lock()
	e := srv.jobsIdempotency[idemKey]
	srv.jobsIdemMu.Unlock()
	if e.JobID != out.Job.ID || e.InFlight {
		t.Fatalf("mapping not completed: %+v", e)
	}
}

// TestJobIdempotencyConcurrentSameKey 验证 P1-11：并发同键请求一致返回既有
// 受理操作（同一任务 ID），绝不各自建任务。
func TestJobIdempotencyConcurrentSameKey(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	// 拉宽 Create 窗口：持久化前延迟，确保第二请求命中在途预留。
	srv.jobManager.store.preCreateFn = func(doc *jobStoreDoc) { time.Sleep(300 * time.Millisecond) }
	body := `{"type":"hardware_snapshot","group":"prod"}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	ids := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, raw := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", body, admin, "Idempotency-Key", "conc-1")
			codes[i] = resp.StatusCode
			var out struct {
				Job BatchJob `json:"job"`
			}
			_ = json.Unmarshal([]byte(raw), &out)
			ids[i] = out.Job.ID
		}(i)
	}
	wg.Wait()
	for i := range 2 {
		if codes[i] != http.StatusAccepted {
			t.Fatalf("request %d: %d", i, codes[i])
		}
	}
	if ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("concurrent same-key requests must share job: %q vs %q", ids[0], ids[1])
	}
}

// TestJobIdempotencyStartupReconcile 验证 P1-11：崩溃残留的在途预留
// （JobID 为空）与 JobID 对应任务已不在存储的条目启动时对账丢弃；
// 任务仍在存储的完成映射保留。
func TestJobIdempotencyStartupReconcile(t *testing.T) {
	srv, _, _ := jobHTTPTestServer(t, newJobTestExecutor())
	// job_1 真实存在于存储；job_gone 不存在（保留清理淘汰/从未创建）。
	job := BatchJob{ID: "job_1", Type: JobHardwareSnapshot, Group: "prod", Status: JobStatusSucceeded,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10}
	recomputeJobProgress(&job)
	if err := srv.jobManager.store.Create(&jobStoreDoc{Version: jobsDocVersion, Job: job, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := `{"admin|k1":{"body_hash":"x","principal":"admin|k1","created_at_unix":1},"admin|k2":{"body_hash":"y","job_id":"job_1","principal":"admin|k2","created_at_unix":2},"admin|k3":{"body_hash":"z","job_id":"job_gone","principal":"admin|k3","created_at_unix":3},"admin|k4":{"body_hash":"w","job_id":"job_1","principal":"admin|k4","created_at_unix":4,"in_flight":true,"reservation_token":"tok-crash"}}`
	if err := os.WriteFile(srv.jobsIdemPath(), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	srv.jobsIdemMu.Unlock()
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	defer srv.jobsIdemMu.Unlock()
	if _, ok := srv.jobsIdempotency["admin|k1"]; ok {
		t.Fatal("incomplete reservation must be reconciled away on startup")
	}
	if _, ok := srv.jobsIdempotency["admin|k3"]; ok {
		t.Fatal("reservation for missing job must be reconciled away on startup")
	}
	if e, ok := srv.jobsIdempotency["admin|k2"]; !ok || e.JobID != "job_1" {
		t.Fatalf("complete mapping lost: %+v", e)
	}
	// R5-P2-01：任务文档仍存在的崩溃残留在途预留对账为完成映射（InFlight 清除、
	// 预留令牌清空），重放绝不无限 409，且重新参与有界淘汰。
	if e, ok := srv.jobsIdempotency["admin|k4"]; !ok || e.JobID != "job_1" || e.InFlight || e.ReservationToken != "" {
		t.Fatalf("crash-resident in-flight reservation must reconcile to completed: %+v", e)
	}
}

// jobsTestIdemBodyHash 计算与 handleJobCreate 一致的规范化请求体哈希。
func jobsTestIdemBodyHash(t *testing.T) string {
	t.Helper()
	canon, err := json.Marshal(jobsCanonicalRequest{
		Type: JobServiceControl, Group: "prod", Concurrency: jobsDefaultConcurrency, TimeoutSec: jobsDefaultTimeoutSec,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Confirm: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

const jobsTestIdemBody = `{"type":"service_control","group":"prod","params":{"unit":"x.service","operation":"restart"},"confirm":true}`

// jobsTestNewDoc 构造已完成的 service_control 任务文档（终态 + 审计义务完成，
// 保留清理不淘汰）。
func jobsTestNewDoc(id string) *jobStoreDoc {
	job := BatchJob{ID: id, Type: JobServiceControl, Group: "prod", Status: JobStatusSucceeded,
		CreatedAtUnix: time.Now().Unix(), FinishedAtUnix: time.Now().Unix(),
		Concurrency: jobsDefaultConcurrency, TimeoutSec: jobsDefaultTimeoutSec,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "j1", Hostname: "gpu-01", Status: JobStatusSucceeded}}}
	recomputeJobProgress(&job)
	return &jobStoreDoc{Version: jobsDocVersion, Revision: 1, Job: job, Auth: jobAuthMeta{Actor: "admin"},
		FinalAudited: true, MutationAudited: true}
}

// TestJobIdempotencyStartupReadFailure 验证 R13-P1-02 反例 A：启动时
// jobs/idempotency.json 瞬时读取失败（以目录占位制造确定性 EISDIR）→ 降级：
// 幂等键准入 fail-closed（503），持久化拒绝以部分映射覆盖磁盘文件；存储恢复
// 后惰性重载，同键重试返回既有任务，绝不派发重复变更。文件缺失（干净首启）
// 不降级。
func TestJobIdempotencyStartupReadFailure(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	if err := srv.jobManager.store.Create(jobsTestNewDoc("job_J")); err != nil {
		t.Fatal(err)
	}
	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	mapKey := "acc:" + acctID + "|k-restart"
	hash := jobsTestIdemBodyHash(t)
	idemPath := srv.jobsIdemPath()
	writeIdem := func(doc string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(idemPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(idemPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resetIdem := func() {
		t.Helper()
		srv.jobsIdemMu.Lock()
		srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
		srv.jobsIdemLoadFailed = false
		srv.jobsIdemMu.Unlock()
	}
	writeIdem(`{"` + mapKey + `":{"body_hash":"` + hash + `","job_id":"job_J","principal":"` + mapKey + `","created_at_unix":1}}`)

	// 重启模拟：映射文件瞬时不可读（目录占位，确定性读取失败，不依赖权限位）。
	resetIdem()
	if err := os.Remove(idemPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(idemPath, 0o700); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	degraded := srv.jobsIdemLoadFailed
	n := len(srv.jobsIdempotency)
	perr := srv.jobsIdemPersistLocked()
	srv.jobsIdemMu.Unlock()
	if !degraded || n != 0 {
		t.Fatalf("transient read failure must degrade load: degraded=%v entries=%d", degraded, n)
	}
	if perr == nil {
		t.Fatal("degraded persist must refuse to overwrite on-disk idempotency map")
	}

	// 降级期间幂等键准入 fail-closed：503 且不创建任务。
	resp, _ := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	if got := len(srv.jobManager.store.List()); got != 1 {
		t.Fatalf("degraded admission must not dispatch job, got %d jobs", got)
	}

	// 存储恢复：同键重试返回既有任务 job_J，绝不派发第二个任务。
	if err := os.Remove(idemPath); err != nil {
		t.Fatal(err)
	}
	writeIdem(`{"` + mapKey + `":{"body_hash":"` + hash + `","job_id":"job_J","principal":"` + mapKey + `","created_at_unix":1}}`)
	resp, raw := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var out struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.Job.ID != "job_J" {
		t.Fatalf("same-key retry must return existing job: %s", raw)
	}
	if got := len(srv.jobManager.store.List()); got != 1 {
		t.Fatalf("duplicate mutation dispatched: %d jobs", got)
	}

	// 文件确认缺失（干净首启）不降级：同键直接创建新任务。
	resetIdem()
	if err := os.Remove(idemPath); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	degraded = srv.jobsIdemLoadFailed
	srv.jobsIdemMu.Unlock()
	if degraded {
		t.Fatal("missing idempotency file must not degrade admission")
	}
	resp, raw = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-fresh")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if out.Job.ID == "" || out.Job.ID == "job_J" {
		t.Fatalf("clean first run must create new job: %s", raw)
	}
}

// TestJobStartupTransientDocumentReadFailure 验证 R13-P1-02 反例 B：启动时
// 有效 job_*.json 文档瞬时读取失败（目录占位文档路径，确定性 EISDIR 读取
// 失败，权限无关，特权 runner 同样成立）→ 不隔离（保留 jobs/ 原地），
// 登记 unreadable；幂等对账保留引用该任务的映射；重放 fail-closed（503）绝不
// 重建重复任务。存储恢复（重启重读）后同键重试返回既有任务。
func TestJobStartupTransientDocumentReadFailure(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	dir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// pathFor 约定：任务 job_J 的文档为 jobs/job_job_J.json（启动读取失败时
	// 按文件名提取任务 ID 登记 unreadable）。
	docPath := filepath.Join(dir, "job_job_J.json")
	raw, err := json.Marshal(jobsTestNewDoc("job_J"))
	if err != nil {
		t.Fatal(err)
	}
	// 权限无关不可读 fixture：目录占据文档路径，读取必然失败（EISDIR），
	// 不依赖 chmod 000（特权 runner 可绕过权限位）。
	if err := os.MkdirAll(docPath, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.jobManager.store = st
	if _, ok := st.Get("job_J"); ok {
		t.Fatal("unreadable document must not load")
	}
	if !st.JobUnreadable("job_J") {
		t.Fatal("unreadable document must be registered")
	}
	if _, err := os.Stat(docPath); err != nil {
		t.Fatalf("unreadable document must stay in place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "corrupt", "job_job_J.json")); err == nil {
		t.Fatal("unreadable document must not be quarantined")
	}

	// 幂等对账：引用不可读任务的映射保留（幂等义务不丢）。
	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	mapKey := "acc:" + acctID + "|k-restart"
	hash := jobsTestIdemBodyHash(t)
	idemDoc := `{"` + mapKey + `":{"body_hash":"` + hash + `","job_id":"job_J","principal":"` + mapKey + `","created_at_unix":1}}`
	if err := os.WriteFile(srv.jobsIdemPath(), []byte(idemDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	srv.jobsIdemLoadFailed = false
	srv.jobsIdemMu.Unlock()
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	e, ok := srv.jobsIdempotency[mapKey]
	srv.jobsIdemMu.Unlock()
	if !ok || e.JobID != "job_J" {
		t.Fatalf("mapping for unreadable job must be preserved: %+v", e)
	}

	// 重放 fail-closed：503，绝不重建重复任务。
	resp, _ := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	if got := len(st.List()); got != 0 {
		t.Fatalf("uncertain job must not be re-dispatched, got %d jobs", got)
	}

	// 存储恢复（重启重读）：移除目录占位，恢复真实文档。
	if err := os.Remove(docPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st2, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.jobManager.store = st2
	if _, ok := st2.Get("job_J"); !ok {
		t.Fatal("recovered document must load")
	}
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	srv.jobsIdemLoadFailed = false
	srv.jobsIdemMu.Unlock()
	srv.jobsIdemLoad()
	resp2, raw2 := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp2.StatusCode, http.StatusAccepted)
	var out struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(raw2), &out); err != nil {
		t.Fatal(err)
	}
	if out.Job.ID != "job_J" {
		t.Fatalf("recovered same-key retry must return existing job: %s", raw2)
	}
	if got := len(st2.List()); got != 1 {
		t.Fatalf("duplicate mutation dispatched: %d jobs", got)
	}
}

// TestJobIdempotencyEvictProtectsInflight 验证 P1-11：有界淘汰绝不淘汰
// 在途预留（InFlight 标志，无论是否已预分配 JobID）。
func TestJobIdempotencyEvictProtectsInflight(t *testing.T) {
	srv, _, _ := jobHTTPTestServer(t, newJobTestExecutor())
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	base := time.Now().Unix()
	for i := 0; i < jobsIdempotencyMaxEntries+50; i++ {
		srv.jobsIdempotency[fmt.Sprintf("admin|done%d", i)] = jobsIdempotencyEntry{
			BodyHash: "h", JobID: fmt.Sprintf("job_%d", i), Principal: "admin", CreatedAtUnix: base + int64(i),
		}
	}
	srv.jobsIdempotency["admin|inflight"] = jobsIdempotencyEntry{BodyHash: "h", JobID: "job_inflight", Principal: "admin", CreatedAtUnix: base - 1000, InFlight: true, ReservationToken: "tok-inflight"}
	srv.jobsIdemEvictLocked()
	n := len(srv.jobsIdempotency)
	_, inflight := srv.jobsIdempotency["admin|inflight"]
	srv.jobsIdemMu.Unlock()
	if !inflight {
		t.Fatal("in-flight reservation evicted")
	}
	if n != jobsIdempotencyMaxEntries {
		t.Fatalf("expected %d entries, got %d", jobsIdempotencyMaxEntries, n)
	}
}

// TestJobIdempotencyEvictProtectsUnreadable 验证 R13-P1-02 反例 C：容量压力
// （上限+1 个完成映射 + 新在途预留 > jobsIdempotencyMaxEntries 上限）下，指向
// 不可读任务文档的最旧完成映射 K 绝不淘汰；新 keyed 准入只淘汰独立可淘汰
// （非在途、非不可读、非执行中）映射。K 重放返回 503 待恢复，绝不派发第二个
// 任务。容量耗尽且无独立可淘汰映射时 fail-closed：新 keyed 准入 503 回滚，
// 绝不淘汰受保护映射。不可读 fixture 使用目录占位（权限无关，特权 runner
// 同样成立）。
func TestJobIdempotencyEvictProtectsUnreadable(t *testing.T) {
	srv, ts, admin := jobHTTPTestServer(t, newJobTestExecutor())
	dir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(dir, "job_job_J.json")
	if err := os.MkdirAll(docPath, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.jobManager.store = st
	if !st.JobUnreadable("job_J") {
		t.Fatal("unreadable document must be registered")
	}

	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	mapKey := "acc:" + acctID + "|k-restart"
	hash := jobsTestIdemBodyHash(t)
	// 上限+1 个完成映射：K（最旧，绑定不可读 job_J）+ 上限个 filler。
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = map[string]jobsIdempotencyEntry{
		mapKey: {BodyHash: hash, JobID: "job_J", Principal: mapKey, CreatedAtUnix: 1},
	}
	for i := 0; i < jobsIdempotencyMaxEntries; i++ {
		srv.jobsIdempotency[fmt.Sprintf("admin|filler%d", i)] = jobsIdempotencyEntry{
			BodyHash: "h", JobID: fmt.Sprintf("job_f%d", i), Principal: "admin", CreatedAtUnix: int64(i + 2),
		}
	}
	srv.jobsIdemMu.Unlock()

	// 新 keyed 任务：插入在途预留后超过上限，触发淘汰；只允许淘汰
	// filler（K 受保护）。
	resp, rawResp := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "k-14")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var out struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawResp), &out); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemMu.Lock()
	e, kOK := srv.jobsIdempotency[mapKey]
	n := len(srv.jobsIdempotency)
	_, filler0 := srv.jobsIdempotency["admin|filler0"]
	srv.jobsIdemMu.Unlock()
	if !kOK || e.JobID != "job_J" {
		t.Fatalf("unreadable mapping K must survive capacity eviction: %+v", e)
	}
	if n != jobsIdempotencyMaxEntries {
		t.Fatalf("expected %d entries after eviction, got %d", jobsIdempotencyMaxEntries, n)
	}
	if filler0 {
		t.Fatal("oldest evictable fillers must be evicted")
	}

	// K 重放：503 待恢复，绝不派发第二个任务。
	before := len(st.List())
	resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	if got := len(st.List()); got != before {
		t.Fatalf("retry of K must not dispatch a second job: %d != %d", got, before)
	}

	// 容量耗尽且无独立可淘汰映射：K + 上限个在途预留，新 keyed 准入 fail-closed。
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = map[string]jobsIdempotencyEntry{
		mapKey: {BodyHash: hash, JobID: "job_J", Principal: mapKey, CreatedAtUnix: 1},
	}
	for i := 0; i < jobsIdempotencyMaxEntries; i++ {
		srv.jobsIdempotency[fmt.Sprintf("admin|inflight%d", i)] = jobsIdempotencyEntry{
			BodyHash: "h", JobID: fmt.Sprintf("job_in%d", i), Principal: "admin",
			CreatedAtUnix: int64(i + 2), InFlight: true, ReservationToken: fmt.Sprintf("tok%d", i),
		}
	}
	srv.jobsIdemMu.Unlock()
	before = len(st.List())
	resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-15")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	if got := len(st.List()); got != before {
		t.Fatalf("fail-closed admission must not dispatch job: %d != %d", got, before)
	}
	srv.jobsIdemMu.Lock()
	e, kOK = srv.jobsIdempotency[mapKey]
	srv.jobsIdemMu.Unlock()
	if !kOK || e.JobID != "job_J" {
		t.Fatalf("K must survive fail-closed admission: %+v", e)
	}
}

// TestJobIdempotencyEvictProtectsExecutingJobs 验证 R13-P1-02 反例 D（Round-16
// 回归）：不可读映射（jobsIdempotencyMaxEntries-12 个）+ 12 个执行中 keyed
// 任务（含 K）恰好占满上限；第 13 个 keyed 任务：全部受保护（不可读 + 执行中）
// → fail-closed 503，K 的映射绝不因容量淘汰被逐出，K 同键重试返回既有任务，
// 绝不派发重复变更任务。不可读 fixture 使用目录占位（权限无关，特权 runner
// 同样成立）。
func TestJobIdempotencyEvictProtectsExecutingJobs(t *testing.T) {
	exec := newJobTestExecutor()
	exec.block = make(chan struct{}) // 阻塞执行器：12 个任务保持非终态
	srv, ts, admin := jobHTTPTestServer(t, exec)
	dir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 不可读映射数量：占满上限减去 12 个执行中 keyed 任务（含 K）。
	unreadable := jobsIdempotencyMaxEntries - 12
	// 终态任务文档以目录占位制造确定性读取失败（EISDIR，权限无关）。
	for i := 0; i < unreadable; i++ {
		if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("job_job_u%d.json", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.jobManager.store = st
	for i := 0; i < unreadable; i++ {
		if !st.JobUnreadable(fmt.Sprintf("job_u%d", i)) {
			t.Fatalf("unreadable fixture job_u%d not registered", i)
		}
	}

	// 持久化不可读幂等映射（指向不可读任务）并重启对账加载。
	var sb strings.Builder
	sb.WriteString("{")
	for i := 0; i < unreadable; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `"admin|u%d":{"body_hash":"h","job_id":"job_u%d","principal":"admin|u%d","created_at_unix":%d}`, i, i, i, i+1)
	}
	sb.WriteString("}")
	if err := os.WriteFile(srv.jobsIdemPath(), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	srv.jobsIdemLoadFailed = false
	srv.jobsIdemMu.Unlock()
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	if len(srv.jobsIdempotency) != unreadable {
		t.Fatalf("expected %d preserved unreadable mappings, got %d", unreadable, len(srv.jobsIdempotency))
	}
	srv.jobsIdemMu.Unlock()

	// 提交 K（service restart，key k-restart），保持执行中。
	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	mapKey := "acc:" + acctID + "|k-restart"
	resp, rawK := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var outK struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawK), &outK); err != nil {
		t.Fatal(err)
	}
	jobK := outK.Job.ID
	if jobK == "" {
		t.Fatalf("K job missing: %s", rawK)
	}

	// 再提交 11 个执行中 keyed 任务（共 12 个，恰好占满上限）。
	for i := 0; i < 11; i++ {
		resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", fmt.Sprintf("k-e%d", i))
		patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	}

	// 第 13 个 keyed 任务：上限+1，全部受保护（不可读 + 12 执行中）→
	// fail-closed 503，K 映射存活。
	resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "k-13")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	srv.jobsIdemMu.Lock()
	e, kOK := srv.jobsIdempotency[mapKey]
	n := len(srv.jobsIdempotency)
	srv.jobsIdemMu.Unlock()
	if !kOK || e.JobID != jobK {
		t.Fatalf("executing mapping K must survive capacity eviction: %+v", e)
	}
	if n != jobsIdempotencyMaxEntries {
		t.Fatalf("expected %d entries after fail-closed admission, got %d", jobsIdempotencyMaxEntries, n)
	}

	// K 同键重试：返回既有任务，绝不派发重复变更。
	resp, rawRetry := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var outRetry struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawRetry), &outRetry); err != nil {
		t.Fatal(err)
	}
	if outRetry.Job.ID != jobK {
		t.Fatalf("K retry must return existing job %s, got %s", jobK, rawRetry)
	}
	jobs := st.List()
	if len(jobs) != 12 {
		t.Fatalf("expected 12 executing jobs, got %d", len(jobs))
	}
	restarts := 0
	for _, j := range jobs {
		if j.Type == JobServiceControl {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("duplicate service restart dispatched: %d", restarts)
	}
}

// TestJobIdempotencyEvictProtectsRetainedTerminalJobs 验证 R13-P1-02 反例 E
// （Round-17 回归）：不可读映射（jobsIdempotencyMaxEntries-12 个）+ 已完成
// restart K 与终态 L（任务文档仍在保留期内）+ 10 个执行中 keyed 任务恰好占满
// 上限；第 13 个 keyed 准入 N fail-closed 503（K/L 映射绝不因容量淘汰被逐出），
// K 同键重试返回既有任务 K，服务重启恰好派发一次。不可读 fixture 使用目录
// 占位（权限无关，特权 runner 同样成立）。
func TestJobIdempotencyEvictProtectsRetainedTerminalJobs(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)
	dir := filepath.Join(srv.cfg.DataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 不可读映射数量：占满上限减去 K/L 终态 + 10 执行中 keyed 任务。
	unreadable := jobsIdempotencyMaxEntries - 12
	// 终态任务文档以目录占位制造确定性读取失败（EISDIR，权限无关）。
	for i := 0; i < unreadable; i++ {
		if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("job_job_u%d.json", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := newJobStore(srv.cfg.DataDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.jobManager.store = st
	for i := 0; i < unreadable; i++ {
		if !st.JobUnreadable(fmt.Sprintf("job_u%d", i)) {
			t.Fatalf("unreadable fixture job_u%d not registered", i)
		}
	}

	// 持久化不可读幂等映射（指向不可读任务）并重启对账加载。
	var sb strings.Builder
	sb.WriteString("{")
	for i := 0; i < unreadable; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `"admin|u%d":{"body_hash":"h","job_id":"job_u%d","principal":"admin|u%d","created_at_unix":%d}`, i, i, i, i+1)
	}
	sb.WriteString("}")
	if err := os.WriteFile(srv.jobsIdemPath(), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.jobsIdemMu.Lock()
	srv.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
	srv.jobsIdemLoadFailed = false
	srv.jobsIdemMu.Unlock()
	srv.jobsIdemLoad()
	srv.jobsIdemMu.Lock()
	if len(srv.jobsIdempotency) != unreadable {
		t.Fatalf("expected %d preserved unreadable mappings, got %d", unreadable, len(srv.jobsIdempotency))
	}
	srv.jobsIdemMu.Unlock()

	acctID, ok := srv.cfg.ConsoleAuth.userAccountID("admin")
	if !ok || acctID == "" {
		t.Fatal("admin account id missing")
	}
	mapKey := "acc:" + acctID + "|k-restart"

	// 提交 K（service restart，key k-restart）并等待其进入终态（文档保留）。
	resp, rawK := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var outK struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawK), &outK); err != nil {
		t.Fatal(err)
	}
	jobK := waitForJobTerminal(t, srv, outK.Job.ID).ID
	if jobK == "" {
		t.Fatalf("K job missing: %s", rawK)
	}

	// 提交 L（创建时间晚于 K）并等待终态（文档保留）。
	resp, rawL := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "k-extra")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var outL struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawL), &outL); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, outL.Job.ID)

	// 阻塞执行器，提交 10 个执行中 keyed 任务（不可读 + K + L + 10 恰好占满上限）。
	exec.block = make(chan struct{})
	for i := 0; i < 10; i++ {
		resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", fmt.Sprintf("k-e%d", i))
		patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	}
	srv.jobsIdemMu.Lock()
	nMap := len(srv.jobsIdempotency)
	srv.jobsIdemMu.Unlock()
	if nMap != jobsIdempotencyMaxEntries {
		t.Fatalf("expected %d mappings before N admission, got %d", jobsIdempotencyMaxEntries, nMap)
	}

	// 第 13 个 keyed 准入 N：全部受保护（不可读 + K/L 保留文档 + 10 执行中）
	// → fail-closed 503，K/L 映射存活，不派发任务。
	before := len(st.List())
	resp, _ = patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", "k-n")
	patRequireCode(t, resp.StatusCode, http.StatusServiceUnavailable)
	if got := len(st.List()); got != before {
		t.Fatalf("fail-closed admission must not dispatch job: %d != %d", got, before)
	}
	srv.jobsIdemMu.Lock()
	e, kOK := srv.jobsIdempotency[mapKey]
	nMap = len(srv.jobsIdempotency)
	srv.jobsIdemMu.Unlock()
	if !kOK || e.JobID != jobK {
		t.Fatalf("completed restart mapping K must survive capacity eviction: %+v", e)
	}
	if nMap != jobsIdempotencyMaxEntries {
		t.Fatalf("expected %d entries after fail-closed admission, got %d", jobsIdempotencyMaxEntries, nMap)
	}

	// K 同键重试：返回既有任务 K，服务重启恰好派发一次。
	resp, rawRetry := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", jobsTestIdemBody, admin, "Idempotency-Key", "k-restart")
	patRequireCode(t, resp.StatusCode, http.StatusAccepted)
	var outRetry struct {
		Job BatchJob `json:"job"`
	}
	if err := json.Unmarshal([]byte(rawRetry), &outRetry); err != nil {
		t.Fatal(err)
	}
	if outRetry.Job.ID != jobK {
		t.Fatalf("K retry must return existing job %s, got %s", jobK, rawRetry)
	}
	jobs := st.List()
	if len(jobs) != 12 {
		t.Fatalf("expected 12 jobs, got %d", len(jobs))
	}
	restarts := 0
	for _, j := range jobs {
		if j.Type == JobServiceControl {
			restarts++
		}
	}
	if restarts != 1 {
		t.Fatalf("duplicate service restart dispatched: %d", restarts)
	}
}

// TestJobIdempotencyHealthySteadyState500TerminalPlus16Active 验证 R13-P1-02
// 健康稳态：500 个健康完成的 keyed 任务（终态文档保留、映射受保护）+ 16 个并发
// 活跃 keyed 任务 + 排队 keyed 任务，映射总量 556 远低于 jobsIdempotencyMaxEntries
// （≥ 500+16+100=616），全部 keyed 准入 202，绝不 503。旧上限 512 < 616 时，
// 500 个终态 keyed 任务完成后仅 13 个并发 keyed 任务即触发容量耗尽 fail-closed。
func TestJobIdempotencyHealthySteadyState500TerminalPlus16Active(t *testing.T) {
	exec := newJobTestExecutor()
	srv, ts, admin := jobHTTPTestServer(t, exec)

	submitKeyed := func(key string) string {
		t.Helper()
		resp, raw := patDoJSONBodyHeader(t, ts, http.MethodPost, "/api/v1/jobs", `{"type":"hardware_snapshot","group":"prod"}`, admin, "Idempotency-Key", key)
		patRequireCode(t, resp.StatusCode, http.StatusAccepted)
		var out struct {
			Job BatchJob `json:"job"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		if out.Job.ID == "" {
			t.Fatalf("keyed admission %s returned no job: %s", key, raw)
		}
		return out.Job.ID
	}

	// 500 个健康完成的 keyed 任务：逐个提交并等待终态（文档全部在保留期内）。
	for i := 0; i < jobsRetentionTerminal; i++ {
		waitForJobTerminal(t, srv, submitKeyed(fmt.Sprintf("k-t%d", i)))
	}

	// 阻塞执行器：提交 16 个活跃 keyed 任务（占满活跃上限）+ 40 个排队 keyed 任务。
	exec.block = make(chan struct{})
	queued := 40
	for i := 0; i < jobsMaxActiveJobs+queued; i++ {
		submitKeyed(fmt.Sprintf("k-a%d", i))
	}

	// 等待 16 个活跃任务全部 running、其余 queued。
	deadline := time.Now().Add(30 * time.Second)
	running, queuedCount := 0, 0
	for time.Now().Before(deadline) {
		running, queuedCount = 0, 0
		for _, j := range srv.jobManager.store.List() {
			switch j.Status {
			case JobStatusRunning:
				running++
			case JobStatusQueued:
				queuedCount++
			}
		}
		if running == jobsMaxActiveJobs && queuedCount == queued {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if running != jobsMaxActiveJobs || queuedCount != queued {
		t.Fatalf("expected %d running + %d queued, got %d running + %d queued", jobsMaxActiveJobs, queued, running, queuedCount)
	}

	// 映射总量 = 500 终态 + 16 活跃 + 40 排队，全部准入且未超上限（绝不 503）。
	want := jobsRetentionTerminal + jobsMaxActiveJobs + queued
	srv.jobsIdemMu.Lock()
	nMap := len(srv.jobsIdempotency)
	srv.jobsIdemMu.Unlock()
	if nMap != want {
		t.Fatalf("expected %d mappings, got %d", want, nMap)
	}
	if nMap > jobsIdempotencyMaxEntries {
		t.Fatalf("healthy steady state mappings %d exceed cap %d", nMap, jobsIdempotencyMaxEntries)
	}
	if got := len(srv.jobManager.store.List()); got != want {
		t.Fatalf("expected %d jobs in store, got %d", want, got)
	}
}
