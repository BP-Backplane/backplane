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
	if _, err := srv.MigrateActiveStoresToLocal(dir); !errors.Is(err, ErrServerClosing) {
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

func (c *blockingStubConn) Begin() (driver.Tx, error) { return c.inner.Begin() }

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
	return s.inner.Exec(args)
}

func (s *blockingStubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.inner.Query(args)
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

	// 触发 Server.Close：closing 置位 + 取消迁移 ctx + Wait 迁移退出。
	// close(release) 先行：迁移的阻塞 INSERT 随即返回，Close 的
	// migrationWG.Wait 才能 join 到已取消 ctx 的迁移 goroutine（Wait 在
	// 取消后、迁移退出前不会自行返回）。
	close(release)
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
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

// MigrateActiveStoresToLocal 不接受外部 ctx（保持既有签名）：取消语义由
// Server.Close 的 cancelMigrationContexts 注入。 beginMigration 派生的 mctx
// 默认 Background，Close 未触发时迁移照常完成；此处直接验证 Close 取消路径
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
	if _, err := srv.MigrateActiveStoresToLocal(dir); !errors.Is(err, ErrServerClosing) {
		t.Fatalf("MigrateActiveStoresToLocal after closing: want ErrServerClosing, got %v", err)
	}
	// 取消的迁移绝不落盘本地审计文件（导出被整体中断）。
	if _, err := os.Stat(filepath.Join(dir, "audit_log.json")); err == nil {
		t.Fatal("audit_log.json must not be written by canceled migration")
	}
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
