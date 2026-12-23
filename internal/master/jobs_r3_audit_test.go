// jobs_r3_audit_test.go — 任务审计回归（P1-13/P1-16：终态/变更审计去重、待恢复审计队列、时间戳保留）。
// 自 jobs_r3_test.go 纯结构拆分，测试与断言未改动。

package master

import (
	"context"
	"encoding/json"
	"errors"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestJobAuditRecordDedupByID 验证 P1-13/P1-16：携带相同 ID 的重复 Record
// 幂等（重试/重启对账绝不重复追加）。
func TestJobAuditRecordDedupByID(t *testing.T) {
	srv, _ := alertTestServer(t)
	st := srv.readAuditStore()
	ev := AuditEvent{ID: "job_dedup_1", TimestampUnix: 100, Category: AuditCategoryOperations,
		Action: "job_final_x", Target: "job_dedup", Status: AuditStatusSuccess, Summary: "dedup"}
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	if err := st.Record(ev); err != nil {
		t.Fatal(err)
	}
	q := st.Query(AuditQueryFilter{Q: "dedup", Limit: 10})
	if q.Total != 1 {
		t.Fatalf("duplicate ID must be deduped, got %d events", q.Total)
	}
}

// ---------------- P1-16：变更审计分类 + 待恢复审计队列 ----------------

// TestJobMutationAuditOutcomeRejected 验证 P1-16：Agent 明确拒绝记 rejected，
// 绝非歧义/确定失败混淆。
func TestJobMutationAuditOutcomeRejected(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: false, Error: "unit not found"}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mar"}})
	j := BatchJob{ID: "job_mar", Type: JobServiceControl, Group: "mar", Status: JobStatusQueued,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, "job_mar")
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 10})
	var outcome string
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			outcome = ev.Detail["outcome"]
		}
	}
	if !strings.Contains(outcome, "rejected") {
		t.Fatalf("agent rejection must be classified rejected, got %q", outcome)
	}
}

// TestJobMutationAuditPendingQueue 验证 P1-16：变更审计落盘失败进入待恢复
// 队列，恢复重试成功后恰好记录一次（确定性 ID 去重）。R6 强化：n2 门控使
// 任务保持 running（终态审计绝不发生），n1 的变更审计内联重试全部失败进入
// 恢复队列——直接读审计文件证明是恢复队列（而非内联重试/终态审计写入）
// 交付了事件。
func TestJobMutationAuditPendingQueue(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	gate := &mpqGateExec{jobTestExecutor: exec, n2: make(chan struct{})}
	srv := jobTestServerWithNodes(t, gate,
		NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mpq"}},
		NodeRecord{ID: "n2", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mpq"}})
	setRecoveryInterval(srv.jobManager, 20*time.Millisecond)
	st := srv.readAuditStore()
	var calls int64
	auditPath := filepath.Join(srv.cfg.DataDir, "audit_log.json")
	st.persistEventsFn = func(events []AuditEvent) error {
		// 前 3 次失败 = n1 变更审计的全部内联重试（jobsSaveRetries）。
		if atomic.AddInt64(&calls, 1) <= 3 {
			return errors.New("audit disk full")
		}
		// 成功后真实落盘：恢复队列重试与磁盘文件可直接验证。
		raw, err := json.MarshalIndent(events, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(auditPath, raw)
	}
	j := BatchJob{ID: "job_mpq", Type: JobServiceControl, Group: "mpq", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}, {NodeID: "n2", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	// n1 完成且变更审计内联重试全部失败（进入恢复队列）；n2 门控阻塞（任务
	// 保持 running，终态审计绝不发生）。恢复队列重试成功后 n1 变更事件落盘。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(auditPath)
		if err == nil {
			text := string(raw)
			if strings.Contains(text, "jsm_job_mpq_n1") && !strings.Contains(text, "jfa_") {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(raw), "jsm_job_mpq_n1") || strings.Contains(string(raw), "jfa_") {
		t.Fatalf("recovery queue must persist mutation audit before any final audit: err=%v raw=%s", err, string(raw))
	}
	// 放开 n2：任务终态，终态审计独立补记（恰好一次）；n2 变更审计内联成功。
	close(gate.n2)
	waitForJobTerminal(t, srv, "job_mpq")
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err = os.ReadFile(auditPath)
		if err == nil && strings.Contains(string(raw), "jfa_job_mpq") {
			var persisted []AuditEvent
			if json.Unmarshal(raw, &persisted) == nil {
				n1, n2, finals := 0, 0, 0
				for _, ev := range persisted {
					switch ev.ID {
					case "jsm_job_mpq_n1":
						n1++
					case "jsm_job_mpq_n2":
						n2++
					case "jfa_job_mpq":
						finals++
					}
				}
				if n1 == 1 && n2 == 1 && finals == 1 {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation/final audit never converged exactly once on disk")
}

// mpqGateExec 仅门控 n2 节点执行（n1 立即完成），供 TestJobMutationAuditPendingQueue
// 制造「n1 变更审计已入恢复队列、任务尚未终态」的确定性窗口。
type mpqGateExec struct {
	*jobTestExecutor
	n2 chan struct{}
}

func (g *mpqGateExec) ExecuteCommand(ctx context.Context, nodeID string, req protocol.CommandRequest) (*protocol.CommandResponse, error) {
	if nodeID == "n2" {
		select {
		case <-g.n2:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return g.jobTestExecutor.ExecuteCommand(ctx, nodeID, req)
}

// TestJobMutationAuditUndeliveredNoCompletionMark 验证 P1-16（A，R7）：节点
// 变更审计未持久化交付（内联重试全部失败进入恢复队列）时，任务文档绝不标记
// MutationAudited；恢复队列交付后由周期对账收敛完成标记（崩溃-恢复序列）。
func TestJobMutationAuditUndeliveredNoCompletionMark(t *testing.T) {
	exec := newJobTestExecutor()
	exec.resp["n1"] = &protocol.CommandResponse{OK: true, Data: map[string]any{"state": "active"}}
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "n1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "mad"}})
	setRecoveryInterval(srv.jobManager, 20*time.Millisecond)
	st := srv.readAuditStore()
	var failAudit atomic.Bool
	failAudit.Store(true)
	auditPath := filepath.Join(srv.cfg.DataDir, "audit_log.json")
	st.persistEventsFn = func(events []AuditEvent) error {
		if failAudit.Load() {
			return errors.New("audit disk full")
		}
		// 成功后真实落盘：磁盘文件可直接验证恢复队列交付。
		raw, err := json.MarshalIndent(events, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(auditPath, raw)
	}
	j := BatchJob{ID: "job_mad", Type: JobServiceControl, Group: "mad", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	waitForJobTerminal(t, srv, "job_mad")
	jobPath := filepath.Join(srv.cfg.DataDir, "jobs", "job_job_mad.json")
	readDoc := func() jobStoreDoc {
		raw, err := os.ReadFile(jobPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc jobStoreDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	// 崩溃序列：终态文档已提交，但变更审计从未交付——完成标记必须缺席，
	// 审计文件绝不落盘（Record 失败时事件仅存内存）。
	doc := readDoc()
	if doc.MutationAudited {
		t.Fatalf("undelivered mutation audit must not mark completion: %+v", doc)
	}
	if raw, err := os.ReadFile(auditPath); err == nil && (strings.Contains(string(raw), "jsm_job_mad_n1") || strings.Contains(string(raw), "jfa_job_mad")) {
		t.Fatalf("no audit event may be durable while audit store fails: %s", raw)
	}
	// 审计存储恢复：恢复队列交付 jsm，周期对账收敛完成标记。
	failAudit.Store(false)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if readDoc().MutationAudited {
			raw, err := os.ReadFile(auditPath)
			if err != nil {
				t.Fatal(err)
			}
			var persisted []AuditEvent
			if json.Unmarshal(raw, &persisted) == nil {
				var jsm, jfa int
				for _, ev := range persisted {
					switch ev.ID {
					case "jsm_job_mad_n1":
						jsm++
					case "jfa_job_mad":
						jfa++
					}
				}
				if jsm == 1 && jfa == 1 {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation audit completion never converged after audit store recovery")
}

// TestJobServiceControlPreDispatchOfflineAudited 验证 P1-16（B，R7）：派发前
// 结束的离线节点同样计入变更审计（pre_dispatch_failed），完成标记正常收敛。
func TestJobServiceControlPreDispatchOfflineAudited(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec, NodeRecord{ID: "off1", Status: graph.StatusOffline, Meta: NodeMeta{Group: "pdo"}})
	j := BatchJob{ID: "job_pdo", Type: JobServiceControl, Group: "pdo", Status: JobStatusQueued,
		CreatedBy: "admin", CreatedAtUnix: time.Now().Unix(), Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "off1", Status: JobNodePending}}}
	recomputeJobProgress(&j)
	if err := srv.jobManager.Submit(j, jobAuthMeta{Actor: "admin", AuthMethod: "cookie", AccountID: mustAccountIDOf(t, srv, "admin")}); err != nil {
		t.Fatal(err)
	}
	final := waitForJobTerminal(t, srv, "job_pdo")
	if final.Results[0].Status != JobNodeOffline || final.Results[0].ErrorCode != "offline" {
		t.Fatalf("offline node must be recorded offline: %+v", final.Results[0])
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "x.service", Limit: 10})
	var outcome, op string
	var auditTS int64
	for _, ev := range q.Events {
		if ev.Action == "job_service_mutation" {
			outcome, op, auditTS = ev.Detail["outcome"], ev.Detail["operation"], ev.TimestampUnix
		}
	}
	if !strings.Contains(outcome, "pre_dispatch_failed") || op != "restart" {
		t.Fatalf("pre-dispatch offline node must audit pre_dispatch_failed: outcome=%q op=%q", outcome, op)
	}
	// R11-P2-02：变更审计时间戳复用落盘前盖章的节点完成时间戳（绝不晚于它）。
	if auditTS != final.Results[0].FinishedAtUnix {
		t.Fatalf("mutation audit timestamp must equal persisted node completion timestamp: audit=%d node=%d", auditTS, final.Results[0].FinishedAtUnix)
	}
	// 审计内联持久化交付：完成标记收敛。
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(srv.cfg.DataDir, "jobs", "job_job_pdo.json"))
		if err == nil {
			var doc jobStoreDoc
			if json.Unmarshal(raw, &doc) == nil && doc.MutationAudited {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("mutation completion mark never converged for pre-dispatch offline job")
}

// TestJobRetentionProtectsOutstandingMutationAudit 验证 P1-16（C，R7）：
// FinalAudited=true 且 MutationAudited=false 的服务任务受保留清理保护；
// 完成标记收敛后才参与清理。
func TestJobRetentionProtectsOutstandingMutationAudit(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now()
	st.mu.Lock()
	st.nowFn = func() time.Time { return now }
	st.mu.Unlock()
	old := BatchJob{ID: "job_mprot", Type: JobServiceControl, Group: "g", Status: JobStatusSucceeded,
		CreatedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(), FinishedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(),
		Concurrency: 1, TimeoutSec: 10,
		Params:  JobParams{Unit: "x.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded, FinishedAtUnix: now.Add(-40 * 24 * time.Hour).Unix()}}}
	recomputeJobProgress(&old)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: old, Auth: jobAuthMeta{}, FinalAudited: true}); err != nil {
		t.Fatal(err)
	}
	st.EnforceRetention()
	if _, ok := st.Get("job_mprot"); !ok {
		t.Fatal("outstanding mutation audit obligation must survive retention")
	}
	if err := st.MarkMutationAudited("job_mprot"); err != nil {
		t.Fatal(err)
	}
	st.EnforceRetention()
	if _, ok := st.Get("job_mprot"); ok {
		t.Fatal("mutation-audited job must be retention-eligible")
	}
}

// TestJobMutationAuditPreservesFinishedTimestamp 验证 P1-16（D，R7）：历史
// 重建保留原始节点完成时间戳（绝不冒充重建时刻）。
func TestJobMutationAuditPreservesFinishedTimestamp(t *testing.T) {
	srv, _ := alertTestServer(t)
	job := BatchJob{ID: "job_mts", Type: JobServiceControl, Params: JobParams{Unit: "x.service", Operation: "restart"}}
	res := JobNodeResult{NodeID: "n1", Status: JobNodeSucceeded, FinishedAtUnix: 1234567,
		Data: &JobNodeData{Service: &JobServiceData{Outcome: "confirmed", Confirmed: true}}}
	if !srv.jobManager.auditJobNodeMutation(jobAuthMeta{Actor: "admin"}, job, res) {
		t.Fatal("audit must persist durably")
	}
	st := srv.readAuditStore()
	q := st.Query(AuditQueryFilter{Q: "job_mts", Limit: 10})
	var found bool
	for _, ev := range q.Events {
		if ev.ID == "jsm_job_mts_n1" {
			found = true
			if ev.TimestampUnix != 1234567 {
				t.Fatalf("audit timestamp must preserve node finish time, got %d", ev.TimestampUnix)
			}
		}
	}
	if !found {
		t.Fatal("mutation audit event missing")
	}
}
