// sql_backend_schema.go — SQL 连接/表结构层（自 sql_backend.go 拆分）：连接测试与迁移汇总类型、sqlRepo/sqlExec 辅助、openSQLDB、表名/引用/重绑定、schema DDL 与 ensureSchema、TestSQLConnection。
package master

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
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
