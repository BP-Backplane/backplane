package master

import (
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// TestJobShutdownConcurrentSubmitCancelClose 验证并发 提交/取消/关闭 不产生
// WaitGroup 竞态，且关闭后所有任务均为终态（go test -race 下运行）。
func TestJobShutdownConcurrentSubmitCancelClose(t *testing.T) {
	exec := newJobTestExecutor()
	srv := jobTestServerWithNodes(t, exec,
		NodeRecord{ID: "s1", Status: graph.StatusOnline, Meta: NodeMeta{Group: "shut"}},
		NodeRecord{ID: "s2", Status: graph.StatusOnline, Meta: NodeMeta{Group: "shut"}})
	results := []JobNodeResult{{NodeID: "s1"}, {NodeID: "s2"}}
	mk := func(i int) BatchJob {
		rs := append([]JobNodeResult(nil), results...)
		j := BatchJob{ID: "shut" + itoa(i), Type: JobHardwareSnapshot, Group: "shut", Status: JobStatusQueued,
			CreatedAtUnix: time.Now().Unix(), Concurrency: 2, TimeoutSec: 10, Results: rs}
		recomputeJobProgress(&j)
		return j
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = srv.jobManager.Submit(mk(i), jobAuthMeta{Actor: "admin"})
		}(i)
	}
	for i := range 10 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(i) * time.Millisecond)
			_, _ = srv.jobManager.Cancel("shut" + itoa(i%20))
		}(i)
	}
	wg.Wait()
	srv.jobManager.Shutdown()
	// 关闭后全部任务终态。
	for _, job := range srv.jobManager.store.List() {
		if !isJobTerminalStatus(job.Status) {
			t.Fatalf("job %s not terminal after shutdown: %s", job.ID, job.Status)
		}
	}
}
