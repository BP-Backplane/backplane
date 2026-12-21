package master

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobStorePersistsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	running := BatchJob{
		ID: "job_run1", Type: JobServiceControl, Group: "prod", Status: JobStatusRunning,
		CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 30,
		Params:  JobParams{Unit: "vllm.service", Operation: "restart"},
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded}, {NodeID: "n2", Status: JobNodeRunning}},
	}
	recomputeJobProgress(&running)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: running, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	terminal := running
	terminal.ID = "job_done1"
	terminal.Status = JobStatusSucceeded
	terminal.Results[1].Status = JobNodeSucceeded
	recomputeJobProgress(&terminal)
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: terminal, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	got, ok := st2.Get("job_run1")
	if !ok {
		t.Fatal("running job not recovered")
	}
	if got.Status != JobStatusInterrupted {
		t.Fatalf("expected interrupted recovery, got %s", got.Status)
	}
	if got.Results[0].Status != JobNodeSucceeded || got.Results[1].Status != JobNodeInterrupted {
		t.Fatalf("bad recovered results: %+v", got.Results)
	}
	done, ok := st2.Get("job_done1")
	if !ok || done.Status != JobStatusSucceeded {
		t.Fatalf("terminal job not restored unchanged: %+v", done)
	}
}

func TestJobStoreCorruptFileIsolated(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	job := BatchJob{ID: "job_good", Type: JobHardwareSnapshot, Group: "g", Status: JobStatusSucceeded, CreatedAtUnix: time.Now().Unix()}
	if err := st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: job, Auth: jobAuthMeta{Actor: "admin"}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.WriteFile(filepath.Join(jobsDir, "job_bad.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	st2, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	if _, ok := st2.Get("job_good"); !ok {
		t.Fatal("healthy job lost after corrupt file")
	}
	if _, err := os.Stat(filepath.Join(jobsDir, "corrupt", "job_bad.json")); err != nil {
		t.Fatalf("corrupt file not quarantined: %v", err)
	}
}

func TestJobStoreRetention(t *testing.T) {
	dir := t.TempDir()
	st, err := newJobStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st.nowFn = func() time.Time { return now }
	// 过期终态任务（40 天前）。FinalAudited=true：审计对账完成的终态才参与
	// 保留清理（P1-13）。
	old := BatchJob{ID: "job_old", Type: JobPackageCheck, Group: "g", Status: JobStatusSucceeded,
		CreatedAtUnix: now.Add(-40 * 24 * time.Hour).Unix(), FinishedAtUnix: now.Add(-40 * 24 * time.Hour).Unix()}
	_ = st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: old, Auth: jobAuthMeta{}, FinalAudited: true})
	// 超量终态任务（501 条，全部 1 天前）。
	for i := 0; i < 501; i++ {
		j := BatchJob{ID: "job_n" + itoa(i), Type: JobPackageCheck, Group: "g", Status: JobStatusFailed,
			CreatedAtUnix: now.Add(-24 * time.Hour).Unix(), FinishedAtUnix: now.Add(-24 * time.Hour).Unix()}
		_ = st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: j, Auth: jobAuthMeta{}, FinalAudited: true})
	}
	// 活动任务（running）绝不清理。
	active := BatchJob{ID: "job_active", Type: JobAISnapshot, Group: "g", Status: JobStatusRunning, CreatedAtUnix: now.Add(-100 * 24 * time.Hour).Unix()}
	_ = st.Create(&jobStoreDoc{Version: jobsDocVersion, Job: active, Auth: jobAuthMeta{}})
	_ = st.Close()

	st2, _ := newJobStore(dir, nil)
	defer func() { _ = st2.Close() }()
	if _, ok := st2.Get("job_old"); ok {
		t.Fatal("expired terminal job not pruned")
	}
	active, ok := st2.Get("job_active")
	if !ok {
		t.Fatal("active job pruned by retention")
	}
	// 重启恢复：运行中任务标 interrupted（终态）。
	if active.Status != JobStatusInterrupted {
		t.Fatalf("active job recovery status %s", active.Status)
	}
	// 终态数量应被裁剪到上限 500（+1 = 恢复为 interrupted 的原活动任务）。
	terminals := 0
	named := 0
	for _, j := range st2.List() {
		if isJobTerminalStatus(j.Status) {
			terminals++
		}
		if strings.HasPrefix(j.ID, "job_n") {
			named++
		}
	}
	if named != jobsRetentionTerminal {
		t.Fatalf("pruned job_n count %d, want %d", named, jobsRetentionTerminal)
	}
	if terminals != jobsRetentionTerminal+1 {
		t.Fatalf("terminal jobs %d exceed retention %d", terminals, jobsRetentionTerminal+1)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
