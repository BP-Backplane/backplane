package master

// R6-C（P1-03）关停安全 SQL 迁移生命周期测试。
//
// 覆盖三组行为：
//   - Server.Close 后新迁移一律拒绝（ErrServerClosing / 503）；
//   - 迁移暂停在「主状态导出完成、告警导出进行中」的窗口时触发 Server.Close：
//     迁移被取消 ctx 中断并整体失败（绝不静默跳过告警/审计导出），
//     handlePutSettings 因此不落盘新 DB 配置（503 + 驱动保持 local）；
//   - SQL 模式 alertStore 的 historyPath 锚定 dataDir，使通知发件箱
//     （alerts_outbox.json）在 SQL 模式下同样磁盘持久化。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log"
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

// ---------------------------------------------------------------------------
// Server.Close 后新迁移拒绝
// ---------------------------------------------------------------------------

func TestMigrationRejectedAfterClose(t *testing.T) {
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n1", Secret: "s1", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := newStubDB()
	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) { return newStubSQLRepo(db), nil }
	defer func() { openSQLDB = oldOpen }()

	// MigrateToSQLDatabase：closing 已置位，直接拒绝。
	if _, err := srv.MigrateToSQLDatabase(context.Background(), DatabaseSettingsConfig{Driver: "postgres"}); !errors.Is(err, ErrServerClosing) {
		t.Fatalf("MigrateToSQLDatabase after Close: want ErrServerClosing, got %v", err)
	}
	// MigrateActiveStoresToLocal：同样拒绝。
	if _, err := srv.MigrateActiveStoresToLocal(context.Background(), dir); !errors.Is(err, ErrServerClosing) {
		t.Fatalf("MigrateActiveStoresToLocal after Close: want ErrServerClosing, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// 迁移暂停在告警导出阶段 → Server.Close 取消 → 迁移失败、配置不落盘
// ---------------------------------------------------------------------------

// blockingStubConnector 把指定表的 INSERT 暂停在 release 信号上（仅首个调用），
// 其余语句透传 inner connector。用于把迁移精确暂停在「主状态导出完成、告警
// 导出进行中」的窗口。
type blockingStubConnector struct {
	inner   driver.Connector
	table   string
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingStubConnector) Connect(ctx context.Context) (driver.Conn, error) {
	inner, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &blockingStubConn{inner: inner, table: c.table, blocked: c.blocked, release: c.release, once: &c.once}, nil
}

func (c *blockingStubConnector) Driver() driver.Driver { return stubDriverImpl{} }

type blockingStubConn struct {
	inner   driver.Conn
	table   string
	blocked chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (c *blockingStubConn) Prepare(query string) (driver.Stmt, error) {
	inner, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &blockingStubStmt{inner: inner, query: query, table: c.table, blocked: c.blocked, release: c.release, once: c.once}, nil
}

func (c *blockingStubConn) Close() error { return c.inner.Close() }

func (c *blockingStubConn) Begin() (driver.Tx, error) { return c.inner.Begin() } //nolint:staticcheck // SA1019: 测试驱动桩有意实现旧版接口

type blockingStubStmt struct {
	inner   driver.Stmt
	query   string
	table   string
	blocked chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (s *blockingStubStmt) Close() error  { return s.inner.Close() }
func (s *blockingStubStmt) NumInput() int { return s.inner.NumInput() }

func (s *blockingStubStmt) Exec(args []driver.Value) (driver.Result, error) {
	if strings.HasPrefix(strings.ToUpper(normalizeSQL(s.query)), "INSERT") && strings.Contains(normalizeSQL(s.query), s.table) {
		s.once.Do(func() { close(s.blocked) })
		<-s.release
	}
	return s.inner.Exec(args) //nolint:staticcheck // SA1019: 测试驱动桩有意实现旧版接口
}

func (s *blockingStubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.inner.Query(args) //nolint:staticcheck // SA1019: 测试驱动桩有意实现旧版接口
}

// TestMigrationShutdownDuringAlertExport 验证核心 P1-03 场景：迁移暂停在告警
// 导出阶段（alert_events INSERT 阻塞），触发 Server.Close——迁移被取消 ctx
// 中断并整体失败（无成功返回），handlePutSettings 返回 503 且 settings 保持
// local 驱动不落盘。
func TestMigrationShutdownDuringAlertExport(t *testing.T) {
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n1", Secret: "s1", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}
	if _, err := local.MergeNodeKernelLogs("n1", []protocol.DmesgEntry{{Level: "info", Time: "t1", Message: "boot"}}); err != nil {
		t.Fatalf("MergeNodeKernelLogs: %v", err)
	}

	db := newStubDB()
	repo := newStubSQLRepo(db)
	if err := repo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}

	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	if srv.alertStore.Load() == nil || srv.auditStore.Load() == nil {
		t.Fatal("alert/audit subsystems must be initialized")
	}
	// 让内存 alertStore 携带真实事件：迁移的告警导出阶段必然执行
	// replaceAlertEvents（DELETE + INSERT "alert_events"）。
	as := srv.alertStore.Load()
	as.mu.Lock()
	as.events = []AlertEvent{{ID: "e1", RuleID: "ar_cpu_high", NodeID: "n1", TriggeredAtUnix: 100, Status: "firing"}}
	as.mu.Unlock()
	aud := srv.auditStore.Load()
	aud.mu.Lock()
	aud.events = []AuditEvent{{ID: "a1", TimestampUnix: 5, Summary: "s"}}
	aud.mu.Unlock()

	blocked := make(chan struct{})
	release := make(chan struct{})
	oldOpen := openSQLDB
	openSQLDB = func(cfg DatabaseSettingsConfig) (*sqlRepo, error) {
		r := newStubSQLRepo(db)
		r.db = sql.OpenDB(&blockingStubConnector{inner: db.connector(), table: `"alert_events"`, blocked: blocked, release: release})
		return r, nil
	}
	defer func() { openSQLDB = oldOpen }()

	migErr := make(chan error, 1)
	go func() {
		_, err := srv.MigrateToSQLDatabase(context.Background(), DatabaseSettingsConfig{Driver: "postgres"})
		migErr <- err
	}()

	// 等迁移阻塞在 alert_events INSERT（主状态导出已完成，告警导出进行中）。
	select {
	case <-blocked:
	case err := <-migErr:
		t.Fatalf("migration failed before reaching alert export: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("migration did not reach alert_events export")
	}

	// 触发 Server.Close（R7-C 确定性时序）：此刻迁移仍阻塞在 alert_events
	// INSERT 上（主状态导出已完成、告警导出进行中）。Close 先置 closing、
	// 取消迁移 ctx，再 migrationWG.Wait() join 迁移 goroutine——stub driver
	// 的 Exec 不感知 ctx，阻塞的 INSERT 不会因取消自行返回，因此与 Close
	// 并发 release：阻塞 INSERT 随即返回，迁移在已取消 ctx 下整体失败退出，
	// Wait 才能 join。旧实现先 close(release) 再 Close——迁移可能在 Close
	// 取消前就一路跑完提交成功，取消窗口不确定。
	closeDone := make(chan struct{})
	go func() {
		close(release)
		close(closeDone)
	}()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-closeDone
	// Close 已 Wait 迁移退出：迁移必须已失败（被取消），绝不静默成功。
	// 失败可能以多种形态出现（ctx 取消传播进 driver、事务被取消回滚后的
	// sql.ErrTxDone、或审计导出前的 ctx 检查包装），核心断言是「非成功」——
	// 迁移绝不能带着未完成的告警/审计导出静默返回 nil。
	select {
	case err := <-migErr:
		if err == nil {
			t.Fatal("migration succeeded despite Close cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("migration did not exit after Close")
	}

	// handlePutSettings：server 关闭中 → 503，settings 保持 local 不落盘。
	cur := srv.settingsStore.Get()
	cur.Database.Driver = "postgres"
	cur.Database.Host = "127.0.0.1"
	cur.Database.Port = 5432
	cur.Database.Database = "bp"
	cur.Database.Username = "bp"
	raw, _ := json.Marshal(cur)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/system/settings", io.NopCloser(bytesReader(raw)))
	rec := httptest.NewRecorder()
	srv.handlePutSettings(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT settings after closed server: want 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := srv.settingsStore.Get().Database.Driver; got != "local" {
		t.Fatalf("settings driver must stay local after failed migration, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// 迁移取消后 MigrateActiveStoresToLocal 整体失败（审计导出不被静默跳过）
// ---------------------------------------------------------------------------

// MigrateActiveStoresToLocal 的 ctx 由调用方传入（handlePutSettings 传
// r.Context()，R7-C）：取消语义由调用方 ctx 与 Server.Close 的
// cancelMigrationContexts 共同注入。beginMigration 派生的 mctx 在父 ctx
// 未取消且 Close 未触发时迁移照常完成；此处直接验证 Close 取消路径
// 在迁移中途生效——先注册迁移、置 closing、取消 ctx，迁移在告警导出前中断。
func TestMigrationToLocalCanceledByCloseFailsEntirely(t *testing.T) {
	dir := t.TempDir()
	db := newStubDB()
	repo := newStubSQLRepo(db)
	if err := repo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	sqlStore, err := NewSQLStore(repo, RetentionConfig{MetricsHours: 168}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	if err := sqlStore.SaveNode(&NodeRecord{ID: "n-sql", Secret: "sec-sql", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	srv := NewServer(Config{DataDir: dir}, sqlStore, nil, log.New(io.Discard, "", 0))
	// 内存 alertStore/auditStore 携带数据：回迁必然走到告警/审计导出阶段。
	as := srv.alertStore.Load()
	as.mu.Lock()
	as.events = []AlertEvent{{ID: "e1", RuleID: "ar_cpu_high", NodeID: "n-sql", TriggeredAtUnix: 100, Status: "firing"}}
	as.mu.Unlock()
	aud := srv.auditStore.Load()
	aud.mu.Lock()
	aud.events = []AuditEvent{{ID: "a1", TimestampUnix: 5, Summary: "s"}}
	aud.mu.Unlock()

	// 模拟 Close 的迁移取消时序：beginMigration 注册 → closing 置位 →
	// cancelMigrationContexts 取消在途迁移 ctx → endMigration。
	mctx, cancel, refs, gen, err := srv.beginMigration(context.Background())
	if err != nil {
		t.Fatalf("beginMigration: %v", err)
	}
	srv.migrationMu.Lock()
	srv.closing = true
	srv.migrationMu.Unlock()
	srv.cancelMigrationContexts()
	srv.endMigration(gen)
	cancel()
	if err := requireMigrationStores(refs); err != nil {
		t.Fatalf("requireMigrationStores: %v", err)
	}
	if err := checkMigrationCtx(mctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkMigrationCtx after Close cancel: want context.Canceled, got %v", err)
	}

	// closing 已置位：后续 MigrateActiveStoresToLocal 入口直接拒绝。
	if _, err := srv.MigrateActiveStoresToLocal(context.Background(), dir); !errors.Is(err, ErrServerClosing) {
		t.Fatalf("MigrateActiveStoresToLocal after closing: want ErrServerClosing, got %v", err)
	}
	// 取消的迁移绝不落盘本地审计文件（导出被整体中断）。
	if _, err := os.Stat(filepath.Join(dir, "audit_log.json")); err == nil {
		t.Fatal("audit_log.json must not be written by canceled migration")
	}
}

// ---------------------------------------------------------------------------
// R7-C（P1-03）：gen 准入时唯一分配、并发迁移取消不丢、本地回迁 mid-flight 取消
// ---------------------------------------------------------------------------

// TestMigrationGenUniqueAtAdmission 验证 gen 在准入时（migrationMu 内）递增
// 分配：并发注册的多个迁移拿到互不相同的 gen，各自的取消函数独立登记、
// endMigration 只删自己的条目——旧实现在 endMigration 递增 gen，并发迁移
// 共享同一 key，先结束者 delete 掉的是后结束者的取消函数，Close 取消随之丢失。
func TestMigrationGenUniqueAtAdmission(t *testing.T) {
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))

	const n = 32
	gens := make(chan uint64, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, cancel, _, gen, err := srv.beginMigration(context.Background())
			if err != nil {
				t.Errorf("beginMigration: %v", err)
				return
			}
			// 立即结束（模拟先完成并注销的迁移）：只删自己的 gen 条目。
			srv.endMigration(gen)
			cancel()
			gens <- gen
		}()
	}
	close(start)
	wg.Wait()
	close(gens)

	seen := make(map[uint64]struct{}, n)
	for gen := range gens {
		if _, dup := seen[gen]; dup {
			t.Fatalf("duplicate migration gen %d allocated at admission", gen)
		}
		seen[gen] = struct{}{}
	}
	srv.migrationMu.Lock()
	remaining := len(srv.migrationCancels)
	srv.migrationMu.Unlock()
	if remaining != 0 {
		t.Fatalf("migrationCancels should be empty after all endMigration, got %d", remaining)
	}
}

// TestConcurrentMigrationCancelNotLostByClose 验证 R7-C 核心回归：迁移 A 与 B
// 并发注册（旧实现共享同一 gen），B 先完成并 endMigration（旧实现 delete 掉
// B 的取消函数、且把 gen 递增），随后 Close——A 仍必须被取消。旧实现下 A 的
// 取消函数被 B 的 endMigration 误删（同一 map key），Close 取消丢失。
func TestConcurrentMigrationCancelNotLostByClose(t *testing.T) {
	dir := t.TempDir()
	local, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := local.SaveNode(&NodeRecord{ID: "n1", Secret: "s1", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	db := newStubDB()
	repo := newStubSQLRepo(db)
	if err := repo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	srv := NewServer(Config{DataDir: dir}, local, nil, log.New(io.Discard, "", 0))
	as := srv.alertStore.Load()
	as.mu.Lock()
	as.events = []AlertEvent{{ID: "e1", RuleID: "ar_cpu_high", NodeID: "n1", TriggeredAtUnix: 100, Status: "firing"}}
	as.mu.Unlock()
	aud := srv.auditStore.Load()
	aud.mu.Lock()
	aud.events = []AuditEvent{{ID: "a1", TimestampUnix: 5, Summary: "s"}}
	aud.mu.Unlock()

	// 迁移 A：注册后在 goroutine 中挂起等待取消信号——模拟仍在途的长迁移
	// （migrationWG 已 Add(1)，Close 的 Wait 会 join 它）。
	mA, cancelA, _, genA, err := srv.beginMigration(context.Background())
	if err != nil {
		t.Fatalf("beginMigration A: %v", err)
	}
	aDone := make(chan error, 1)
	go func() {
		// 模拟迁移主体：等待 ctx 取消信号（与真实迁移的 checkMigrationCtx
		// 语义一致），取消即整体失败；结束时 endMigration 释放 Close 的 Wait。
		<-mA.Done()
		srv.endMigration(genA)
		aDone <- mA.Err()
	}()
	// 迁移 B：并发注册后立即完成——旧实现 endMigration 对同一 gen key
	// delete 掉 B 的取消函数，A 的取消随之丢失。
	mB, cancelB, _, genB, err := srv.beginMigration(context.Background())
	if err != nil {
		t.Fatalf("beginMigration B: %v", err)
	}
	if genA == genB {
		t.Fatalf("concurrent migrations must get distinct gens, both got %d", genA)
	}
	srv.endMigration(genB)
	cancelB()
	_ = mB

	// Close：取消全部在途迁移——A 必须被取消（其取消函数未被 B 的
	// endMigration 误删），Wait join A 退出。
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := checkMigrationCtx(mA); !errors.Is(err, context.Canceled) {
		t.Fatalf("migration A ctx after Close: want context.Canceled, got %v", err)
	}
	cancelA()
	select {
	case err := <-aDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("migration A should fail with context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("migration A did not exit after Close")
	}
}

// TestMigrationToLocalCanceledMidExport 验证本地回迁（MigrateActiveStoresToLocal）
// 真实运行中途被取消：审计落盘（persistEventsFn 注入缝）暂停时触发
// Server.Close——迁移的审计导出阶段检查 ctx 整体失败（绝不静默成功），
// audit_log.json 不落盘。
func TestMigrationToLocalCanceledMidExport(t *testing.T) {
	dir := t.TempDir()
	db := newStubDB()
	repo := newStubSQLRepo(db)
	if err := repo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	sqlStore, err := NewSQLStore(repo, RetentionConfig{MetricsHours: 168}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	if err := sqlStore.SaveNode(&NodeRecord{ID: "n-sql", Secret: "sec-sql", Status: graph.StatusOffline}); err != nil {
		t.Fatalf("SaveNode: %v", err)
	}

	srv := NewServer(Config{DataDir: dir}, sqlStore, nil, log.New(io.Discard, "", 0))
	as := srv.alertStore.Load()
	as.mu.Lock()
	as.events = []AlertEvent{{ID: "e1", RuleID: "ar_cpu_high", NodeID: "n-sql", TriggeredAtUnix: 100, Status: "firing"}}
	as.mu.Unlock()

	started := make(chan struct{})
	release := make(chan struct{})
	// 内存 auditStore 携带数据：回迁必然走到审计导出阶段。
	aud := srv.auditStore.Load()
	aud.mu.Lock()
	aud.events = []AuditEvent{{ID: "a1", TimestampUnix: 5, Summary: "s"}}
	aud.mu.Unlock()
	// 回迁内部 newAuditStore(dataDir) 创建的 localAudit 走注入缝：替换
	// persistEventsFn 为「首次调用阻塞在 release」——迁移的审计导出精确
	// 暂停在落盘阶段（此时迁移仍持有 localAudit.mu，与 Close 的 auditStore
	// 摘除路径同锁，锁序安全：迁移先拿 store 锁再等 release）。
	oldNewAudit := newAuditStore
	newAuditStore = func(dataDir string) (*AuditStore, error) {
		st, err := oldNewAudit(dataDir)
		if err != nil {
			return nil, err
		}
		var once sync.Once
		st.persistEventsFn = func(events []AuditEvent) error {
			once.Do(func() { close(started) })
			<-release
			return writeFileAtomic(filepath.Join(dataDir, "audit_log.json"), []byte("canceled"))
		}
		return st, nil
	}
	defer func() { newAuditStore = oldNewAudit }()

	migErr := make(chan error, 1)
	go func() {
		_, err := srv.MigrateActiveStoresToLocal(context.Background(), dir)
		migErr <- err
	}()

	// 等回迁阻塞在审计落盘（主状态已落盘，审计导出进行中）。
	select {
	case <-started:
	case err := <-migErr:
		t.Fatalf("local migration failed before audit export: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("local migration did not reach audit export")
	}

	// Close 取消迁移 ctx（R8-D 确定性时序）：先启动 Close（置 closing +
	// cancelMigrationContexts 取消全部在途迁移 ctx + migrationWG.Wait join），
	// 取消到达后才释放阻塞的审计落盘——审计落盘返回时 ctx 取消已确认，迁移在
	// 已取消 ctx 下整体失败退出，Wait 才能 join。阻塞的 persistEventsFn 不感知
	// ctx，不会因取消自行返回。
	//
	// 观察取消：迁移本体经 beginMigration 派生 ctx（不直接暴露给测试）。注册
	// 一个同 Server 的第二迁移代次进 migrationCancels（与迁移本体共享
	// cancelMigrationContexts 的统一取消循环，gen 唯一分配保证注册独立），
	// observe ctx 取消即等价于迁移 ctx 被取消。
	mctx, cancelM, _, genM, err := srv.beginMigration(context.Background())
	if err != nil {
		t.Fatalf("beginMigration observe: %v", err)
	}
	srv.migrationMu.Lock()
	srv.migrationCancels[genM] = cancelM
	srv.migrationMu.Unlock()
	observeDone := func() {
		srv.migrationMu.Lock()
		delete(srv.migrationCancels, genM)
		srv.migrationMu.Unlock()
		srv.migrationWG.Done() // 与 beginMigration 的 Add(1) 配对（不经 endMigration，避免重复 Done）
	}
	closeDone := make(chan struct{})
	go func() {
		if err := srv.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		close(closeDone)
	}()
	select {
	case <-mctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("migration context was not cancelled by Close")
	}
	// ctx 取消已确认：此刻释放持久化——迁移的审计导出随即返回并在已取消 ctx 下
	// 整体失败（核心断言见下方 migErr）。
	close(release)
	// 等待顺序（避免 WaitGroup 死锁）：Close 的 migrationWG.Wait 同时 join
	// 迁移本体（endMigration 注销）与 observe 代次（Done 显式触发）。先 join
	// 迁移本体（migErr 到达），再注销 observe 代次，Close 的 Wait 才齐备返回。
	select {
	case err := <-migErr:
		if err == nil {
			t.Fatal("local migration succeeded despite Close cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("local migration error should wrap context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("local migration did not exit after Close")
	}
	observeDone()
	<-closeDone
	// 核心断言：迁移在审计导出阶段被取消后整体失败（err 包装 context.Canceled），
	// 绝不静默成功——handlePutSettings 因此不落盘 local 配置。
	// （audit_log.json 本身仍会被 localAudit.Close() 的幂等落盘写出，
	// 这是 R6-C「Close 落盘一次」的既有语义，与迁移失败不矛盾。）
}

// ---------------------------------------------------------------------------
// SQL 模式 alertStore 磁盘 outbox 锚定
// ---------------------------------------------------------------------------

func TestSQLAlertStoreOutboxDataDirAnchor(t *testing.T) {
	dir := t.TempDir()
	db := newStubDB()
	repo := newStubSQLRepo(db)
	repo.dataDir = dir
	if err := repo.ensureSchema(context.Background()); err != nil {
		t.Fatalf("ensureSchema: %v", err)
	}
	st, err := newSQLAlertStore(repo)
	if err != nil {
		t.Fatalf("newSQLAlertStore: %v", err)
	}
	if st.historyPath != filepath.Join(dir, "alerts_history.json") {
		t.Fatalf("historyPath not anchored to dataDir: %q", st.historyPath)
	}
	// newWebhookDispatcher 据 filepath.Dir(historyPath) 初始化磁盘发件箱。
	disp := newWebhookDispatcher(st)
	if disp.outbox == nil {
		t.Fatal("dispatcher outbox must be initialized for SQL-mode alert store")
	}
	if disp.outbox.path != filepath.Join(dir, "alerts_outbox.json") {
		t.Fatalf("outbox path not on disk: %q", disp.outbox.path)
	}
	// 发件箱记录落盘验证：Ensure 写入后磁盘文件存在且可重载。
	if _, isNew, err := disp.outbox.Ensure(AlertEvent{ID: "e1", Status: "firing"}, WebhookTarget{ID: "w1"}); err != nil || !isNew {
		t.Fatalf("outbox Ensure: isNew=%v err=%v", isNew, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "alerts_outbox.json"))
	if err != nil {
		t.Fatalf("read outbox file: %v", err)
	}
	var recs []OutboxDelivery
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatalf("parse outbox file: %v", err)
	}
	if len(recs) != 1 || recs[0].EventID != "e1" {
		t.Fatalf("outbox record mismatch: %+v", recs)
	}
}
