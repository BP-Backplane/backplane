package master

import (
	"sync"
	"testing"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

// TestJobShutdownConcurrentSubmitCancelClose 验证并发 提交/取消/关闭 三波
// worker 真正同时运行（P1-12：绝不先等提交/取消排空再 Shutdown），不产生
// WaitGroup/map 竞态，且关闭后所有任务均为终态（go test -race 下运行）。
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
	// 提交与取消 worker 与 Shutdown 同时启动（start 门闩保证三波齐发）。
	start := make(chan struct{})
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_ = srv.jobManager.Submit(mk(i), jobAuthMeta{Actor: "admin"})
		}(i)
	}
	for i := range 10 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			time.Sleep(time.Duration(i) * time.Millisecond)
			_, _ = srv.jobManager.Cancel("shut" + itoa(i%20))
		}(i)
	}
	shutdownDone := make(chan struct{})
	go func() {
		<-start
		srv.jobManager.Shutdown()
		close(shutdownDone)
	}()
	close(start)
	wg.Wait()
	<-shutdownDone
	// 关闭后全部任务终态。
	for _, job := range srv.jobManager.store.List() {
		if !isJobTerminalStatus(job.Status) {
			t.Fatalf("job %s not terminal after shutdown: %s", job.ID, job.Status)
		}
	}
	// P1-12：完成屏障在存储清理之后关闭——Shutdown 返回即存储已关闭。
	if !srv.jobManager.store.IsClosedForTest() {
		t.Fatal("store must be closed when Shutdown returns")
	}
}
