package master

// server_jobs.go — 任务中心 HTTP 处理器（规格 3.4）。
//
// POST /api/v1/jobs                 创建并持久化任务，回 202
// GET  /api/v1/jobs                 任务摘要列表
// GET  /api/v1/jobs/{id}            元数据、进度与节点摘要
// GET  /api/v1/jobs/{id}/nodes/{nid} 单节点输出
// POST /api/v1/jobs/{id}/cancel     请求取消
// GET  /api/v1/jobs/{id}/export     JSON / CSV 导出

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// jobsIdempotencyEntry 绑定 Idempotency-Key 到发起主体与规范化请求体。
type jobsIdempotencyEntry struct {
	bodyHash string
	jobID    string
}

func newJobID() string {
	hex, err := randomHex(8)
	if err != nil {
		return fmt.Sprintf("job_%d", time.Now().UnixNano())
	}
	return "job_" + hex
}

func (s *Server) handleJobCreate(w http.ResponseWriter, r *http.Request) {
	user := requestConsoleUser(r)
	cred, _ := r.Context().Value(patCredentialKey{}).(*apiToken)
	scope := requestPATScope(r)

	body, err := io.ReadAll(io.LimitReader(r.Body, jobsMaxRequestBody+1))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "读取请求体失败")
		return
	}
	if len(body) > jobsMaxRequestBody {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "请求体超过 16 KiB 上限")
		return
	}
	// 严格解析：单个 JSON 对象 + EOF（拒绝未知字段与重复 JSON 文档）。
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var req BatchJobCreateRequest
	var extra json.RawMessage
	if dec.Decode(&req) != nil || dec.Decode(&extra) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "任务创建请求格式无效")
		return
	}

	jobType := strings.TrimSpace(req.Type)
	group := strings.TrimSpace(req.Group)
	if group == "" {
		writeJSONError(w, http.StatusBadRequest, "必须指定节点分组")
		return
	}
	if len(group) > jobsMaxGroupLen {
		writeJSONError(w, http.StatusBadRequest, "分组名超过 128 字节上限")
		return
	}
	if denied, reason := jobsAuthDeny(user.Role, jobType, scope, cred); denied {
		writeJSONError(w, http.StatusForbidden, reason)
		return
	}
	if !jobsGroupAllowed(scope, group) {
		writeJSONError(w, http.StatusForbidden, "令牌权限策略不包含该节点分组")
		return
	}
	// 分组必须精确存在于现有分组（拒绝空分组与隐式全集群选择）。
	var targets []NodeRecord
	groupExists := false
	for _, node := range s.store.ListNodes() {
		if strings.TrimSpace(node.Meta.Group) == group {
			groupExists = true
			targets = append(targets, node)
		}
	}
	if !groupExists {
		writeJSONError(w, http.StatusBadRequest, "分组不存在或没有节点")
		return
	}
	targets = scope.filterNodes(targets)
	if len(targets) == 0 {
		writeJSONError(w, http.StatusBadRequest, "分组中没有节点")
		return
	}
	if len(targets) > jobsMaxTargets {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("目标节点超过 %d 台上限", jobsMaxTargets))
		return
	}
	concurrency := req.Concurrency
	if concurrency == 0 {
		concurrency = jobsDefaultConcurrency
	}
	if concurrency < jobsMinConcurrency || concurrency > jobsMaxConcurrency {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("并发度须在 %d-%d 之间", jobsMinConcurrency, jobsMaxConcurrency))
		return
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec == 0 {
		timeoutSec = jobsDefaultTimeoutSec
	}
	if timeoutSec < jobsMinTimeoutSec || timeoutSec > jobsMaxTimeoutSec {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("超时须在 %d-%d 秒之间", jobsMinTimeoutSec, jobsMaxTimeoutSec))
		return
	}
	if err := validateJobParams(jobType, req.Params); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if jobType == JobServiceControl {
		op := strings.TrimSpace(req.Params.Operation)
		if (op == "stop" || op == "restart") && !req.Confirm {
			writeJSONError(w, http.StatusBadRequest, "stop/restart 操作需要显式 confirm=true")
			return
		}
	}

	// Idempotency-Key（可选）：绑定发起主体与规范化请求体，重试返回既有任务。
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	idemEntryKey := user.Username + "|" + idemKey
	bodyHash := ""
	if idemKey != "" {
		sum := sha256.Sum256(body)
		bodyHash = hex.EncodeToString(sum[:])
		s.jobsIdemMu.Lock()
		entry, existing := s.jobsIdempotency[idemEntryKey]
		if existing && entry.bodyHash != bodyHash {
			s.jobsIdemMu.Unlock()
			writeJSONError(w, http.StatusConflict, "Idempotency-Key 已绑定不同请求体")
			return
		}
		if existing && entry.jobID != "" {
			if job, ok := s.jobManager.store.Get(entry.jobID); ok {
				s.jobsIdemMu.Unlock()
				writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
				return
			}
		}
		s.jobsIdemMu.Unlock()
	}

	results := make([]JobNodeResult, 0, len(targets))
	for _, node := range targets {
		name := strings.TrimSpace(node.Meta.Alias)
		if name == "" {
			name = node.Host.Hostname
		}
		results = append(results, JobNodeResult{NodeID: node.ID, Hostname: name, Status: JobNodePending})
	}
	job := BatchJob{
		ID:            newJobID(),
		Type:          jobType,
		Group:         group,
		Status:        JobStatusQueued,
		CreatedBy:     user.Username,
		CreatedAtUnix: time.Now().Unix(),
		Concurrency:   concurrency,
		TimeoutSec:    timeoutSec,
		Params:        JobParams{Unit: strings.TrimSpace(req.Params.Unit), Operation: strings.TrimSpace(req.Params.Operation), Manager: strings.ToLower(strings.TrimSpace(req.Params.Manager))},
		Results:       results,
	}
	recomputeJobProgress(&job)
	auth := jobsAuthFromRequest(user, cred, scope)
	if err := s.jobManager.Submit(job, auth); err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if idemKey != "" {
		s.jobsIdemMu.Lock()
		s.jobsIdempotency[idemEntryKey] = jobsIdempotencyEntry{bodyHash: bodyHash, jobID: job.ID}
		s.jobsIdemMu.Unlock()
	}
	s.auditRecord(r, AuditCategoryOperations, "job_create", "", job.ID, AuditStatusSuccess,
		fmt.Sprintf("创建任务 %s：%s @ %s（%d 台）", job.ID, job.Type, job.Group, len(results)), map[string]string{
			"job_type": job.Type, "group": job.Group, "targets": fmt.Sprint(len(results)),
		})
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleJobList(w http.ResponseWriter, r *http.Request) {
	user := requestConsoleUser(r)
	cred, _ := r.Context().Value(patCredentialKey{}).(*apiToken)
	scope := requestPATScope(r)
	jobs := s.jobManager.store.List()
	out := make([]BatchJob, 0, len(jobs))
	for _, job := range jobs {
		auth, ok := s.jobManager.store.GetAuth(job.ID)
		if !ok || !jobsCanViewJob(auth, user, cred) {
			continue
		}
		jobsFilterResultsByScope(&job, scope, s)
		out = append(out, job)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out, "count": len(out)})
}

func (s *Server) loadVisibleJob(w http.ResponseWriter, r *http.Request) (BatchJob, jobAuthMeta, bool) {
	id := r.PathValue("id")
	job, ok := s.jobManager.store.Get(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定任务")
		return BatchJob{}, jobAuthMeta{}, false
	}
	user := requestConsoleUser(r)
	cred, _ := r.Context().Value(patCredentialKey{}).(*apiToken)
	auth, _ := s.jobManager.store.GetAuth(id)
	if !jobsCanViewJob(auth, user, cred) {
		writeJSONError(w, http.StatusForbidden, "无权查看该任务")
		return BatchJob{}, jobAuthMeta{}, false
	}
	jobsFilterResultsByScope(&job, requestPATScope(r), s)
	return job, auth, true
}

func (s *Server) handleJobGet(w http.ResponseWriter, r *http.Request) {
	job, _, ok := s.loadVisibleJob(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleJobNodeGet(w http.ResponseWriter, r *http.Request) {
	job, _, ok := s.loadVisibleJob(w, r)
	if !ok {
		return
	}
	nodeID := r.PathValue("node_id")
	for _, res := range job.Results {
		if res.NodeID == nodeID {
			writeJSON(w, http.StatusOK, res)
			return
		}
	}
	writeJSONError(w, http.StatusNotFound, "任务中未找到该节点")
}

func (s *Server) handleJobCancel(w http.ResponseWriter, r *http.Request) {
	job, auth, ok := s.loadVisibleJob(w, r)
	if !ok {
		return
	}
	user := requestConsoleUser(r)
	cred, _ := r.Context().Value(patCredentialKey{}).(*apiToken)
	if !jobsCanCancelJob(auth, user, cred) {
		writeJSONError(w, http.StatusForbidden, "仅任务提交者或管理员可取消")
		return
	}
	if isJobTerminalStatus(job.Status) {
		writeJSONError(w, http.StatusConflict, "任务已结束，无法取消")
		return
	}
	updated, err := s.jobManager.Cancel(job.ID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "job_cancel", "", job.ID, AuditStatusSuccess,
		"请求取消任务 "+job.ID, map[string]string{"job_type": job.Type, "group": job.Group})
	writeJSON(w, http.StatusAccepted, map[string]any{"job": updated})
}

func (s *Server) handleJobExport(w http.ResponseWriter, r *http.Request) {
	job, _, ok := s.loadVisibleJob(w, r)
	if !ok {
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	switch format {
	case "json":
		raw, err := exportJobJSON(job)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "导出失败")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", "attachment; filename="+jobExportFilename(job, "json"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	case "csv":
		raw, err := exportJobCSV(job)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "导出失败")
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename="+jobExportFilename(job, "csv"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	default:
		writeJSONError(w, http.StatusBadRequest, "仅支持 format=json|csv")
	}
	s.auditRecord(r, AuditCategoryOperations, "job_export", "", job.ID, AuditStatusSuccess,
		"导出任务 "+job.ID+"（"+format+"）", map[string]string{"format": format})
}

// registerJobRoutes 注册任务中心路由（server.registerRoutes 调用）。
// 存储初始化失败（jobManager == nil）时全部降级为 503。
func (s *Server) registerJobRoutes() {
	wrap := func(fn func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s.jobManager == nil {
				writeJSONError(w, http.StatusServiceUnavailable, "任务中心存储不可用")
				return
			}
			fn(w, r)
		}
	}
	s.mux.HandleFunc("POST /api/v1/jobs", wrap(s.handleJobCreate))
	s.mux.HandleFunc("GET /api/v1/jobs", wrap(s.handleJobList))
	s.mux.HandleFunc("GET /api/v1/jobs/{id}", wrap(s.handleJobGet))
	s.mux.HandleFunc("GET /api/v1/jobs/{id}/nodes/{node_id}", wrap(s.handleJobNodeGet))
	s.mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", wrap(s.handleJobCancel))
	s.mux.HandleFunc("GET /api/v1/jobs/{id}/export", wrap(s.handleJobExport))
}

// jobTargetsOnlineCount 统计任务目标中在线节点数（创建预览用）。
func jobTargetsOnlineCount(job BatchJob, s *Server) int {
	n := 0
	for _, res := range job.Results {
		if rec, ok := s.store.GetNode(res.NodeID); ok && rec.Status == graph.StatusOnline {
			n++
		}
	}
	return n
}
