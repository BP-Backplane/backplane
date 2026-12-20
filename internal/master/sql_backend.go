package master

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// SQLConnectionTestResult summarizes a database connectivity and schema check.
type SQLConnectionTestResult struct {
	OK                bool   `json:"ok"`
	Driver            string `json:"driver"`
	LatencyMs         int64  `json:"latency_ms"`
	ServerVersion     string `json:"server_version,omitempty"`
	SchemaInitialized bool   `json:"schema_initialized"`
	ExistingNodes     int    `json:"existing_nodes"`
	Message           string `json:"message,omitempty"`
}

// SQLMigrationSummary reports counts migrated from local JSON stores into an SQL database.
type SQLMigrationSummary struct {
	Driver           string `json:"driver"`
	Nodes            int    `json:"nodes"`
	Tokens           int    `json:"tokens"`
	AIEndpoints      int    `json:"ai_endpoints"`
	MetricsSamples   int    `json:"metrics_samples"`
	SensorSamples    int    `json:"sensor_samples"`
	KernelLogs       int    `json:"kernel_logs"`
	AlertRules       int    `json:"alert_rules"`
	AlertEvents      int    `json:"alert_events"`
	AlertWebhooks    int    `json:"alert_webhooks"`
	AuditEvents      int    `json:"audit_events"`
	WebserviceTarget int    `json:"webservices_targets"`
}

type sqlRepo struct {
	db      *sql.DB
	driver  string // "postgres" | "mysql"
	prefix  string
	dataDir string // Master 数据目录（R6-C：SQL 模式 alertStore 的磁盘 outbox 目录锚点）
}

// sqlExec is the subset of *sql.DB / *sql.Tx operations shared by SQL store
// helpers. An entire migration runs through one sqlExec (passing *sql.Tx) so
// prune + all copies commit or roll back atomically.
type sqlExec interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

// txOf returns the migration transaction: the passed *sql.Tx when already
// inside a transaction, otherwise a new transaction on the *sql.DB. The
// returned created flag reports whether txOf started the transaction; callers
// that receive an already-open transaction must not commit or roll it back.
func txOf(ctx context.Context, ex sqlExec) (tx *sql.Tx, created bool, err error) {
	switch e := ex.(type) {
	case *sql.Tx:
		return e, false, nil
	case *sql.DB:
		tx, err := e.BeginTx(ctx, nil)
		return tx, true, err
	}
	return nil, false, errors.New("sql txOf: unsupported transaction source")
}

// openSQLDB is a package variable so unit tests can inject an in-memory stub
// driver in place of a real PostgreSQL/MySQL connection.
var openSQLDB = openSQLDBConnect

func openSQLDBConnect(cfg DatabaseSettingsConfig) (*sqlRepo, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	prefix := sanitizeTablePrefix(cfg.TablePrefix)

	var sqlDriverName, dsn string
	switch driver {
	case "postgres":
		sqlDriverName = "pgx"
		ssl := strings.TrimSpace(cfg.SSLMode)
		if ssl == "" {
			ssl = "disable"
		}
		q := url.Values{}
		q.Set("sslmode", ssl)
		q.Set("connect_timeout", "5")
		u := url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(cfg.Username, cfg.Password),
			Host:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
			Path:     "/" + strings.TrimPrefix(cfg.Database, "/"),
			RawQuery: q.Encode(),
		}
		dsn = u.String()
	case "mysql":
		sqlDriverName = "mysql"
		tlsVal := strings.TrimSpace(cfg.SSLMode)
		switch strings.ToLower(tlsVal) {
		case "", "disable", "false":
			tlsVal = "false"
		case "require", "verify-full", "true":
			tlsVal = "true"
		case "skip-verify":
			tlsVal = "skip-verify"
		case "preferred":
			tlsVal = "preferred"
		}
		mcfg := mysql.NewConfig()
		mcfg.User = cfg.Username
		mcfg.Passwd = cfg.Password
		mcfg.Net = "tcp"
		mcfg.Addr = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
		mcfg.DBName = cfg.Database
		mcfg.ParseTime = true
		mcfg.Timeout = 5 * time.Second
		mcfg.ReadTimeout = 15 * time.Second
		mcfg.WriteTimeout = 15 * time.Second
		mcfg.TLSConfig = tlsVal
		mcfg.Params = map[string]string{"charset": "utf8mb4"}
		dsn = mcfg.FormatDSN()
	default:
		return nil, fmt.Errorf("不支持的 SQL 数据库驱动: %s", cfg.Driver)
	}

	db, err := sql.Open(sqlDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("初始化 %s 连接池失败: %w", driver, err)
	}
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetimeSec > 0 {
		db.SetConnMaxLifetime(time.Duration(cfg.ConnMaxLifetimeSec) * time.Second)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 %s 失败: %w", driver, err)
	}
	return &sqlRepo{db: db, driver: driver, prefix: prefix}, nil
}

func (r *sqlRepo) tbl(name string) string {
	return r.prefix + name
}

func (r *sqlRepo) qid(ident string) string {
	if r.driver == "mysql" {
		return "`" + ident + "`"
	}
	return `"` + ident + `"`
}

func (r *sqlRepo) rebind(query string) string {
	if r.driver != "postgres" {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	argIdx := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(argIdx))
			argIdx++
		} else {
			b.WriteByte(query[i])
		}
	}
	return b.String()
}

func (r *sqlRepo) upsertStmt(table string, cols []string, conflictCols []string) string {
	tbl := r.qid(r.tbl(table))
	quotedCols := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = r.qid(c)
		placeholders[i] = "?"
	}
	conflictSet := make(map[string]bool, len(conflictCols))
	quotedConflict := make([]string, len(conflictCols))
	for i, c := range conflictCols {
		conflictSet[c] = true
		quotedConflict[i] = r.qid(c)
	}
	var updates []string
	for _, c := range cols {
		if conflictSet[c] {
			continue
		}
		qc := r.qid(c)
		if r.driver == "mysql" {
			updates = append(updates, fmt.Sprintf("%s = VALUES(%s)", qc, qc))
		} else {
			updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", qc, qc))
		}
	}
	base := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", tbl, strings.Join(quotedCols, ", "), strings.Join(placeholders, ", "))
	if r.driver == "mysql" {
		if len(updates) == 0 {
			c0 := r.qid(cols[0])
			return r.rebind(base + fmt.Sprintf(" ON DUPLICATE KEY UPDATE %s = %s", c0, c0))
		}
		return r.rebind(base + " ON DUPLICATE KEY UPDATE " + strings.Join(updates, ", "))
	}
	if len(updates) == 0 {
		return r.rebind(base + fmt.Sprintf(" ON CONFLICT (%s) DO NOTHING", strings.Join(quotedConflict, ", ")))
	}
	return r.rebind(base + fmt.Sprintf(" ON CONFLICT (%s) DO UPDATE SET %s", strings.Join(quotedConflict, ", "), strings.Join(updates, ", ")))
}

// schemaDDLs returns the ordered CREATE TABLE statements for the Backplane
// schema. Column types stay within the intersection of PostgreSQL and MySQL
// syntax (SMALLINT for the reusable flag, no TINYINT which PostgreSQL lacks).
func (r *sqlRepo) schemaDDLs() []string {
	longText := "TEXT"
	if r.driver == "mysql" {
		longText = "LONGTEXT"
	}
	autoID := "BIGSERIAL PRIMARY KEY"
	if r.driver == "mysql" {
		autoID = "BIGINT AUTO_INCREMENT PRIMARY KEY"
	}
	suffix := ""
	if r.driver == "mysql" {
		suffix = " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	}

	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			node_secret VARCHAR(191) NOT NULL,
			status VARCHAR(32) NOT NULL,
			last_seen_unix BIGINT NOT NULL DEFAULT 0,
			record_json %s NOT NULL,
			topology_json %s NOT NULL,
			layout_json %s NOT NULL
		)%s`, r.qid(r.tbl("nodes")), longText, longText, longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			token VARCHAR(191) PRIMARY KEY,
			reusable SMALLINT NOT NULL DEFAULT 1,
			created_at_unix BIGINT NOT NULL,
			expires_at_unix BIGINT NOT NULL DEFAULT 0,
			token_json %s NOT NULL
		)%s`, r.qid(r.tbl("tokens")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			node_id VARCHAR(191) NOT NULL,
			endpoint_json %s NOT NULL
		)%s`, r.qid(r.tbl("ai_endpoints")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			node_id VARCHAR(191) NOT NULL,
			tier VARCHAR(16) NOT NULL,
			ts BIGINT NOT NULL,
			sample_json %s NOT NULL,
			PRIMARY KEY (node_id, tier, ts)
		)%s`, r.qid(r.tbl("metrics_samples")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			node_id VARCHAR(191) NOT NULL,
			tier VARCHAR(16) NOT NULL,
			ts BIGINT NOT NULL,
			snapshot_json %s NOT NULL,
			PRIMARY KEY (node_id, tier, ts)
		)%s`, r.qid(r.tbl("sensor_samples")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			seq_id %s,
			node_id VARCHAR(191) NOT NULL,
			entry_hash VARCHAR(64) NOT NULL,
			entry_json %s NOT NULL,
			UNIQUE (node_id, entry_hash)
		)%s`, r.qid(r.tbl("kernel_logs")), autoID, longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			rule_json %s NOT NULL
		)%s`, r.qid(r.tbl("alert_rules")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			node_id VARCHAR(191) NOT NULL,
			fired_at_unix BIGINT NOT NULL,
			event_json %s NOT NULL
		)%s`, r.qid(r.tbl("alert_events")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			webhook_json %s NOT NULL
		)%s`, r.qid(r.tbl("alert_webhooks")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id VARCHAR(191) PRIMARY KEY,
			ts_unix BIGINT NOT NULL,
			audit_json %s NOT NULL
		)%s`, r.qid(r.tbl("audit_events")), longText, suffix),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			node_id VARCHAR(191) NOT NULL,
			id VARCHAR(191) NOT NULL,
			target_json %s NOT NULL,
			PRIMARY KEY (node_id, id)
		)%s`, r.qid(r.tbl("webservices_targets")), longText, suffix),
	}
}

func (r *sqlRepo) ensureSchema(ctx context.Context) error {
	for _, ddl := range r.schemaDDLs() {
		if _, err := r.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("初始化数据库表结构失败: %w", err)
		}
	}
	return nil
}

// TestSQLConnection checks DB reachability, version, and whether Backplane tables exist.
func TestSQLConnection(ctx context.Context, cfg DatabaseSettingsConfig) (*SQLConnectionTestResult, error) {
	if strings.ToLower(strings.TrimSpace(cfg.Driver)) == "local" {
		return &SQLConnectionTestResult{
			OK:      true,
			Driver:  "local",
			Message: "当前选择本地原子 JSON 文件存储（零外部依赖）",
		}, nil
	}
	started := time.Now()
	repo, err := openSQLDB(cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = repo.db.Close() }()

	var ver string
	_ = repo.db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&ver)

	var nodeCnt int
	schemaInit := false
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s", repo.qid(repo.tbl("nodes")))
	if err := repo.db.QueryRowContext(ctx, q).Scan(&nodeCnt); err == nil {
		schemaInit = true
	}

	return &SQLConnectionTestResult{
		OK:                true,
		Driver:            repo.driver,
		LatencyMs:         time.Since(started).Milliseconds(),
		ServerVersion:     strings.TrimSpace(ver),
		SchemaInitialized: schemaInit,
		ExistingNodes:     nodeCnt,
		Message:           "数据库连接正常",
	}, nil
}

func (r *sqlRepo) upsertNodeState(ctx context.Context, ex sqlExec, rec *NodeRecord, topo *protocol.NodeTopologyReport, layout map[string]NodeLayoutOverride) error {
	if rec == nil {
		return nil
	}
	recJSON, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	var topoJSON []byte
	if topo != nil {
		topoJSON, _ = json.Marshal(topo)
	} else {
		topoJSON = []byte("null")
	}
	var layoutJSON []byte
	if len(layout) > 0 {
		layoutJSON, _ = json.Marshal(layout)
	} else {
		layoutJSON = []byte("{}")
	}
	q := r.upsertStmt("nodes", []string{"id", "node_secret", "status", "last_seen_unix", "record_json", "topology_json", "layout_json"}, []string{"id"})
	_, err = ex.ExecContext(ctx, q, rec.ID, rec.Secret, string(rec.Status), rec.LastSeen.UTC().Unix(), string(recJSON), string(topoJSON), string(layoutJSON))
	return err
}

func (r *sqlRepo) upsertToken(ctx context.Context, ex sqlExec, tok *TokenRecord) error {
	if tok == nil {
		return nil
	}
	raw, err := json.Marshal(tok)
	if err != nil {
		return err
	}
	reusable := 0
	if tok.Reusable {
		reusable = 1
	}
	var exp int64
	if !tok.ExpiresAt.IsZero() {
		exp = tok.ExpiresAt.UTC().Unix()
	}
	q := r.upsertStmt("tokens", []string{"token", "reusable", "created_at_unix", "expires_at_unix", "token_json"}, []string{"token"})
	_, err = ex.ExecContext(ctx, q, tok.Token, reusable, tok.CreatedAt.UTC().Unix(), exp, string(raw))
	return err
}

func (r *sqlRepo) upsertAIEndpoint(ctx context.Context, ex sqlExec, ep protocol.ManualAIEndpoint) error {
	raw, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	q := r.upsertStmt("ai_endpoints", []string{"id", "node_id", "endpoint_json"}, []string{"id"})
	_, err = ex.ExecContext(ctx, q, ep.ID, ep.NodeID, string(raw))
	return err
}

func (r *sqlRepo) upsertMetricsSamples(ctx context.Context, ex sqlExec, nodeID, tier string, samples []HostMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	q := r.upsertStmt("metrics_samples", []string{"node_id", "tier", "ts", "sample_json"}, []string{"node_id", "tier", "ts"})
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, s := range samples {
		raw, _ := json.Marshal(s)
		if _, err := stmt.ExecContext(ctx, nodeID, tier, s.TS, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func (r *sqlRepo) upsertSensorSamples(ctx context.Context, ex sqlExec, nodeID, tier string, snaps []SensorSnapshot) error {
	if len(snaps) == 0 {
		return nil
	}
	q := r.upsertStmt("sensor_samples", []string{"node_id", "tier", "ts", "snapshot_json"}, []string{"node_id", "tier", "ts"})
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, s := range snaps {
		raw, _ := json.Marshal(s)
		if _, err := stmt.ExecContext(ctx, nodeID, tier, s.TimestampUnix, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func hashKernelLogEntry(e protocol.DmesgEntry) string {
	h := sha256.Sum256([]byte(e.Time + "|" + e.Facility + "|" + e.Level + "|" + e.Message))
	return hex.EncodeToString(h[:16])
}

func (r *sqlRepo) appendKernelLogs(ctx context.Context, ex sqlExec, nodeID string, entries []protocol.DmesgEntry, retainLines int) error {
	if len(entries) == 0 {
		return nil
	}
	q := r.upsertStmt("kernel_logs", []string{"node_id", "entry_hash", "entry_json"}, []string{"node_id", "entry_hash"})
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	stmt, err := tx.PrepareContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, e := range entries {
		raw, _ := json.Marshal(e)
		if _, err := stmt.ExecContext(ctx, nodeID, hashKernelLogEntry(e), string(raw)); err != nil {
			return err
		}
	}
	if created {
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if retainLines > 0 {
		// Prune excess oldest kernel logs for this node best-effort.
		pruneQ := fmt.Sprintf(
			"DELETE FROM %s WHERE node_id = ? AND seq_id NOT IN (SELECT seq_id FROM (SELECT seq_id FROM %s WHERE node_id = ? ORDER BY seq_id DESC LIMIT %d) t)",
			r.qid(r.tbl("kernel_logs")), r.qid(r.tbl("kernel_logs")), retainLines,
		)
		_, _ = ex.ExecContext(ctx, r.rebind(pruneQ), nodeID, nodeID)
	}
	return nil
}

func (r *sqlRepo) replaceAlertRules(ctx context.Context, ex sqlExec, rules []AlertRule) error {
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	tbl := r.qid(r.tbl("alert_rules"))
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
		return err
	}
	q := r.upsertStmt("alert_rules", []string{"id", "rule_json"}, []string{"id"})
	for _, rule := range rules {
		raw, _ := json.Marshal(rule)
		if _, err := tx.ExecContext(ctx, q, rule.ID, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func (r *sqlRepo) replaceAlertEvents(ctx context.Context, ex sqlExec, events []AlertEvent) error {
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	tbl := r.qid(r.tbl("alert_events"))
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
		return err
	}
	q := r.upsertStmt("alert_events", []string{"id", "node_id", "fired_at_unix", "event_json"}, []string{"id"})
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		if _, err := tx.ExecContext(ctx, q, ev.ID, ev.NodeID, ev.TriggeredAtUnix, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func (r *sqlRepo) replaceAlertWebhooks(ctx context.Context, ex sqlExec, hooks []WebhookTarget) error {
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	tbl := r.qid(r.tbl("alert_webhooks"))
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
		return err
	}
	q := r.upsertStmt("alert_webhooks", []string{"id", "webhook_json"}, []string{"id"})
	for _, h := range hooks {
		raw, _ := json.Marshal(h)
		if _, err := tx.ExecContext(ctx, q, h.ID, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func (r *sqlRepo) replaceAuditEvents(ctx context.Context, ex sqlExec, events []AuditEvent) error {
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	tbl := r.qid(r.tbl("audit_events"))
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
		return err
	}
	q := r.upsertStmt("audit_events", []string{"id", "ts_unix", "audit_json"}, []string{"id"})
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		if _, err := tx.ExecContext(ctx, q, ev.ID, ev.TimestampUnix, string(raw)); err != nil {
			return err
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

func (r *sqlRepo) replaceWebserviceTargets(ctx context.Context, ex sqlExec, all map[string][]protocol.WebSvcTargetConfig) error {
	tx, created, err := txOf(ctx, ex)
	if err != nil {
		return err
	}
	if created {
		defer func() { _ = tx.Rollback() }()
	}
	tbl := r.qid(r.tbl("webservices_targets"))
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
		return err
	}
	q := r.upsertStmt("webservices_targets", []string{"node_id", "id", "target_json"}, []string{"node_id", "id"})
	for nodeID, list := range all {
		for _, item := range list {
			raw, _ := json.Marshal(item)
			if _, err := tx.ExecContext(ctx, q, nodeID, item.ID, string(raw)); err != nil {
				return err
			}
		}
	}
	if created {
		return tx.Commit()
	}
	return nil
}

// SQLStore implements Store backed by PostgreSQL or MySQL plus an in-memory FileStore cache.
type SQLStore struct {
	mem       *FileStore
	repo      *sqlRepo
	logger    *log.Logger
	retention RetentionConfig

	mu            sync.Mutex
	lastMetricsTS map[string]time.Time
	lastSensorsTS map[string]time.Time

	// flushWg tracks outstanding async node-scoped flushes (metrics, sensors,
	// kernel logs) so Close can wait for them before the final synchronous
	// flush and DB shutdown.
	flushWg sync.WaitGroup

	// nodeCommitMu serializes per-node commits and nodeCommitState tracks the
	// newest committed snapshot version per node, so older async upserts can
	// never land after a newer update.
	nodeCommitMu sync.Mutex
	nodeCommit   map[string]*nodeCommitState

	// nodeLifeMu guards nodeLife, a map of per-node lifecycle mutexes. Each
	// per-node persistence path (snapshots, metrics, sensors, kernel logs) and
	// DeleteNode hold the same mutex, so deletion is fully serialized with all
	// async flushes for one node.
	nodeLifeMu sync.Mutex
	nodeLife   map[string]*sync.Mutex
}

// nodeCommitState records the snapshot sequence counter and the highest
// snapshot version already committed to SQL for one node. tombstone absorbs
// every snapshot sequence assigned before a deletion; commits with seq <=
// tombstone are rejected so late async tasks cannot resurrect a deleted node.
type nodeCommitState struct {
	nextSeq    uint64
	lastCommit uint64
	tombstone  uint64
}

// NewSQLStore initializes schema in PostgreSQL/MySQL and hydrates an in-memory cache from SQL tables.
func NewSQLStore(repo *sqlRepo, retention RetentionConfig, logger *log.Logger) (*SQLStore, error) {
	if logger == nil {
		logger = log.Default()
	}
	mem, err := NewFileStore("")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := repo.ensureSchema(ctx); err != nil {
		return nil, err
	}

	s := &SQLStore{
		mem:           mem,
		repo:          repo,
		logger:        logger,
		retention:     retention,
		lastMetricsTS: make(map[string]time.Time),
		lastSensorsTS: make(map[string]time.Time),
		nodeCommit:    make(map[string]*nodeCommitState),
		nodeLife:      make(map[string]*sync.Mutex),
	}
	if retention.MetricsHours > 0 {
		mem.metricRetention = int64(max(retention.MetricsHours, 24)) * 3600
	}
	if err := s.hydrateFromSQL(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SQLStore) hydrateFromSQL(ctx context.Context) error {
	// 1. Nodes + topologies + layouts
	rows, err := s.repo.db.QueryContext(ctx, "SELECT id, node_secret, record_json, topology_json, layout_json FROM "+s.repo.qid(s.repo.tbl("nodes")))
	if err != nil {
		return fmt.Errorf("加载 SQL nodes 失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, nodeSecret, recRaw, topoRaw, layoutRaw string
		if err := rows.Scan(&id, &nodeSecret, &recRaw, &topoRaw, &layoutRaw); err != nil {
			return fmt.Errorf("扫描 SQL nodes 行失败: %w", err)
		}
		var rec NodeRecord
		if err := json.Unmarshal([]byte(recRaw), &rec); err != nil {
			return fmt.Errorf("解码 SQL node %q 失败: %w", id, err)
		}
		if rec.ID == "" {
			return fmt.Errorf("SQL node 行 %q 缺少 id", id)
		}
		if rec.Secret == "" && nodeSecret != "" {
			rec.Secret = nodeSecret
		}
		s.mem.state.Nodes[rec.ID] = &rec
		if topoRaw != "" && topoRaw != "null" {
			var topo protocol.NodeTopologyReport
			if err := json.Unmarshal([]byte(topoRaw), &topo); err != nil {
				return fmt.Errorf("解码 %s 的 SQL topology 失败: %w", id, err)
			}
			if topo.NodeID == "" {
				return fmt.Errorf("%s 的 SQL topology 行缺少 node_id", id)
			}
			s.mem.state.Topologies[topo.NodeID] = &topo
		}
		if layoutRaw != "" && layoutRaw != "{}" {
			var layout map[string]NodeLayoutOverride
			if err := json.Unmarshal([]byte(layoutRaw), &layout); err != nil {
				return fmt.Errorf("解码 %s 的 SQL layout 失败: %w", id, err)
			}
			if len(layout) == 0 {
				return fmt.Errorf("%s 的 SQL layout 行为空", id)
			}
			s.mem.state.Layouts[id] = layout
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL nodes 失败: %w", err)
	}

	// 2. Tokens
	tRows, err := s.repo.db.QueryContext(ctx, "SELECT token_json FROM "+s.repo.qid(s.repo.tbl("tokens")))
	if err != nil {
		return fmt.Errorf("加载 SQL tokens 失败: %w", err)
	}
	defer func() { _ = tRows.Close() }()
	for tRows.Next() {
		var raw string
		if err := tRows.Scan(&raw); err != nil {
			return fmt.Errorf("扫描 SQL tokens 行失败: %w", err)
		}
		var tok TokenRecord
		if err := json.Unmarshal([]byte(raw), &tok); err != nil {
			return fmt.Errorf("解码 SQL token 失败: %w", err)
		}
		if tok.Token == "" {
			return fmt.Errorf("SQL token 行缺少 token 字段")
		}
		s.mem.state.Tokens[tok.Token] = &tok
	}
	if err := tRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL tokens 失败: %w", err)
	}

	// 3. Manual AI Endpoints
	aiRows, err := s.repo.db.QueryContext(ctx, "SELECT endpoint_json FROM "+s.repo.qid(s.repo.tbl("ai_endpoints")))
	if err != nil {
		return fmt.Errorf("加载 SQL ai_endpoints 失败: %w", err)
	}
	defer func() { _ = aiRows.Close() }()
	for aiRows.Next() {
		var raw string
		if err := aiRows.Scan(&raw); err != nil {
			return fmt.Errorf("扫描 SQL ai_endpoints 行失败: %w", err)
		}
		var ep protocol.ManualAIEndpoint
		if err := json.Unmarshal([]byte(raw), &ep); err != nil {
			return fmt.Errorf("解码 SQL AI 端点失败: %w", err)
		}
		if ep.ID == "" {
			return fmt.Errorf("SQL AI 端点行缺少 id")
		}
		s.mem.state.ManualAIEndpoints = append(s.mem.state.ManualAIEndpoints, ep)
	}
	if err := aiRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL ai_endpoints 失败: %w", err)
	}

	// 4. Metrics & Sensors (bounded retention)
	now := time.Now().Unix()
	since := now - s.mem.metricRetention
	mRows, err := s.repo.db.QueryContext(ctx, s.repo.rebind("SELECT node_id, tier, sample_json FROM "+s.repo.qid(s.repo.tbl("metrics_samples"))+" WHERE ts >= ? AND (tier = ? OR ts >= ?) ORDER BY ts ASC"), since, "archive", now-metricFineRetentionSec)
	if err != nil {
		return fmt.Errorf("加载 SQL metrics_samples 失败: %w", err)
	}
	defer func() { _ = mRows.Close() }()
	for mRows.Next() {
		var nid, tier, raw string
		if err := mRows.Scan(&nid, &tier, &raw); err != nil {
			return fmt.Errorf("扫描 SQL metrics_samples 行失败: %w", err)
		}
		var smp HostMetricSample
		if err := json.Unmarshal([]byte(raw), &smp); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 指标样本失败: %w", nid, err)
		}
		if tier == "archive" {
			s.mem.metricArchive[nid] = append(s.mem.metricArchive[nid], smp)
		} else {
			s.mem.metricHistory[nid] = append(s.mem.metricHistory[nid], smp)
		}
	}
	if err := mRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL metrics_samples 失败: %w", err)
	}

	for nodeID, samples := range s.mem.metricArchive {
		s.mem.metricArchive[nodeID] = compactMetricsArchive(samples, now, s.mem.metricRetention)
	}
	for nodeID, samples := range s.mem.metricHistory {
		start := sort.Search(len(samples), func(i int) bool { return samples[i].TS >= now-metricFineRetentionSec })
		start = max(start, len(samples)-maxRecentMetricSamples)
		s.mem.metricHistory[nodeID] = samples[start:]
	}

	sSince := time.Now().UTC().Add(-time.Duration(maxIntVal(s.retention.SensorHours, 24)) * time.Hour).Unix()
	sRows, err := s.repo.db.QueryContext(ctx, s.repo.rebind("SELECT node_id, tier, snapshot_json FROM "+s.repo.qid(s.repo.tbl("sensor_samples"))+" WHERE ts >= ? ORDER BY ts ASC"), sSince)
	if err != nil {
		return fmt.Errorf("加载 SQL sensor_samples 失败: %w", err)
	}
	defer func() { _ = sRows.Close() }()
	for sRows.Next() {
		var nid, tier, raw string
		if err := sRows.Scan(&nid, &tier, &raw); err != nil {
			return fmt.Errorf("扫描 SQL sensor_samples 行失败: %w", err)
		}
		var snap SensorSnapshot
		if err := json.Unmarshal([]byte(raw), &snap); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 传感器快照失败: %w", nid, err)
		}
		if tier == "archive" {
			s.mem.sensorArchive[nid] = append(s.mem.sensorArchive[nid], snap)
		} else {
			s.mem.sensorHistory[nid] = append(s.mem.sensorHistory[nid], snap)
		}
	}
	if err := sRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL sensor_samples 失败: %w", err)
	}

	// 5. Kernel logs
	kRows, err := s.repo.db.QueryContext(ctx, "SELECT node_id, entry_json FROM "+s.repo.qid(s.repo.tbl("kernel_logs"))+" ORDER BY seq_id ASC")
	if err != nil {
		return fmt.Errorf("加载 SQL kernel_logs 失败: %w", err)
	}
	defer func() { _ = kRows.Close() }()
	for kRows.Next() {
		var nid, raw string
		if err := kRows.Scan(&nid, &raw); err != nil {
			return fmt.Errorf("扫描 SQL kernel_logs 行失败: %w", err)
		}
		var entry protocol.DmesgEntry
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			return fmt.Errorf("解码 %s 的 SQL 内核日志失败: %w", nid, err)
		}
		s.mem.kernelLogs[nid] = append(s.mem.kernelLogs[nid], entry)
	}
	if err := kRows.Err(); err != nil {
		return fmt.Errorf("遍历 SQL kernel_logs 失败: %w", err)
	}

	return nil
}

func maxIntVal(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// deepCopy returns an immutable snapshot of the record: every slice field is
// re-allocated so concurrent heartbeats mutating the live record cannot race
// with marshaling this copy.
func (n NodeRecord) deepCopy() NodeRecord {
	out := n
	out.StatusHistory = append([]StatusBucket(nil), n.StatusHistory...)
	out.Host.StoragePartitions = append([]protocol.StoragePartition(nil), n.Host.StoragePartitions...)
	out.Host.PrimaryIPs = append([]string(nil), n.Host.PrimaryIPs...)
	out.Host.PrimaryCIDRs = append([]string(nil), n.Host.PrimaryCIDRs...)
	out.Host.TunnelIPs = append([]string(nil), n.Host.TunnelIPs...)
	out.LastHeartbeat.StoragePartitions = append([]protocol.StoragePartition(nil), n.LastHeartbeat.StoragePartitions...)
	out.LastHeartbeat.NetInterfaces = append([]protocol.InterfaceThroughput(nil), n.LastHeartbeat.NetInterfaces...)
	out.Meta.Tags = append([]string(nil), n.Meta.Tags...)
	return out
}

func (s *SQLStore) persistNodeSnapshot(nodeID string) error {
	s.mem.mu.RLock()
	rec := s.mem.state.Nodes[nodeID]
	if rec == nil {
		s.mem.mu.RUnlock()
		return nil
	}
	snap := rec.deepCopy()
	var topo *protocol.NodeTopologyReport
	if t := s.mem.state.Topologies[nodeID]; t != nil {
		cp := *t
		topo = &cp
	}
	var layout map[string]NodeLayoutOverride
	if l := s.mem.state.Layouts[nodeID]; len(l) > 0 {
		layout = make(map[string]NodeLayoutOverride, len(l))
		for k, v := range l {
			layout[k] = v
		}
	}
	seq := s.bumpNodeSeq(nodeID)
	s.mem.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return s.commitNodeState(ctx, nodeID, seq, snap, topo, layout)
}

// nodeLifecycle returns the shared per-node lifecycle mutex. Callers hold it
// across a check plus SQL write (or a full deletion) so one node's persistence
// steps never interleave with its deletion.
func (s *SQLStore) nodeLifecycle(nodeID string) *sync.Mutex {
	s.nodeLifeMu.Lock()
	defer s.nodeLifeMu.Unlock()
	m, ok := s.nodeLife[nodeID]
	if !ok {
		m = &sync.Mutex{}
		s.nodeLife[nodeID] = m
	}
	return m
}

// tombstone returns the current deletion watermark for a node.
func (s *SQLStore) tombstone(nodeID string) uint64 {
	s.nodeCommitMu.Lock()
	defer s.nodeCommitMu.Unlock()
	if st, ok := s.nodeCommit[nodeID]; ok {
		return st.tombstone
	}
	return 0
}

func (s *SQLStore) bumpNodeSeq(nodeID string) uint64 {
	s.nodeCommitMu.Lock()
	defer s.nodeCommitMu.Unlock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	st.nextSeq++
	return st.nextSeq
}

// commitNodeState writes the snapshot to SQL unless a newer snapshot for the
// same node already committed or the node was deleted (tombstone) before this
// snapshot was assigned. The per-node lifecycle mutex is held across the
// check and the write so commits for one node are fully serialized, the
// highest version always lands last, and DeleteNode fully serializes with it.
func (s *SQLStore) commitNodeState(ctx context.Context, nodeID string, seq uint64, rec NodeRecord, topo *protocol.NodeTopologyReport, layout map[string]NodeLayoutOverride) error {
	life := s.nodeLifecycle(nodeID)
	life.Lock()
	defer life.Unlock()

	s.nodeCommitMu.Lock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	if seq <= st.tombstone || seq <= st.lastCommit {
		s.nodeCommitMu.Unlock()
		return nil
	}
	err := s.repo.upsertNodeState(ctx, s.repo.db, &rec, topo, layout)
	if err == nil {
		st.lastCommit = seq
	}
	s.nodeCommitMu.Unlock()
	return err
}

func (s *SQLStore) EnsureInitialToken(preferred string, reusable bool) (string, error) {
	tok, err := s.mem.EnsureInitialToken(preferred, reusable)
	if err != nil {
		return "", err
	}
	s.mem.mu.RLock()
	rec := s.mem.state.Tokens[tok]
	s.mem.mu.RUnlock()
	if rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.repo.upsertToken(ctx, s.repo.db, rec); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func (s *SQLStore) CreateToken(reusable bool, ttl time.Duration) (string, error) {
	tok, err := s.mem.CreateToken(reusable, ttl)
	if err != nil {
		return "", err
	}
	s.mem.mu.RLock()
	rec := s.mem.state.Tokens[tok]
	s.mem.mu.RUnlock()
	if rec != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.repo.upsertToken(ctx, s.repo.db, rec); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func (s *SQLStore) ValidateAndConsumeToken(token string) (bool, error) {
	s.mem.mu.RLock()
	rec, exists := s.mem.state.Tokens[token]
	reusable := exists && rec.Reusable
	s.mem.mu.RUnlock()

	// One-time and expired tokens: remove the durable SQL row transactionally
	// first, then mirror the removal in memory. If the SQL delete fails,
	// nothing is consumed anywhere and the caller gets an error.
	if !reusable {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tx, err := s.repo.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		res, err := tx.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("tokens"))+" WHERE token = ?"), token)
		if err != nil {
			return false, err
		}
		if _, err := res.RowsAffected(); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
	}
	ok, err := s.mem.ValidateAndConsumeToken(token)
	if err != nil {
		return ok, err
	}
	return ok, nil
}

func (s *SQLStore) SaveNode(rec *NodeRecord) error {
	if err := s.mem.SaveNode(rec); err != nil {
		return err
	}
	return s.persistNodeSnapshot(rec.ID)
}

func (s *SQLStore) GetNode(id string) (*NodeRecord, bool) { return s.mem.GetNode(id) }

// GetNodeWithRev delegates to the in-memory FileStore (P0-02/R10).
func (s *SQLStore) GetNodeWithRev(id string) (*NodeRecord, uint64, bool) {
	return s.mem.GetNodeWithRev(id)
}
func (s *SQLStore) VerifyNodeSecret(id, secret string) bool {
	return s.mem.VerifyNodeSecret(id, secret)
}
func (s *SQLStore) ListNodes() []NodeRecord         { return s.mem.ListNodes() }
func (s *SQLStore) NodeCounts() (total, online int) { return s.mem.NodeCounts() }

func (s *SQLStore) UpdateHeartbeat(nodeID string, hb protocol.HeartbeatPayload) error {
	if err := s.mem.UpdateHeartbeat(nodeID, hb); err != nil {
		return err
	}
	now := time.Now()
	s.mu.Lock()
	shouldFlushMetrics := now.Sub(s.lastMetricsTS[nodeID]) >= 15*time.Second
	if shouldFlushMetrics {
		s.lastMetricsTS[nodeID] = now
	}
	s.mu.Unlock()

	if shouldFlushMetrics {
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			s.flushNodeMetricsToSQL(nodeID)
		}()
	}
	return nil
}

// sqlTestFlushGate, when non-nil, is invoked at a deterministic point inside
// each per-node async flush (after the in-memory snapshot is taken, before the
// SQL write under the node lifecycle lock). Tests use it to interleave
// DeleteNode with an in-flight flush without racing the real clock.
var sqlTestFlushGate func(nodeID string)

func (s *SQLStore) flushNodeMetricsToSQL(nodeID string) {
	life := s.nodeLifecycle(nodeID)
	gen := s.tombstone(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		// Node deleted; a stale flush must not resurrect its rows.
		s.mem.mu.RUnlock()
		return
	}
	recent := append([]HostMetricSample(nil), s.mem.metricHistory[nodeID]...)
	archive := append([]HostMetricSample(nil), s.mem.metricArchive[nodeID]...)
	s.mem.mu.RUnlock()

	_ = s.persistNodeSnapshot(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		s.mem.mu.RUnlock()
		return
	}
	s.mem.mu.RUnlock()

	if sqlTestFlushGate != nil {
		sqlTestFlushGate(nodeID)
	}

	if len(recent) > 10 {
		recent = recent[len(recent)-10:]
	}
	archive = sqlMinuteMetrics(archive, time.Now().Unix())
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}

	life.Lock()
	defer life.Unlock()
	if s.tombstone(nodeID) > gen {
		// Node deleted after this flush started; reject the late writes.
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.repo.upsertMetricsSamples(ctx, s.repo.db, nodeID, "recent", recent)
	_ = s.repo.upsertMetricsSamples(ctx, s.repo.db, nodeID, "archive", archive)

	now := time.Now().Unix()
	_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("metrics_samples"))+" WHERE node_id = ? AND (ts < ? OR (tier = ? AND ts < ?))"), nodeID, now-s.mem.metricRetention, "recent", now-metricFineRetentionSec)
}

// SQL keeps the original minute rows, which are compacted in memory on load.
func sqlMinuteMetrics(archive []HostMetricSample, now int64) []HostMetricSample {
	boundary := (now-metricFineRetentionSec)/metricRollupSec*metricRollupSec + metricRollupSec
	start := sort.Search(len(archive), func(i int) bool { return archive[i].TS >= boundary })
	return archive[start:]
}

func (s *SQLStore) UpdateHost(nodeID string, host protocol.HostSummary) error {
	if err := s.mem.UpdateHost(nodeID, host); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}

func (s *SQLStore) SaveTopologyReport(nodeID string, report protocol.NodeTopologyReport) error {
	if err := s.mem.SaveTopologyReport(nodeID, report); err != nil {
		return err
	}
	if err := s.persistNodeSnapshot(nodeID); err != nil {
		return err
	}

	now := time.Now()
	s.mu.Lock()
	shouldFlush := now.Sub(s.lastSensorsTS[nodeID]) >= 30*time.Second
	if shouldFlush {
		s.lastSensorsTS[nodeID] = now
	}
	s.mu.Unlock()
	if shouldFlush {
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			s.flushNodeSensorsToSQL(nodeID)
		}()
	}
	return nil
}

func (s *SQLStore) flushNodeSensorsToSQL(nodeID string) {
	life := s.nodeLifecycle(nodeID)
	gen := s.tombstone(nodeID)

	s.mem.mu.RLock()
	if _, ok := s.mem.state.Nodes[nodeID]; !ok {
		s.mem.mu.RUnlock()
		return
	}
	recent := append([]SensorSnapshot(nil), s.mem.sensorHistory[nodeID]...)
	archive := append([]SensorSnapshot(nil), s.mem.sensorArchive[nodeID]...)
	s.mem.mu.RUnlock()
	if len(recent) > 5 {
		recent = recent[len(recent)-5:]
	}
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}

	if sqlTestFlushGate != nil {
		sqlTestFlushGate(nodeID)
	}

	life.Lock()
	defer life.Unlock()
	if s.tombstone(nodeID) > gen {
		// Node deleted after this flush started; reject the late writes.
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = s.repo.upsertSensorSamples(ctx, s.repo.db, nodeID, "recent", recent)
	_ = s.repo.upsertSensorSamples(ctx, s.repo.db, nodeID, "archive", archive)

	cutoff := time.Now().UTC().Add(-time.Duration(maxIntVal(s.retention.SensorHours, 24)) * time.Hour).Unix()
	_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("sensor_samples"))+" WHERE node_id = ? AND ts < ?"), nodeID, cutoff)
}

func (s *SQLStore) GetTopologyReport(nodeID string) (*protocol.NodeTopologyReport, bool) {
	return s.mem.GetTopologyReport(nodeID)
}

func (s *SQLStore) UpdateNodeMeta(nodeID string, meta NodeMeta) (*NodeRecord, error) {
	rec, err := s.mem.UpdateNodeMeta(nodeID, meta)
	if err != nil {
		return nil, err
	}
	if pErr := s.persistNodeSnapshot(nodeID); pErr != nil {
		return nil, pErr
	}
	return rec, nil
}

func (s *SQLStore) DeleteNode(nodeID string) error {
	life := s.nodeLifecycle(nodeID)
	life.Lock()
	defer life.Unlock()

	rec, ok := s.mem.GetNode(nodeID)
	if !ok {
		return fmt.Errorf("unknown node %q", nodeID)
	}
	if rec.Status == graph.StatusOnline {
		return ErrNodeOnlineDeleteForbidden
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := s.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, spec := range []struct{ table, col string }{
		{"nodes", "id"},
		{"metrics_samples", "node_id"},
		{"sensor_samples", "node_id"},
		{"kernel_logs", "node_id"},
		{"ai_endpoints", "node_id"},
	} {
		q := s.repo.rebind(fmt.Sprintf("DELETE FROM %s WHERE %s = ?", s.repo.qid(s.repo.tbl(spec.table)), s.repo.qid(spec.col)))
		if _, err := tx.ExecContext(ctx, q, nodeID); err != nil {
			return fmt.Errorf("删除节点 %s 的 %s 失败: %w", nodeID, spec.table, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交节点 %s 删除失败: %w", nodeID, err)
	}
	// Durable cascade succeeded; now drop the in-memory state.
	if err := s.mem.DeleteNode(nodeID); err != nil {
		return err
	}
	// Absorb every snapshot sequence assigned before this deletion so late
	// async commits for the deleted generation are rejected. Keep the state
	// entry (do not delete it) so the watermark survives and a re-registered
	// node gets a higher sequence and can commit again.
	s.nodeCommitMu.Lock()
	st := s.nodeCommit[nodeID]
	if st == nil {
		st = &nodeCommitState{}
		s.nodeCommit[nodeID] = st
	}
	if st.nextSeq > st.tombstone {
		st.tombstone = st.nextSeq
	}
	s.nodeCommitMu.Unlock()
	return nil
}

func (s *SQLStore) GetSensorHistory(nodeID string) []SensorSnapshot {
	return s.mem.GetSensorHistory(nodeID)
}
func (s *SQLStore) GetSensorHistory24h(nodeID string) []SensorSnapshot {
	return s.mem.GetSensorHistory24h(nodeID)
}
func (s *SQLStore) GetNodeMetricsHistory(nodeID string, sinceTS int64) []HostMetricSample {
	return s.mem.GetNodeMetricsHistory(nodeID, sinceTS)
}
func (s *SQLStore) GetNodeKernelLogs(nodeID string) []protocol.DmesgEntry {
	return s.mem.GetNodeKernelLogs(nodeID)
}

func (s *SQLStore) MergeNodeKernelLogs(nodeID string, incoming []protocol.DmesgEntry) ([]protocol.DmesgEntry, error) {
	merged, err := s.mem.MergeNodeKernelLogs(nodeID, incoming)
	if err != nil {
		return nil, err
	}
	if len(incoming) > 0 {
		life := s.nodeLifecycle(nodeID)
		gen := s.tombstone(nodeID)
		s.flushWg.Add(1)
		go func() {
			defer s.flushWg.Done()
			if sqlTestFlushGate != nil {
				sqlTestFlushGate(nodeID)
			}
			life.Lock()
			defer life.Unlock()
			if s.tombstone(nodeID) > gen {
				// Node deleted after this merge spawned; drop the late writes.
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.repo.appendKernelLogs(ctx, s.repo.db, nodeID, incoming, s.retention.KernelLines)
		}()
	}
	return merged, nil
}

func (s *SQLStore) SaveNodeLayout(nodeID string, layout map[string]NodeLayoutOverride) error {
	if err := s.mem.SaveNodeLayout(nodeID, layout); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}
func (s *SQLStore) GetNodeLayout(nodeID string) map[string]NodeLayoutOverride {
	return s.mem.GetNodeLayout(nodeID)
}

func (s *SQLStore) SetNodeStatus(nodeID string, status graph.NodeStatus) error {
	if err := s.mem.SetNodeStatus(nodeID, status); err != nil {
		return err
	}
	return s.persistNodeSnapshot(nodeID)
}

func (s *SQLStore) MarkOfflineIfExpired(cutoff time.Time) []string {
	ids := s.mem.MarkOfflineIfExpired(cutoff)
	for _, id := range ids {
		_ = s.persistNodeSnapshot(id)
	}
	return ids
}

func (s *SQLStore) ListManualAIEndpoints(nodeID string) []protocol.ManualAIEndpoint {
	return s.mem.ListManualAIEndpoints(nodeID)
}
func (s *SQLStore) GetManualAIEndpoint(id string) (protocol.ManualAIEndpoint, bool) {
	return s.mem.GetManualAIEndpoint(id)
}

func (s *SQLStore) UpsertManualAIEndpoint(ep protocol.ManualAIEndpoint) (protocol.ManualAIEndpoint, error) {
	saved, err := s.mem.UpsertManualAIEndpoint(ep)
	if err != nil {
		return saved, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := s.repo.upsertAIEndpoint(ctx, s.repo.db, saved); err != nil {
		return saved, err
	}
	return saved, nil
}

func (s *SQLStore) DeleteManualAIEndpoint(id string) error {
	if err := s.mem.DeleteManualAIEndpoint(id); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_, err := s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("ai_endpoints"))+" WHERE id = ?"), id)
	return err
}

func (s *SQLStore) Close() error {
	// Wait for outstanding async flushes so the final synchronous flush below
	// observes a quiesced store and no goroutine races the DB shutdown.
	s.flushWg.Wait()
	s.nodeCommitMu.Lock()
	s.nodeCommit = make(map[string]*nodeCommitState)
	s.nodeCommitMu.Unlock()
	s.nodeLifeMu.Lock()
	s.nodeLife = make(map[string]*sync.Mutex)
	s.nodeLifeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var errs []error
	for _, n := range s.mem.ListNodes() {
		s.mem.mu.RLock()
		rec := s.mem.state.Nodes[n.ID]
		if rec == nil {
			s.mem.mu.RUnlock()
			continue
		}
		snap := rec.deepCopy()
		var topo *protocol.NodeTopologyReport
		if t := s.mem.state.Topologies[n.ID]; t != nil {
			cp := *t
			topo = &cp
		}
		var layout map[string]NodeLayoutOverride
		if l := s.mem.state.Layouts[n.ID]; len(l) > 0 {
			layout = make(map[string]NodeLayoutOverride, len(l))
			for k, v := range l {
				layout[k] = v
			}
		}
		mRecent := append([]HostMetricSample(nil), s.mem.metricHistory[n.ID]...)
		mArchive := append([]HostMetricSample(nil), s.mem.metricArchive[n.ID]...)
		sRecent := append([]SensorSnapshot(nil), s.mem.sensorHistory[n.ID]...)
		sArchive := append([]SensorSnapshot(nil), s.mem.sensorArchive[n.ID]...)
		s.mem.mu.RUnlock()

		if err := s.repo.upsertNodeState(ctx, s.repo.db, &snap, topo, layout); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert node %s: %w", n.ID, err))
		}
		if err := s.repo.upsertMetricsSamples(ctx, s.repo.db, n.ID, "recent", mRecent); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert metrics recent %s: %w", n.ID, err))
		}
		if err := s.repo.upsertMetricsSamples(ctx, s.repo.db, n.ID, "archive", sqlMinuteMetrics(mArchive, time.Now().Unix())); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert metrics archive %s: %w", n.ID, err))
		}
		if err := s.repo.upsertSensorSamples(ctx, s.repo.db, n.ID, "recent", sRecent); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert sensors recent %s: %w", n.ID, err))
		}
		if err := s.repo.upsertSensorSamples(ctx, s.repo.db, n.ID, "archive", sArchive); err != nil {
			errs = append(errs, fmt.Errorf("close: upsert sensors archive %s: %w", n.ID, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		_ = s.repo.db.Close()
		return err
	}
	return s.repo.db.Close()
}

// ---- SQL adapters for AlertStore, AuditStore, webservicesTargetStore ----

func newSQLAlertStore(repo *sqlRepo) (*AlertStore, error) {
	st := &AlertStore{
		persistRulesFn: func(rules []AlertRule) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertRules(ctx, repo.db, rules)
		},
		persistEventsFn: func(events []AlertEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertEvents(ctx, repo.db, events)
		},
		persistWebhooksFn: func(hooks []WebhookTarget) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertWebhooks(ctx, repo.db, hooks)
		},
	}
	// R6-C：SQL 模式同样启用磁盘通知发件箱——newWebhookDispatcher 以
	// filepath.Dir(historyPath) 为数据目录初始化 AlertNotificationOutbox
	// （alerts_outbox.json 落盘），保证重启后待投递记录不丢；规则/事件/
	// Webhook 本体仍由 persistXxxFn 落 SQL，historyPath 仅作 outbox 目录锚点。
	if dd := strings.TrimSpace(repo.dataDir); dd != "" {
		st.historyPath = filepath.Join(dd, "alerts_history.json")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Rules: a successfully queried empty table may seed defaults; a failed
	// query/scan/decode must abort before anything is replaced.
	rRows, err := repo.db.QueryContext(ctx, "SELECT rule_json FROM "+repo.qid(repo.tbl("alert_rules")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_rules 失败: %w", err)
	}
	for rRows.Next() {
		var raw string
		if err := rRows.Scan(&raw); err != nil {
			_ = rRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_rules 行失败: %w", err)
		}
		var r AlertRule
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			_ = rRows.Close()
			return nil, fmt.Errorf("解码 SQL 告警规则失败: %w", err)
		}
		if r.ID == "" {
			_ = rRows.Close()
			return nil, fmt.Errorf("SQL 告警规则行缺少 id")
		}
		st.rules = append(st.rules, r)
	}
	if err := rRows.Err(); err != nil {
		_ = rRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_rules 失败: %w", err)
	}
	_ = rRows.Close()
	if len(st.rules) == 0 {
		st.rules = alertDefaultRules()
		if err := st.persistRulesLocked(); err != nil {
			return nil, err
		}
	} else if merged := mergeMissingBuiltinAlertRules(st.rules, alertDefaultRules()); len(merged) != len(st.rules) {
		// 升级补齐缺失的内置规则（含 S1 AI 规则），保留全部用户已改规则。
		st.rules = merged
		if err := st.persistRulesLocked(); err != nil {
			return nil, err
		}
	}

	// Events
	eRows, err := repo.db.QueryContext(ctx, "SELECT event_json FROM "+repo.qid(repo.tbl("alert_events"))+" ORDER BY fired_at_unix ASC")
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_events 失败: %w", err)
	}
	for eRows.Next() {
		var raw string
		if err := eRows.Scan(&raw); err != nil {
			_ = eRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_events 行失败: %w", err)
		}
		var ev AlertEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			_ = eRows.Close()
			return nil, fmt.Errorf("解码 SQL 告警事件失败: %w", err)
		}
		if ev.ID == "" {
			_ = eRows.Close()
			return nil, fmt.Errorf("SQL 告警事件行缺少 id")
		}
		st.events = append(st.events, ev)
	}
	if err := eRows.Err(); err != nil {
		_ = eRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_events 失败: %w", err)
	}
	_ = eRows.Close()

	// Webhooks
	wRows, err := repo.db.QueryContext(ctx, "SELECT webhook_json FROM "+repo.qid(repo.tbl("alert_webhooks")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL alert_webhooks 失败: %w", err)
	}
	for wRows.Next() {
		var raw string
		if err := wRows.Scan(&raw); err != nil {
			_ = wRows.Close()
			return nil, fmt.Errorf("扫描 SQL alert_webhooks 行失败: %w", err)
		}
		var wh WebhookTarget
		if err := json.Unmarshal([]byte(raw), &wh); err != nil {
			_ = wRows.Close()
			return nil, fmt.Errorf("解码 SQL Webhook 失败: %w", err)
		}
		if wh.ID == "" {
			_ = wRows.Close()
			return nil, fmt.Errorf("SQL Webhook 行缺少 id")
		}
		st.webhooks = append(st.webhooks, wh)
	}
	if err := wRows.Err(); err != nil {
		_ = wRows.Close()
		return nil, fmt.Errorf("遍历 SQL alert_webhooks 失败: %w", err)
	}
	_ = wRows.Close()

	return st, nil
}

func newSQLAuditStore(repo *sqlRepo) (*AuditStore, error) {
	st := &AuditStore{
		logger: auditDefaultLogger,
		persistEventsFn: func(events []AuditEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAuditEvents(ctx, repo.db, events)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT audit_json FROM "+repo.qid(repo.tbl("audit_events"))+" ORDER BY ts_unix ASC")
	if err != nil {
		return nil, fmt.Errorf("加载 SQL audit_events 失败: %w", err)
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描 SQL audit_events 行失败: %w", err)
		}
		var ev AuditEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解码 SQL 审计事件失败: %w", err)
		}
		if ev.ID == "" {
			_ = rows.Close()
			return nil, fmt.Errorf("SQL 审计事件行缺少 id")
		}
		st.events = append(st.events, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历 SQL audit_events 失败: %w", err)
	}
	_ = rows.Close()
	return st, nil
}

func newSQLWebservicesStore(repo *sqlRepo) (*webservicesTargetStore, error) {
	st := &webservicesTargetStore{
		targets: make(map[string][]protocol.WebSvcTargetConfig),
		persistTargetsFn: func(all map[string][]protocol.WebSvcTargetConfig) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceWebserviceTargets(ctx, repo.db, all)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT node_id, target_json FROM "+repo.qid(repo.tbl("webservices_targets")))
	if err != nil {
		return nil, fmt.Errorf("加载 SQL webservices_targets 失败: %w", err)
	}
	for rows.Next() {
		var nid, raw string
		if err := rows.Scan(&nid, &raw); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描 SQL webservices_targets 行失败: %w", err)
		}
		var cfg protocol.WebSvcTargetConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解码 SQL Web 服务目标失败: %w", err)
		}
		if cfg.ID == "" {
			_ = rows.Close()
			return nil, fmt.Errorf("SQL Web 服务目标行缺少 id")
		}
		st.targets[nid] = append(st.targets[nid], cfg)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历 SQL webservices_targets 失败: %w", err)
	}
	_ = rows.Close()
	return st, nil
}

// OpenConfiguredStores initializes either local JSON file stores or PostgreSQL/MySQL stores
// based on SystemSettings.Database and returns active driver name ("local", "postgres", "mysql").
func OpenConfiguredStores(dataDir string, dbCfg DatabaseSettingsConfig, retention RetentionConfig, logger *log.Logger) (
	Store, *AlertStore, *AuditStore, *webservicesTargetStore, string, error,
) {
	driver := strings.ToLower(strings.TrimSpace(dbCfg.Driver))
	if driver == "" || driver == "local" {
		st, err := NewFileStore(dataDir)
		return st, nil, nil, nil, "local", err
	}

	repo, err := openSQLDB(dbCfg)
	if err != nil {
		return nil, nil, nil, nil, "", err
	}
	// R6-C：SQL 模式 alertStore 的 historyPath 锚定到 dataDir（newSQLAlertStore
	// 据此设置），使 newWebhookDispatcher 初始化磁盘通知发件箱
	// （alerts_outbox.json），重启后待投递记录不丢（规则/事件/Webhook 本体仍落 SQL）。
	repo.dataDir = strings.TrimSpace(dataDir)
	sqlStore, err := NewSQLStore(repo, retention, logger)
	if err != nil {
		_ = repo.db.Close()
		return nil, nil, nil, nil, "", err
	}
	sqlStore.recoverMissingNodeSecretsFromLocal(dataDir)
	alertSt, err := newSQLAlertStore(repo)
	if err != nil {
		_ = sqlStore.Close()
		return nil, nil, nil, nil, "", err
	}
	auditSt, err := newSQLAuditStore(repo)
	if err != nil {
		_ = sqlStore.Close()
		return nil, nil, nil, nil, "", err
	}
	wsSt, err := newSQLWebservicesStore(repo)
	if err != nil {
		_ = sqlStore.Close()
		return nil, nil, nil, nil, "", err
	}
	return sqlStore, alertSt, auditSt, wsSt, repo.driver, nil
}

// pruneTargetRows clears every row from the node-scoped and token tables
// within the caller-provided query/exec interface (normally the migration
// transaction). The migration source is authoritative: rows not present in the
// source (deleted nodes, consumed tokens, orphaned metrics/sensor/kernel-log
// rows from an earlier SQL lifetime) must not survive the switch, so a
// SQL -> Local -> SQL round trip can never resurrect them.
func (r *sqlRepo) pruneTargetRows(ctx context.Context, ex sqlExec) error {
	for _, table := range []string{"nodes", "tokens", "ai_endpoints", "metrics_samples", "sensor_samples", "kernel_logs"} {
		q := "DELETE FROM " + r.qid(r.tbl(table))
		if _, err := ex.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("清理目标表 %s 失败: %w", table, err)
		}
	}
	return nil
}

// MigrateServerDataToSQL creates target tables (if missing) and copies active state from local JSON
// stores (or active Server stores) into the configured external PostgreSQL/MySQL database.
//
// R6-C（P1-03）：迁移经 beginMigration 注册进 Server 迁移生命周期——Server.Close
// 已开始关闭时拒绝（ErrServerClosing）；Close 取消 ctx 时迁移在各导出阶段之间
// 检查 ctx.Err() 整体失败，且全程使用启动时快照的 alertStore/auditStore 引用
// （必需子系统缺失即报错），绝不静默跳过告警/审计导出。
func (s *Server) MigrateToSQLDatabase(ctx context.Context, dbCfg DatabaseSettingsConfig) (*SQLMigrationSummary, error) {
	if strings.ToLower(strings.TrimSpace(dbCfg.Driver)) == "local" {
		return nil, fmt.Errorf("请选择 PostgreSQL 或 MySQL 作为迁移目标数据库")
	}
	mctx, cancel, refs, gen, err := s.beginMigration(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		cancel()
		s.endMigration(gen)
	}()
	if err := requireMigrationStores(refs); err != nil {
		return nil, err
	}
	repo, err := openSQLDB(dbCfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = repo.db.Close() }()

	if err := repo.ensureSchema(mctx); err != nil {
		return nil, err
	}
	// Everything below runs through a single transaction: prune destination rows
	// then copy all active state, committing only on full success and rolling
	// back on any error so the destination database is left untouched on failure.
	tx, err := repo.db.BeginTx(mctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := repo.pruneTargetRows(mctx, tx); err != nil {
		return nil, err
	}

	summary := &SQLMigrationSummary{Driver: repo.driver}

	// Read full node records via GetNode (ListNodes calls PublicView() which strips Secret!).
	localSecrets := loadLocalNodeSecrets(s.cfg.DataDir)
	nodes := s.store.ListNodes()
	for i := range nodes {
		n := nodes[i]
		if err := checkMigrationCtx(mctx); err != nil {
			return nil, fmt.Errorf("迁移节点 %s 前被中断: %w", n.ID, err)
		}
		fullRec, ok := s.store.GetNode(n.ID)
		if !ok || fullRec == nil {
			copyRec := n
			fullRec = &copyRec
		}
		if fullRec.Secret == "" {
			if sec := localSecrets[n.ID]; sec != "" {
				fullRec.Secret = sec
			}
		}
		topo, _ := s.store.GetTopologyReport(n.ID)
		layout := s.store.GetNodeLayout(n.ID)
		if err := repo.upsertNodeState(mctx, tx, fullRec, topo, layout); err != nil {
			return nil, fmt.Errorf("迁移节点 %s 失败: %w", n.ID, err)
		}
		summary.Nodes++

		klogs := s.store.GetNodeKernelLogs(n.ID)
		if len(klogs) > 0 {
			if err := repo.appendKernelLogs(mctx, tx, n.ID, klogs, 100000); err != nil {
				return nil, fmt.Errorf("迁移节点 %s 内核日志失败: %w", n.ID, err)
			}
			summary.KernelLogs += len(klogs)
		}
	}

	// Export tokens, manual AI endpoints, and metrics/sensors with their
	// original tier separation so the archive tier survives SQL hydration
	// (which prunes the recent tier to 24h regardless of retention config).
	var tokens []*TokenRecord
	var aiEps []protocol.ManualAIEndpoint
	type metricExport struct {
		nodeID  string
		tier    string
		samples []HostMetricSample
	}
	type sensorExport struct {
		nodeID    string
		tier      string
		snapshots []SensorSnapshot
	}
	var metricExports []metricExport
	var sensorExports []sensorExport
	switch st := s.store.(type) {
	case *FileStore:
		st.mu.RLock()
		for _, tok := range st.state.Tokens {
			tokens = append(tokens, tok)
		}
		aiEps = append(aiEps, st.state.ManualAIEndpoints...)
		for id, samples := range st.metricHistory {
			metricExports = append(metricExports, metricExport{id, "recent", append([]HostMetricSample(nil), samples...)})
		}
		for id, samples := range st.metricArchive {
			metricExports = append(metricExports, metricExport{id, "archive", append([]HostMetricSample(nil), samples...)})
		}
		for id, snaps := range st.sensorHistory {
			sensorExports = append(sensorExports, sensorExport{id, "recent", append([]SensorSnapshot(nil), snaps...)})
		}
		for id, snaps := range st.sensorArchive {
			sensorExports = append(sensorExports, sensorExport{id, "archive", append([]SensorSnapshot(nil), snaps...)})
		}
		st.mu.RUnlock()
	case *SQLStore:
		st.mem.mu.RLock()
		for _, tok := range st.mem.state.Tokens {
			tokens = append(tokens, tok)
		}
		aiEps = append(aiEps, st.mem.state.ManualAIEndpoints...)
		for id, samples := range st.mem.metricHistory {
			metricExports = append(metricExports, metricExport{id, "recent", append([]HostMetricSample(nil), samples...)})
		}
		for id, samples := range st.mem.metricArchive {
			metricExports = append(metricExports, metricExport{id, "archive", append([]HostMetricSample(nil), samples...)})
		}
		for id, snaps := range st.mem.sensorHistory {
			sensorExports = append(sensorExports, sensorExport{id, "recent", append([]SensorSnapshot(nil), snaps...)})
		}
		for id, snaps := range st.mem.sensorArchive {
			sensorExports = append(sensorExports, sensorExport{id, "archive", append([]SensorSnapshot(nil), snaps...)})
		}
		st.mem.mu.RUnlock()
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].Token < tokens[j].Token })
	for _, tok := range tokens {
		if err := checkMigrationCtx(mctx); err != nil {
			return nil, fmt.Errorf("迁移 Token 前被中断: %w", err)
		}
		if err := repo.upsertToken(mctx, tx, tok); err != nil {
			return nil, fmt.Errorf("迁移 Token 失败: %w", err)
		}
		summary.Tokens++
	}
	for _, ep := range aiEps {
		if err := repo.upsertAIEndpoint(mctx, tx, ep); err != nil {
			return nil, fmt.Errorf("迁移 AI 端点失败: %w", err)
		}
		summary.AIEndpoints++
	}
	for _, m := range metricExports {
		if err := repo.upsertMetricsSamples(mctx, tx, m.nodeID, m.tier, m.samples); err != nil {
			return nil, fmt.Errorf("迁移节点 %s %s 层指标失败: %w", m.nodeID, m.tier, err)
		}
		summary.MetricsSamples += len(m.samples)
	}
	for _, sn := range sensorExports {
		if err := repo.upsertSensorSamples(mctx, tx, sn.nodeID, sn.tier, sn.snapshots); err != nil {
			return nil, fmt.Errorf("迁移节点 %s %s 层传感器失败: %w", sn.nodeID, sn.tier, err)
		}
		summary.SensorSamples += len(sn.snapshots)
	}

	// R6-C：告警/审计导出使用 beginMigration 快照的引用（Close 摘指针
	// 后仍有效），各阶段间检查 ctx——取消即整体失败，绝不静默跳过。
	as := refs.alertStore
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("导出告警数据前被中断: %w", err)
	}
	rules := as.ListRules()
	if len(rules) > 0 {
		if err := repo.replaceAlertRules(mctx, tx, rules); err != nil {
			return nil, fmt.Errorf("迁移告警规则失败: %w", err)
		}
		summary.AlertRules = len(rules)
	}
	events, _ := as.ListEvents("")
	if len(events) > 0 {
		if err := repo.replaceAlertEvents(mctx, tx, events); err != nil {
			return nil, fmt.Errorf("迁移告警事件失败: %w", err)
		}
		summary.AlertEvents = len(events)
	}
	hooks := as.ListWebhooksInternal()
	if len(hooks) > 0 {
		if err := repo.replaceAlertWebhooks(mctx, tx, hooks); err != nil {
			return nil, fmt.Errorf("迁移 Webhook 失败: %w", err)
		}
		summary.AlertWebhooks = len(hooks)
	}

	aud := refs.auditStore
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("导出审计数据前被中断: %w", err)
	}
	aud.mu.RLock()
	audits := append([]AuditEvent(nil), aud.events...)
	aud.mu.RUnlock()
	if len(audits) > 0 {
		if err := repo.replaceAuditEvents(mctx, tx, audits); err != nil {
			return nil, fmt.Errorf("迁移审计日志失败: %w", err)
		}
		summary.AuditEvents = len(audits)
	}

	if ws := refs.wsTargets; ws != nil {
		// R7-C（P1-03）：Web 服务配置导出前检查 ctx。
		if err := checkMigrationCtx(mctx); err != nil {
			return nil, fmt.Errorf("导出 Web 服务配置前被中断: %w", err)
		}
		ws.mu.Lock()
		allWS := make(map[string][]protocol.WebSvcTargetConfig, len(ws.targets))
		for k, v := range ws.targets {
			allWS[k] = cloneTargetList(v)
			summary.WebserviceTarget += len(v)
		}
		ws.mu.Unlock()
		if len(allWS) > 0 {
			if err := repo.replaceWebserviceTargets(mctx, tx, allWS); err != nil {
				return nil, fmt.Errorf("迁移 Web 服务配置失败: %w", err)
			}
		}
	}

	// R7-C（P1-03）：提交前最终 ctx 检查——Close/请求取消到达后绝不 Commit，
	// 整体失败回滚（defer tx.Rollback），目标库保持原状。
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("提交迁移事务前被中断: %w", err)
	}
	return summary, tx.Commit()
}

// MigrateActiveStoresToLocal snapshots live SQL-backed stores back into local JSON files under dataDir
// so switching from PostgreSQL/MySQL back to "local" preserves all cluster data automatically.
//
// R6-C（P1-03）：迁移经 beginMigration 注册进 Server 迁移生命周期——Server.Close
// 已开始关闭时拒绝（ErrServerClosing）；Close 取消 ctx 时迁移在各导出阶段之间
// 检查 ctx.Err() 整体失败，且全程使用启动时快照的 alertStore/auditStore 引用
// （必需子系统缺失即报错），绝不静默跳过告警/审计导出。
func (s *Server) MigrateActiveStoresToLocal(ctx context.Context, dataDir string) (*SQLMigrationSummary, error) {
	if strings.TrimSpace(dataDir) == "" {
		return &SQLMigrationSummary{Driver: "local"}, nil
	}
	// R7-C（P1-03）：派生 ctx 来自调用方请求上下文（handlePutSettings 的
	// r.Context()），而非 context.Background——请求断开即取消迁移；
	// Server.Close 的取消经 beginMigration 叠加注入。
	mctx, cancel, refs, gen, err := s.beginMigration(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		cancel()
		s.endMigration(gen)
	}()
	if err := requireMigrationStores(refs); err != nil {
		return nil, err
	}
	// R8-D（P2-02）：准入后、任何文件系统变更/覆盖之前检查 ctx——Close/请求
	// 取消后绝不开始写盘（本地目录的 state.json/内核日志等文件可能被覆盖）。
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("本地迁移开始前被中断: %w", err)
	}
	summary := &SQLMigrationSummary{Driver: "local"}

	if sqlSt, ok := s.store.(*SQLStore); ok {
		dst, err := NewFileStore(dataDir)
		if err != nil {
			return nil, fmt.Errorf("准备本地存储目录失败: %w", err)
		}
		sqlSt.mem.mu.RLock()
		dst.mu.Lock()
		// Stage a complete authoritative destination: discard everything that
		// was loaded from disk so obsolete local nodes/tokens that no longer
		// exist in SQL cannot survive the switch.
		dst.state.Nodes = make(map[string]*NodeRecord, len(sqlSt.mem.state.Nodes))
		dst.state.Tokens = make(map[string]*TokenRecord, len(sqlSt.mem.state.Tokens))
		dst.state.Topologies = make(map[string]*protocol.NodeTopologyReport, len(sqlSt.mem.state.Topologies))
		dst.state.Layouts = make(map[string]map[string]NodeLayoutOverride, len(sqlSt.mem.state.Layouts))
		dst.state.ManualAIEndpoints = append([]protocol.ManualAIEndpoint(nil), sqlSt.mem.state.ManualAIEndpoints...)
		dst.metricHistory = make(map[string][]HostMetricSample, len(sqlSt.mem.metricHistory))
		dst.metricArchive = make(map[string][]HostMetricSample, len(sqlSt.mem.metricArchive))
		dst.sensorHistory = make(map[string][]SensorSnapshot, len(sqlSt.mem.sensorHistory))
		dst.sensorArchive = make(map[string][]SensorSnapshot, len(sqlSt.mem.sensorArchive))
		dst.kernelLogs = make(map[string][]protocol.DmesgEntry, len(sqlSt.mem.kernelLogs))
		dst.metricAcc = make(map[string]*metricAccumulator)

		for k, v := range sqlSt.mem.state.Nodes {
			cp := *v
			dst.state.Nodes[k] = &cp
			summary.Nodes++
		}
		for k, v := range sqlSt.mem.state.Tokens {
			cp := *v
			dst.state.Tokens[k] = &cp
			summary.Tokens++
		}
		for k, v := range sqlSt.mem.state.Topologies {
			cp := *v
			dst.state.Topologies[k] = &cp
		}
		for k, v := range sqlSt.mem.state.Layouts {
			cp := make(map[string]NodeLayoutOverride, len(v))
			for lk, lv := range v {
				cp[lk] = lv
			}
			dst.state.Layouts[k] = cp
		}
		summary.AIEndpoints = len(dst.state.ManualAIEndpoints)

		copiedLogs := make(map[string][]protocol.DmesgEntry, len(sqlSt.mem.kernelLogs))
		for k, v := range sqlSt.mem.metricHistory {
			dst.metricHistory[k] = append([]HostMetricSample(nil), v...)
			summary.MetricsSamples += len(v)
		}
		for k, v := range sqlSt.mem.metricArchive {
			dst.metricArchive[k] = append([]HostMetricSample(nil), v...)
		}
		for k, v := range sqlSt.mem.sensorHistory {
			dst.sensorHistory[k] = append([]SensorSnapshot(nil), v...)
			summary.SensorSamples += len(v)
		}
		for k, v := range sqlSt.mem.sensorArchive {
			dst.sensorArchive[k] = append([]SensorSnapshot(nil), v...)
		}
		for k, v := range sqlSt.mem.kernelLogs {
			copiedLogs[k] = append([]protocol.DmesgEntry(nil), v...)
			summary.KernelLogs += len(v)
		}
		dst.mu.Unlock()
		sqlSt.mem.mu.RUnlock()

		// Write each node's kernel log file directly from the snapshot and
		// remove files belonging to nodes that no longer exist.
		if dst.kernelLogsDir != "" {
			if err := os.MkdirAll(dst.kernelLogsDir, 0o700); err != nil {
				return nil, fmt.Errorf("创建内核日志目录失败: %w", err)
			}
			keep := make(map[string]bool, len(copiedLogs))
			for nid, logs := range copiedLogs {
				keep[nid] = true
				data, mErr := json.Marshal(logs)
				if mErr != nil {
					return nil, fmt.Errorf("序列化节点 %s 内核日志失败: %w", nid, mErr)
				}
				if err := dst.writeBytesAtomic(dst.kernelLogFilePath(nid), data); err != nil {
					return nil, fmt.Errorf("导出节点 %s 内核日志失败: %w", nid, err)
				}
			}
			if entries, rErr := os.ReadDir(dst.kernelLogsDir); rErr == nil {
				for _, e := range entries {
					if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
						continue
					}
					id := strings.TrimSuffix(e.Name(), ".json")
					if !keep[id] {
						_ = os.Remove(filepath.Join(dst.kernelLogsDir, e.Name()))
					}
				}
			}
		}
		if err := dst.Close(); err != nil {
			return nil, fmt.Errorf("导出本地状态文件失败: %w", err)
		}
	}

	// R6-C（P1-03）：告警/审计导出使用 beginMigration 快照的引用（Close 摘指针
	// 后仍有效），各阶段间检查 ctx——取消即整体失败，绝不静默跳过。
	as := refs.alertStore
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("导出告警数据前被中断: %w", err)
	}
	localAlerts, err := newAlertStore(dataDir)
	if err != nil {
		return nil, err
	}
	localAlerts.mu.Lock()
	localAlerts.rules = as.ListRules()
	localAlerts.events, _ = as.ListEvents("")
	localAlerts.webhooks = as.ListWebhooksInternal()
	summary.AlertRules = len(localAlerts.rules)
	summary.AlertEvents = len(localAlerts.events)
	summary.AlertWebhooks = len(localAlerts.webhooks)
	err1 := localAlerts.persistRulesLocked()
	err2 := localAlerts.persistEventsLocked()
	err3 := localAlerts.persistWebhooksLocked()
	localAlerts.mu.Unlock()
	_ = localAlerts.Close()
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, fmt.Errorf("导出本地告警文件失败: %v / %v / %v", err1, err2, err3)
	}

	aud := refs.auditStore
	// R7-C（P1-03）：进入审计导出前检查 ctx（与告警导出前的检查对称）。
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("导出审计数据前被中断: %w", err)
	}
	localAudit, err := newAuditStore(dataDir)
	if err != nil {
		return nil, err
	}
	aud.mu.RLock()
	audits := append([]AuditEvent(nil), aud.events...)
	aud.mu.RUnlock()
	localAudit.mu.Lock()
	localAudit.events = audits
	summary.AuditEvents = len(audits)
	pErr := localAudit.persistEventsLocked()
	localAudit.mu.Unlock()
	_ = localAudit.Close()
	if pErr != nil {
		return nil, fmt.Errorf("导出本地审计文件失败: %w", pErr)
	}

	if ws := refs.wsTargets; ws != nil {
		// R7-C（P1-03）：Web 服务配置导出前检查 ctx。
		if err := checkMigrationCtx(mctx); err != nil {
			return nil, fmt.Errorf("导出 Web 服务配置前被中断: %w", err)
		}
		localWS := newWebservicesTargetStore(dataDir)
		ws.mu.Lock()
		allWS := make(map[string][]protocol.WebSvcTargetConfig, len(ws.targets))
		for k, v := range ws.targets {
			allWS[k] = cloneTargetList(v)
			summary.WebserviceTarget += len(v)
		}
		ws.mu.Unlock()
		localWS.mu.Lock()
		localWS.targets = allWS
		wErr := localWS.persistLocked()
		localWS.mu.Unlock()
		if wErr != nil {
			return nil, fmt.Errorf("导出本地 Web 服务配置失败: %w", wErr)
		}
	}

	// R7-C（P1-03）：成功返回（=handlePutSettings 落盘新配置）前的最终 ctx
	// 检查——审计导出完成后 Close/请求取消到达时，迁移必须整体失败而非
	// 静默「成功」。
	if err := checkMigrationCtx(mctx); err != nil {
		return nil, fmt.Errorf("迁移完成前被中断: %w", err)
	}
	return summary, nil
}

func loadLocalNodeSecrets(dataDir string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(dataDir) == "" {
		return out
	}
	localFS, err := NewFileStore(dataDir)
	if err != nil {
		return out
	}
	localFS.mu.RLock()
	for id, rec := range localFS.state.Nodes {
		if rec != nil && rec.Secret != "" {
			out[id] = rec.Secret
		}
	}
	localFS.mu.RUnlock()
	return out
}

// recoverMissingNodeSecretsFromLocal repairs SQL node records whose Secret was stripped by an earlier
// migration bug by reading intact credentials from dataDir/state.json on startup.
func (s *SQLStore) recoverMissingNodeSecretsFromLocal(dataDir string) {
	secrets := loadLocalNodeSecrets(dataDir)
	if len(secrets) == 0 {
		return
	}
	var repaired []string
	s.mem.mu.Lock()
	for id, rec := range s.mem.state.Nodes {
		if rec != nil && rec.Secret == "" {
			if sec := secrets[id]; sec != "" {
				rec.Secret = sec
				repaired = append(repaired, id)
			}
		}
	}
	s.mem.mu.Unlock()
	if len(repaired) == 0 {
		return
	}
	for _, id := range repaired {
		_ = s.persistNodeSnapshot(id)
	}
	if s.logger != nil {
		s.logger.Printf("recovered missing secrets for %d migrated SQL node(s) from local state.json", len(repaired))
	}
}
