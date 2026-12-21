package master

// server_jobs.go — 任务中心 HTTP 处理器（规格 3.4）。
//
// POST /api/v1/jobs                 创建并持久化任务，回 202
// GET  /api/v1/jobs                 任务摘要列表
// GET  /api/v1/jobs/{id}            元数据、进度与节点摘要
// GET  /api/v1/jobs/{id}/nodes/{nid} 单节点输出
// POST /api/v1/jobs/{id}/cancel     请求取消
// GET  /api/v1/jobs/{id}/export     JSON / CSV 导出
//
// 全部响应出口共用同一授权感知投影（P0-03）：jobsResolveAccess 归属裁决 +
// 当前作用域结果过滤 + 进度重算（jobsFilterResultsByScope）。
//
// Idempotency-Key（P1-11）：原子预留（先占位后提交），绑定发起主体与规范化
// 请求体（结构化字段归一后哈希，字段顺序/空白差异不产生新任务）；映射持久化
// 到 <DataDir>/jobs/idempotency.json 并有界保留（超出上限淘汰最旧）。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// jobsIdempotencyEntry 绑定 Idempotency-Key 到发起主体与规范化请求体。
// 预留生命周期显式化（P1-11）：InFlight 表示提交仍在进行（ReservationToken
// 标识本次预留所有权）；淘汰/重建/回滚全部以这两个字段为准，绝不以 JobID
// 是否为空判断在途状态（新路径的在途预留已预分配 JobID）。
type jobsIdempotencyEntry struct {
	BodyHash         string `json:"body_hash"`
	JobID            string `json:"job_id,omitempty"`
	Principal        string `json:"principal"`
	CreatedAtUnix    int64  `json:"created_at_unix"`
	InFlight         bool   `json:"in_flight,omitempty"`
	ReservationToken string `json:"reservation_token,omitempty"`
}

// jobsIdempotencyMaxEntries 是有界保留上限（超出淘汰最旧条目）。
// R13-P1-02：必须覆盖健康集群可同时保留的 keyed 任务总量——终态保留
// （jobsRetentionTerminal=500）+ 活跃（jobsMaxActiveJobs=16）+ 排队
// （jobsQueueCapacity=100）= 616，且这些映射全部受保护（任务文档仍在存储）
// 绝不淘汰。旧上限 512 < 616：500 个终态 keyed 任务完成后，仅 13 个并发
// keyed 任务（16 活跃 + 100 排队范围内）即触发容量耗尽 fail-closed 503。
// 加 512 余量覆盖不可读/审计待决映射的额外占用。
const jobsIdempotencyMaxEntries = jobsRetentionTerminal + jobsMaxActiveJobs + jobsQueueCapacity + 512

// jobsCanonicalRequest 是规范化请求表示：字段序固定、字符串归一，
// 语义相同的请求（键序/空白差异）哈希一致。
type jobsCanonicalRequest struct {
	Type        string    `json:"type"`
	Group       string    `json:"group"`
	Concurrency int       `json:"concurrency,omitempty"`
	TimeoutSec  int       `json:"timeout_sec,omitempty"`
	Params      JobParams `json:"params,omitempty"`
	Confirm     bool      `json:"confirm,omitempty"`
}

func newJobID() string {
	hex, err := randomHex(8)
	if err != nil {
		return fmt.Sprintf("job_%d", time.Now().UnixNano())
	}
	return "job_" + hex
}

// jobsIdemPath 返回 Idempotency 映射的持久化文件路径。
func (s *Server) jobsIdemPath() string {
	return filepath.Join(s.cfg.DataDir, "jobs", "idempotency.json")
}

// jobsIdemLoad 启动时加载持久化的 Idempotency 映射。R13-P1-02：区分文件缺失
// （干净首启，非降级）与瞬时读取/解码失败（降级）：降级期间幂等键准入
// fail-closed（503），持久化拒绝覆盖磁盘映射，同键重试绝不派发重复变更任务。
// 启动对账（P1-11）：JobID 为空的在途预留无法恢复对应任务，直接丢弃；
// JobID 对应任务已不在存储（保留清理淘汰/从未创建）的条目同样丢弃，
// 同键请求将重建；任务文档存在但启动读取失败（瞬时 I/O/权限）的条目保留
// 映射（幂等义务不丢），重放对不确定 JobID fail-closed。R5-P2-01：任务文档
// 仍存在的崩溃残留在途预留对账为完成映射——InFlight 是崩溃前的过期状态，
// 保留会使重放无限 409 且排除出淘汰。
func (s *Server) jobsIdemLoad() {
	s.jobsIdemApplyLocked(s.jobsIdemRead(), !s.jobsIdemFileMissing())
}

// jobsIdemFileMissing 报告幂等映射文件是否确认缺失（os.IsNotExist）。
func (s *Server) jobsIdemFileMissing() bool {
	_, err := os.Stat(s.jobsIdemPath())
	return err != nil && os.IsNotExist(err)
}

// jobsIdemRead 读取并对账幂等映射，返回可对账的条目；读取或解码失败返回 nil
// （调用方按降级处理）。任务文档启动读取失败（JobStore.unreadable）的条目保留。
func (s *Server) jobsIdemRead() map[string]jobsIdempotencyEntry {
	raw, err := os.ReadFile(s.jobsIdemPath())
	if err != nil {
		if !os.IsNotExist(err) {
			s.logger.Printf("warning: Idempotency 映射读取失败（降级，暂停幂等键准入）: %v", err)
		}
		return nil
	}
	var entries map[string]jobsIdempotencyEntry
	if json.Unmarshal(raw, &entries) != nil {
		s.logger.Printf("warning: Idempotency 映射解码失败（降级，暂停幂等键准入）: %s", s.jobsIdemPath())
		return nil
	}
	out := make(map[string]jobsIdempotencyEntry, len(entries))
	for k, v := range entries {
		if v.JobID == "" {
			continue
		}
		if s.jobManager != nil {
			if _, ok := s.jobManager.store.Get(v.JobID); !ok {
				if s.jobManager.store.JobUnreadable(v.JobID) {
					// R13-P1-02：文档存在但启动读取失败——保留映射（含崩溃残留
					// 在途状态原样），重放对不确定 JobID fail-closed。
					out[k] = v
					continue
				}
				continue
			}
			if v.InFlight {
				v.InFlight = false
				v.ReservationToken = ""
			}
		}
		out[k] = v
	}
	return out
}

// jobsIdemApplyLocked 应用加载结果（调用方持有 jobsIdemMu）：entries 非 nil 时
// 整体替换内存映射；nil 表示读取/解码失败，置降级标志且绝不清空既有内存映射。
func (s *Server) jobsIdemApplyLocked(entries map[string]jobsIdempotencyEntry, degrade bool) {
	if entries != nil {
		s.jobsIdempotency = entries
		s.jobsIdemLoadFailed = false
		return
	}
	if degrade {
		if s.jobsIdempotency == nil {
			s.jobsIdempotency = make(map[string]jobsIdempotencyEntry)
		}
		s.jobsIdemLoadFailed = true
	}
}

// jobsIdemEvictLocked 有界保留：超出上限时淘汰 CreatedAtUnix 最旧条目；
// 在途预留（InFlight，无论是否已预分配 JobID）绝不淘汰（P1-11）；指向不可读
// 任务文档的映射同样绝不淘汰（R13-P1-02 反例 C：容量压力下的不确定映射一旦
// 被淘汰，同键重放会重建重复变更任务）；指向存储中仍保留任务文档（终态或非
// 终态）的映射绝不淘汰（R13-P1-02 反例 D/E：保留期内变更任务的映射一旦被淘汰，
// 同键重放会派发重复变更任务）。仅任务文档已被保留清理移除的映射可淘汰；
// 可淘汰条目不足以使映射回到上限时返回 false，调用方必须 fail-closed 拒绝
// 本次准入。调用方持有 jobsIdemMu。
func (s *Server) jobsIdemEvictLocked() bool {
	if len(s.jobsIdempotency) <= jobsIdempotencyMaxEntries {
		return true
	}
	type kv struct {
		key string
		at  int64
	}
	all := make([]kv, 0, len(s.jobsIdempotency))
	for k, v := range s.jobsIdempotency {
		if v.InFlight {
			continue
		}
		if s.jobManager != nil {
			if s.jobManager.store.JobUnreadable(v.JobID) {
				continue
			}
			// R13-P1-02 反例 D/E：任务文档仍在存储（保留期内，终态或非终态）
			// 的映射受保护。
			if _, ok := s.jobManager.store.Get(v.JobID); ok {
				continue
			}
		}
		all = append(all, kv{k, v.CreatedAtUnix})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].at != all[j].at {
			return all[i].at < all[j].at
		}
		return all[i].key < all[j].key
	})
	need := len(s.jobsIdempotency) - jobsIdempotencyMaxEntries
	if len(all) < need {
		return false
	}
	for _, item := range all[:need] {
		delete(s.jobsIdempotency, item.key)
	}
	return true
}

// jobsIdemPersistLocked 持久化映射，返回持久化错误（P1-11：绝不丢弃）。
// R13-P1-02：启动加载降级期间拒绝覆盖磁盘映射（内存映射不权威，绝不以部分
// 映射替换历史文件）。调用方持有 jobsIdemMu。
func (s *Server) jobsIdemPersistLocked() error {
	if s.jobsIdemLoadFailed {
		return fmt.Errorf("Idempotency 映射启动加载失败，拒绝覆盖 %s", s.jobsIdemPath())
	}
	raw, err := json.Marshal(s.jobsIdempotency)
	if err != nil {
		return err
	}
	path := s.jobsIdemPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(path, raw)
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

	// Idempotency-Key（P1-11）：原子预留（先占位后提交），绑定发起主体与规范化
	// 请求体。任务 ID 在预留持久化之前分配并随预留落盘：任务创建与映射关联
	// 可跨崩溃对账。预留生命周期显式化：InFlight + ReservationToken 标识在途
	// 所有权；在途预留绝不被淘汰/重建/回滚；重放等待对应任务进入存储，等待
	// 超时后仍在途的预留返回 409（绝不删除活跃预留）。
	// P0-01：Cookie 主体的幂等键绑定账号生成身份（账号删除重建不继承预留）；
	// 账号记录缺失生成身份时 fail-closed（与归属裁决/执行复核同一契约）。
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	idemMapKey := user.Username
	if cred == nil {
		if user.AccountID == "" {
			writeJSONError(w, http.StatusForbidden, "账号缺少生成身份，无法建立幂等所有权")
			return
		}
		idemMapKey = "acc:" + user.AccountID
	} else {
		idemMapKey = "pat:" + cred.ID
	}
	idemMapKey += "|" + idemKey
	bodyHash := ""
	jobID := newJobID()
	reservationToken := ""
	if idemKey != "" {
		canon, _ := json.Marshal(jobsCanonicalRequest{
			Type: jobType, Group: group, Concurrency: concurrency, TimeoutSec: timeoutSec,
			Params:  JobParams{Unit: strings.TrimSpace(req.Params.Unit), Operation: strings.TrimSpace(req.Params.Operation), Manager: strings.ToLower(strings.TrimSpace(req.Params.Manager))},
			Confirm: req.Confirm,
		})
		sum := sha256.Sum256(canon)
		bodyHash = hex.EncodeToString(sum[:])
		s.jobsIdemMu.Lock()
		// R13-P1-02：启动加载降级（瞬时 I/O/解码失败）期间幂等键准入 fail-closed。
		// 存储可能已恢复：惰性重载，仍失败则 503，绝不以空/部分映射派发新任务。
		if s.jobsIdemLoadFailed {
			if entries := s.jobsIdemRead(); entries != nil {
				s.jobsIdemApplyLocked(entries, false)
			} else {
				s.jobsIdemMu.Unlock()
				writeJSONError(w, http.StatusServiceUnavailable, "Idempotency 映射未就绪（启动加载失败），请稍后重试")
				return
			}
		}
		entry, existing := s.jobsIdempotency[idemMapKey]
		if existing && entry.BodyHash != bodyHash {
			s.jobsIdemMu.Unlock()
			writeJSONError(w, http.StatusConflict, "Idempotency-Key 已绑定不同请求体")
			return
		}
		if existing && entry.JobID != "" {
			// R13-P1-02：对应任务文档启动读取失败（存在但不确定）：fail-closed，
			// 绝不重建同键新任务（否则已完成的变更可被重复派发）。
			if s.jobManager != nil && s.jobManager.store.JobUnreadable(entry.JobID) {
				s.jobsIdemMu.Unlock()
				writeJSONError(w, http.StatusServiceUnavailable, "任务文档读取失败，幂等状态未就绪，请稍后重试")
				return
			}
			// 重放：等待对应任务进入存储（创建可能仍在途，有界）。
			var job BatchJob
			var found bool
			deadline := time.Now().Add(jobsIdemWaitTimeout)
			for {
				job, found = s.jobManager.store.Get(entry.JobID)
				if found || time.Now().After(deadline) || time.Now().Unix()-entry.CreatedAtUnix >= int64(jobsIdemWaitTimeout.Seconds()) {
					break
				}
				s.jobsIdemMu.Unlock()
				time.Sleep(10 * time.Millisecond)
				s.jobsIdemMu.Lock()
			}
			if found {
				auth, _ := s.jobManager.store.GetAuth(entry.JobID)
				s.jobsIdemMu.Unlock()
				// P0-03：幂等重放响应同样走授权感知投影（归属裁决 + 作用域过滤 + 进度重算）。
				if projectJobResponse(&job, auth, user, cred, scope, s) {
					writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
					return
				}
				writeJSONError(w, http.StatusForbidden, "无权查看该任务")
				return
			}
			if entry.InFlight {
				// P1-11：提交仍在途（JobID 已预分配但任务尚未进入存储）：
				// 绝不删除活跃预留，返回可重试冲突。
				s.jobsIdemMu.Unlock()
				writeJSONError(w, http.StatusConflict, "Idempotency-Key 请求处理中，请稍后重试")
				return
			}
			// 既有任务已被保留清理淘汰或从未创建（完成态陈旧预留）：同键重建。
			delete(s.jobsIdempotency, idemMapKey)
		} else if existing {
			// 崩溃残留的空 JobID 预留（旧格式）：等待其完成（有界）。
			deadline := time.Now().Add(jobsIdemWaitTimeout)
			for entry.JobID == "" && time.Now().Before(deadline) {
				s.jobsIdemMu.Unlock()
				time.Sleep(10 * time.Millisecond)
				s.jobsIdemMu.Lock()
				e2, ok := s.jobsIdempotency[idemMapKey]
				if !ok {
					// 预留被淘汰：重新占位。
					entry = jobsIdempotencyEntry{BodyHash: bodyHash, Principal: idemMapKey, CreatedAtUnix: time.Now().Unix()}
					break
				}
				entry = e2
			}
			if entry.JobID == "" {
				s.jobsIdemMu.Unlock()
				writeJSONError(w, http.StatusConflict, "Idempotency-Key 请求处理中，请稍后重试")
				return
			}
		}
		token, err := randomHex(8)
		if err != nil {
			s.jobsIdemMu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, "分配 Idempotency-Key 预留令牌失败")
			return
		}
		reservationToken = token
		s.jobsIdempotency[idemMapKey] = jobsIdempotencyEntry{BodyHash: bodyHash, JobID: jobID, Principal: idemMapKey, CreatedAtUnix: time.Now().Unix(), InFlight: true, ReservationToken: token}
		if !s.jobsIdemEvictLocked() {
			// R13-P1-02 反例 C/D/E：容量不足且其余条目全部受保护（在途/不可读/
			// 保留任务文档映射）：fail-closed 回滚占位并 503，绝不以淘汰受保护
			// 映射换取准入。
			delete(s.jobsIdempotency, idemMapKey)
			s.jobsIdemMu.Unlock()
			writeJSONError(w, http.StatusServiceUnavailable, "Idempotency 映射容量不足（在途/不可读/保留任务映射受保护），请稍后重试")
			return
		}
		if err := s.jobsIdemPersistLocked(); err != nil {
			// P1-11：预留持久化失败回滚内存占位，同键可立即重试。
			delete(s.jobsIdempotency, idemMapKey)
			s.jobsIdemMu.Unlock()
			writeJSONError(w, http.StatusServiceUnavailable, "Idempotency-Key 预留持久化失败，请稍后重试")
			return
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
		ID:            jobID,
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
		if idemKey != "" {
			// 提交失败：仅当仍持有该预留（令牌匹配）时释放，允许同键重试。
			s.jobsIdemMu.Lock()
			if e, ok := s.jobsIdempotency[idemMapKey]; ok && e.ReservationToken == reservationToken {
				delete(s.jobsIdempotency, idemMapKey)
				_ = s.jobsIdemPersistLocked()
			}
			s.jobsIdemMu.Unlock()
		}
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if idemKey != "" {
		s.jobsIdemMu.Lock()
		if e, ok := s.jobsIdempotency[idemMapKey]; ok && e.ReservationToken == reservationToken {
			e.JobID = job.ID
			e.InFlight = false
			s.jobsIdempotency[idemMapKey] = e
		}
		if err := s.jobsIdemPersistLocked(); err != nil {
			s.logger.Printf("warning: Idempotency-Key 完成映射落盘失败: %v", err)
		}
		s.jobsIdemMu.Unlock()
	}
	s.auditRecord(r, AuditCategoryOperations, "job_create", "", job.ID, AuditStatusSuccess,
		fmt.Sprintf("创建任务 %s：%s @ %s（%d 台）", job.ID, job.Type, job.Group, len(results)), map[string]string{
			"job_type": job.Type, "group": job.Group, "targets": fmt.Sprint(len(results)),
		})
	// P0-03：创建响应与其余出口共用同一授权感知投影（归属裁决 + 作用域过滤 + 进度重算）。
	projectJobResponse(&job, auth, user, cred, scope, s)
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

// projectJobResponse 是所有成功响应的统一授权感知投影（P0-03）：接收落盘授权
// 元数据、当前主体与当前作用域，执行归属裁决（不可见返回 false）、当前作用域
// 结果过滤与进度重算。创建/重放/列表/详情/节点/取消/导出全部经由本函数。
func projectJobResponse(job *BatchJob, auth jobAuthMeta, user consoleUser, cred *apiToken, scope tokenPolicyScope, s *Server) bool {
	if jobsResolveAccess(auth, user, cred) == jobsAccessNone {
		return false
	}
	jobsFilterResultsByScope(job, scope, s)
	return true
}

func (s *Server) handleJobList(w http.ResponseWriter, r *http.Request) {
	user := requestConsoleUser(r)
	cred, _ := r.Context().Value(patCredentialKey{}).(*apiToken)
	scope := requestPATScope(r)
	jobs := s.jobManager.store.List()
	out := make([]BatchJob, 0, len(jobs))
	for _, job := range jobs {
		auth, ok := s.jobManager.store.GetAuth(job.ID)
		if !ok {
			continue
		}
		// P0-03：统一授权感知投影（归属裁决 + 作用域过滤 + 进度重算）。
		if !projectJobResponse(&job, auth, user, cred, scope, s) {
			continue
		}
		out = append(out, job)
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out, "count": len(out)})
}

// loadVisibleJob 是详情/节点/取消/导出共用的可见性入口：统一授权感知投影。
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
	if !projectJobResponse(&job, auth, user, cred, requestPATScope(r), s) {
		writeJSONError(w, http.StatusForbidden, "无权查看该任务")
		return BatchJob{}, jobAuthMeta{}, false
	}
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
	// 取消权限与可见性同源（提交者本人或管理员，P0-01 权威策略）。
	if jobsResolveAccess(auth, user, cred) == jobsAccessNone {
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
	// 取消响应同样走授权感知投影（P0-03：归属裁决 + 作用域过滤 + 进度重算）。
	projectJobResponse(&updated, auth, user, cred, requestPATScope(r), s)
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
