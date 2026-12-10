package master

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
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
	db     *sql.DB
	driver string // "postgres" | "mysql"
	prefix string
}

func openSQLDB(cfg DatabaseSettingsConfig) (*sqlRepo, error) {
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

func (r *sqlRepo) ensureSchema(ctx context.Context) error {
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

	ddls := []string{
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
			reusable TINYINT NOT NULL DEFAULT 1,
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

	for _, ddl := range ddls {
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

func (r *sqlRepo) upsertNodeState(ctx context.Context, rec *NodeRecord, topo *protocol.NodeTopologyReport, layout map[string]NodeLayoutOverride) error {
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
	_, err = r.db.ExecContext(ctx, q, rec.ID, rec.Secret, string(rec.Status), rec.LastSeen.UTC().Unix(), string(recJSON), string(topoJSON), string(layoutJSON))
	return err
}

func (r *sqlRepo) upsertToken(ctx context.Context, tok *TokenRecord) error {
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
	_, err = r.db.ExecContext(ctx, q, tok.Token, reusable, tok.CreatedAt.UTC().Unix(), exp, string(raw))
	return err
}

func (r *sqlRepo) upsertAIEndpoint(ctx context.Context, ep protocol.ManualAIEndpoint) error {
	raw, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	q := r.upsertStmt("ai_endpoints", []string{"id", "node_id", "endpoint_json"}, []string{"id"})
	_, err = r.db.ExecContext(ctx, q, ep.ID, ep.NodeID, string(raw))
	return err
}

func (r *sqlRepo) upsertMetricsSamples(ctx context.Context, nodeID, tier string, samples []HostMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	q := r.upsertStmt("metrics_samples", []string{"node_id", "tier", "ts", "sample_json"}, []string{"node_id", "tier", "ts"})
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func (r *sqlRepo) upsertSensorSamples(ctx context.Context, nodeID, tier string, snaps []SensorSnapshot) error {
	if len(snaps) == 0 {
		return nil
	}
	q := r.upsertStmt("sensor_samples", []string{"node_id", "tier", "ts", "snapshot_json"}, []string{"node_id", "tier", "ts"})
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func hashKernelLogEntry(e protocol.DmesgEntry) string {
	h := sha256.Sum256([]byte(e.Time + "|" + e.Facility + "|" + e.Level + "|" + e.Message))
	return hex.EncodeToString(h[:16])
}

func (r *sqlRepo) appendKernelLogs(ctx context.Context, nodeID string, entries []protocol.DmesgEntry, retainLines int) error {
	if len(entries) == 0 {
		return nil
	}
	q := r.upsertStmt("kernel_logs", []string{"node_id", "entry_hash", "entry_json"}, []string{"node_id", "entry_hash"})
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	if err := tx.Commit(); err != nil {
		return err
	}
	if retainLines > 0 {
		// Prune excess oldest kernel logs for this node best-effort.
		pruneQ := fmt.Sprintf(
			"DELETE FROM %s WHERE node_id = ? AND seq_id NOT IN (SELECT seq_id FROM (SELECT seq_id FROM %s WHERE node_id = ? ORDER BY seq_id DESC LIMIT %d) t)",
			r.qid(r.tbl("kernel_logs")), r.qid(r.tbl("kernel_logs")), retainLines,
		)
		_, _ = r.db.ExecContext(ctx, r.rebind(pruneQ), nodeID, nodeID)
	}
	return nil
}

func (r *sqlRepo) replaceAlertRules(ctx context.Context, rules []AlertRule) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func (r *sqlRepo) replaceAlertEvents(ctx context.Context, events []AlertEvent) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func (r *sqlRepo) replaceAlertWebhooks(ctx context.Context, hooks []WebhookTarget) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func (r *sqlRepo) replaceAuditEvents(ctx context.Context, events []AuditEvent) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
}

func (r *sqlRepo) replaceWebserviceTargets(ctx context.Context, all map[string][]protocol.WebSvcTargetConfig) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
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
	return tx.Commit()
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
			return err
		}
		var rec NodeRecord
		if json.Unmarshal([]byte(recRaw), &rec) == nil && rec.ID != "" {
			if rec.Secret == "" && nodeSecret != "" {
				rec.Secret = nodeSecret
			}
			s.mem.state.Nodes[rec.ID] = &rec
		}
		if topoRaw != "" && topoRaw != "null" {
			var topo protocol.NodeTopologyReport
			if json.Unmarshal([]byte(topoRaw), &topo) == nil && topo.NodeID != "" {
				s.mem.state.Topologies[topo.NodeID] = &topo
			}
		}
		if layoutRaw != "" && layoutRaw != "{}" {
			var layout map[string]NodeLayoutOverride
			if json.Unmarshal([]byte(layoutRaw), &layout) == nil && len(layout) > 0 {
				s.mem.state.Layouts[id] = layout
			}
		}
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
			return err
		}
		var tok TokenRecord
		if json.Unmarshal([]byte(raw), &tok) == nil && tok.Token != "" {
			s.mem.state.Tokens[tok.Token] = &tok
		}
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
			return err
		}
		var ep protocol.ManualAIEndpoint
		if json.Unmarshal([]byte(raw), &ep) == nil && ep.ID != "" {
			s.mem.state.ManualAIEndpoints = append(s.mem.state.ManualAIEndpoints, ep)
		}
	}

	// 4. Metrics & Sensors (bounded retention)
	now := time.Now().Unix()
	since := now - s.mem.metricRetention
	mRows, err := s.repo.db.QueryContext(ctx, s.repo.rebind("SELECT node_id, tier, sample_json FROM "+s.repo.qid(s.repo.tbl("metrics_samples"))+" WHERE ts >= ? AND (tier = ? OR ts >= ?) ORDER BY ts ASC"), since, "archive", now-metricFineRetentionSec)
	if err == nil {
		defer func() { _ = mRows.Close() }()
		for mRows.Next() {
			var nid, tier, raw string
			if mRows.Scan(&nid, &tier, &raw) == nil {
				var smp HostMetricSample
				if json.Unmarshal([]byte(raw), &smp) == nil {
					if tier == "archive" {
						s.mem.metricArchive[nid] = append(s.mem.metricArchive[nid], smp)
					} else {
						s.mem.metricHistory[nid] = append(s.mem.metricHistory[nid], smp)
					}
				}
			}
		}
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
	if err == nil {
		defer func() { _ = sRows.Close() }()
		for sRows.Next() {
			var nid, tier, raw string
			if sRows.Scan(&nid, &tier, &raw) == nil {
				var snap SensorSnapshot
				if json.Unmarshal([]byte(raw), &snap) == nil {
					if tier == "archive" {
						s.mem.sensorArchive[nid] = append(s.mem.sensorArchive[nid], snap)
					} else {
						s.mem.sensorHistory[nid] = append(s.mem.sensorHistory[nid], snap)
					}
				}
			}
		}
	}

	// 5. Kernel logs
	kRows, err := s.repo.db.QueryContext(ctx, "SELECT node_id, entry_json FROM "+s.repo.qid(s.repo.tbl("kernel_logs"))+" ORDER BY seq_id ASC")
	if err == nil {
		defer func() { _ = kRows.Close() }()
		for kRows.Next() {
			var nid, raw string
			if kRows.Scan(&nid, &raw) == nil {
				var entry protocol.DmesgEntry
				if json.Unmarshal([]byte(raw), &entry) == nil {
					s.mem.kernelLogs[nid] = append(s.mem.kernelLogs[nid], entry)
				}
			}
		}
	}

	return nil
}

func maxIntVal(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (s *SQLStore) persistNodeSnapshot(nodeID string) error {
	s.mem.mu.RLock()
	rec := s.mem.state.Nodes[nodeID]
	topo := s.mem.state.Topologies[nodeID]
	layout := s.mem.state.Layouts[nodeID]
	s.mem.mu.RUnlock()
	if rec == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return s.repo.upsertNodeState(ctx, rec, topo, layout)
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
		if err := s.repo.upsertToken(ctx, rec); err != nil {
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
		if err := s.repo.upsertToken(ctx, rec); err != nil {
			return "", err
		}
	}
	return tok, nil
}

func (s *SQLStore) ValidateAndConsumeToken(token string) (bool, error) {
	ok, err := s.mem.ValidateAndConsumeToken(token)
	if !ok || err != nil {
		return ok, err
	}
	s.mem.mu.RLock()
	_, stillExists := s.mem.state.Tokens[token]
	s.mem.mu.RUnlock()
	if !stillExists {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind("DELETE FROM "+s.repo.qid(s.repo.tbl("tokens"))+" WHERE token = ?"), token)
	}
	return true, nil
}

func (s *SQLStore) SaveNode(rec *NodeRecord) error {
	if err := s.mem.SaveNode(rec); err != nil {
		return err
	}
	return s.persistNodeSnapshot(rec.ID)
}

func (s *SQLStore) GetNode(id string) (*NodeRecord, bool) { return s.mem.GetNode(id) }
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
		go s.flushNodeMetricsToSQL(nodeID)
	}
	return nil
}

func (s *SQLStore) flushNodeMetricsToSQL(nodeID string) {
	_ = s.persistNodeSnapshot(nodeID)

	s.mem.mu.RLock()
	recent := append([]HostMetricSample(nil), s.mem.metricHistory[nodeID]...)
	archive := append([]HostMetricSample(nil), s.mem.metricArchive[nodeID]...)
	s.mem.mu.RUnlock()

	if len(recent) > 10 {
		recent = recent[len(recent)-10:]
	}
	archive = sqlMinuteMetrics(archive, time.Now().Unix())
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.repo.upsertMetricsSamples(ctx, nodeID, "recent", recent)
	_ = s.repo.upsertMetricsSamples(ctx, nodeID, "archive", archive)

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
		go s.flushNodeSensorsToSQL(nodeID)
	}
	return nil
}

func (s *SQLStore) flushNodeSensorsToSQL(nodeID string) {
	s.mem.mu.RLock()
	recent := append([]SensorSnapshot(nil), s.mem.sensorHistory[nodeID]...)
	archive := append([]SensorSnapshot(nil), s.mem.sensorArchive[nodeID]...)
	s.mem.mu.RUnlock()
	if len(recent) > 5 {
		recent = recent[len(recent)-5:]
	}
	if len(archive) > 5 {
		archive = archive[len(archive)-5:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = s.repo.upsertSensorSamples(ctx, nodeID, "recent", recent)
	_ = s.repo.upsertSensorSamples(ctx, nodeID, "archive", archive)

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
	if err := s.mem.DeleteNode(nodeID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tbl := range []string{"nodes", "metrics_samples", "sensor_samples", "kernel_logs", "ai_endpoints"} {
		col := "node_id"
		if tbl == "nodes" {
			col = "id"
		}
		_, _ = s.repo.db.ExecContext(ctx, s.repo.rebind(fmt.Sprintf("DELETE FROM %s WHERE %s = ?", s.repo.qid(s.repo.tbl(tbl)), col)), nodeID)
	}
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
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.repo.appendKernelLogs(ctx, nodeID, incoming, s.retention.KernelLines)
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
	if err := s.repo.upsertAIEndpoint(ctx, saved); err != nil {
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, n := range s.mem.ListNodes() {
		s.mem.mu.RLock()
		rec := s.mem.state.Nodes[n.ID]
		topo := s.mem.state.Topologies[n.ID]
		layout := s.mem.state.Layouts[n.ID]
		mRecent := append([]HostMetricSample(nil), s.mem.metricHistory[n.ID]...)
		mArchive := append([]HostMetricSample(nil), s.mem.metricArchive[n.ID]...)
		sRecent := append([]SensorSnapshot(nil), s.mem.sensorHistory[n.ID]...)
		sArchive := append([]SensorSnapshot(nil), s.mem.sensorArchive[n.ID]...)
		s.mem.mu.RUnlock()

		_ = s.repo.upsertNodeState(ctx, rec, topo, layout)
		_ = s.repo.upsertMetricsSamples(ctx, n.ID, "recent", mRecent)
		_ = s.repo.upsertMetricsSamples(ctx, n.ID, "archive", sqlMinuteMetrics(mArchive, time.Now().Unix()))
		_ = s.repo.upsertSensorSamples(ctx, n.ID, "recent", sRecent)
		_ = s.repo.upsertSensorSamples(ctx, n.ID, "archive", sArchive)
	}
	return s.repo.db.Close()
}

// ---- SQL adapters for AlertStore, AuditStore, webservicesTargetStore ----

func newSQLAlertStore(repo *sqlRepo) (*AlertStore, error) {
	st := &AlertStore{
		persistRulesFn: func(rules []AlertRule) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertRules(ctx, rules)
		},
		persistEventsFn: func(events []AlertEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertEvents(ctx, events)
		},
		persistWebhooksFn: func(hooks []WebhookTarget) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAlertWebhooks(ctx, hooks)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Rules
	rRows, err := repo.db.QueryContext(ctx, "SELECT rule_json FROM "+repo.qid(repo.tbl("alert_rules")))
	if err == nil {
		defer func() { _ = rRows.Close() }()
		for rRows.Next() {
			var raw string
			if rRows.Scan(&raw) == nil {
				var r AlertRule
				if json.Unmarshal([]byte(raw), &r) == nil && r.ID != "" {
					st.rules = append(st.rules, r)
				}
			}
		}
	}
	if len(st.rules) == 0 {
		st.rules = alertDefaultRules()
		if err := st.persistRulesLocked(); err != nil {
			return nil, err
		}
	}

	// Events
	eRows, err := repo.db.QueryContext(ctx, "SELECT event_json FROM "+repo.qid(repo.tbl("alert_events"))+" ORDER BY fired_at_unix ASC")
	if err == nil {
		defer func() { _ = eRows.Close() }()
		for eRows.Next() {
			var raw string
			if eRows.Scan(&raw) == nil {
				var ev AlertEvent
				if json.Unmarshal([]byte(raw), &ev) == nil && ev.ID != "" {
					st.events = append(st.events, ev)
				}
			}
		}
	}

	// Webhooks
	wRows, err := repo.db.QueryContext(ctx, "SELECT webhook_json FROM "+repo.qid(repo.tbl("alert_webhooks")))
	if err == nil {
		defer func() { _ = wRows.Close() }()
		for wRows.Next() {
			var raw string
			if wRows.Scan(&raw) == nil {
				var wh WebhookTarget
				if json.Unmarshal([]byte(raw), &wh) == nil && wh.ID != "" {
					st.webhooks = append(st.webhooks, wh)
				}
			}
		}
	}

	return st, nil
}

func newSQLAuditStore(repo *sqlRepo) (*AuditStore, error) {
	st := &AuditStore{
		logger: auditDefaultLogger,
		persistEventsFn: func(events []AuditEvent) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceAuditEvents(ctx, events)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT audit_json FROM "+repo.qid(repo.tbl("audit_events"))+" ORDER BY ts_unix ASC")
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if rows.Scan(&raw) == nil {
				var ev AuditEvent
				if json.Unmarshal([]byte(raw), &ev) == nil && ev.ID != "" {
					st.events = append(st.events, ev)
				}
			}
		}
	}
	return st, nil
}

func newSQLWebservicesStore(repo *sqlRepo) (*webservicesTargetStore, error) {
	st := &webservicesTargetStore{
		targets: make(map[string][]protocol.WebSvcTargetConfig),
		persistTargetsFn: func(all map[string][]protocol.WebSvcTargetConfig) error {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			return repo.replaceWebserviceTargets(ctx, all)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := repo.db.QueryContext(ctx, "SELECT node_id, target_json FROM "+repo.qid(repo.tbl("webservices_targets")))
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var nid, raw string
			if rows.Scan(&nid, &raw) == nil {
				var cfg protocol.WebSvcTargetConfig
				if json.Unmarshal([]byte(raw), &cfg) == nil && cfg.ID != "" {
					st.targets[nid] = append(st.targets[nid], cfg)
				}
			}
		}
	}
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

// MigrateServerDataToSQL creates target tables (if missing) and copies active state from local JSON
// stores (or active Server stores) into the configured external PostgreSQL/MySQL database.
func (s *Server) MigrateToSQLDatabase(ctx context.Context, dbCfg DatabaseSettingsConfig) (*SQLMigrationSummary, error) {
	if strings.ToLower(strings.TrimSpace(dbCfg.Driver)) == "local" {
		return nil, fmt.Errorf("请选择 PostgreSQL 或 MySQL 作为迁移目标数据库")
	}
	repo, err := openSQLDB(dbCfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = repo.db.Close() }()

	if err := repo.ensureSchema(ctx); err != nil {
		return nil, err
	}

	summary := &SQLMigrationSummary{Driver: repo.driver}

	// Read full node records via GetNode (ListNodes calls PublicView() which strips Secret!).
	localSecrets := loadLocalNodeSecrets(s.cfg.DataDir)
	nodes := s.store.ListNodes()
	for i := range nodes {
		n := nodes[i]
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
		if err := repo.upsertNodeState(ctx, fullRec, topo, layout); err != nil {
			return nil, fmt.Errorf("迁移节点 %s 失败: %w", n.ID, err)
		}
		summary.Nodes++

		metrics := s.store.GetNodeMetricsHistory(n.ID, 0)
		if len(metrics) > 0 {
			if err := repo.upsertMetricsSamples(ctx, n.ID, "recent", metrics); err != nil {
				return nil, fmt.Errorf("迁移节点 %s 指标失败: %w", n.ID, err)
			}
			summary.MetricsSamples += len(metrics)
		}
		sensors := s.store.GetSensorHistory(n.ID)
		if len(sensors) > 0 {
			if err := repo.upsertSensorSamples(ctx, n.ID, "recent", sensors); err != nil {
				return nil, fmt.Errorf("迁移节点 %s 传感器历史失败: %w", n.ID, err)
			}
			summary.SensorSamples += len(sensors)
		}
		klogs := s.store.GetNodeKernelLogs(n.ID)
		if len(klogs) > 0 {
			if err := repo.appendKernelLogs(ctx, n.ID, klogs, 100000); err != nil {
				return nil, fmt.Errorf("迁移节点 %s 内核日志失败: %w", n.ID, err)
			}
			summary.KernelLogs += len(klogs)
		}
	}

	// Export tokens + manual AI endpoints cleanly
	var tokens []*TokenRecord
	var aiEps []protocol.ManualAIEndpoint
	switch st := s.store.(type) {
	case *FileStore:
		st.mu.RLock()
		for _, tok := range st.state.Tokens {
			tokens = append(tokens, tok)
		}
		aiEps = append(aiEps, st.state.ManualAIEndpoints...)
		st.mu.RUnlock()
	case *SQLStore:
		st.mem.mu.RLock()
		for _, tok := range st.mem.state.Tokens {
			tokens = append(tokens, tok)
		}
		aiEps = append(aiEps, st.mem.state.ManualAIEndpoints...)
		st.mem.mu.RUnlock()
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].Token < tokens[j].Token })
	for _, tok := range tokens {
		if err := repo.upsertToken(ctx, tok); err != nil {
			return nil, fmt.Errorf("迁移 Token 失败: %w", err)
		}
		summary.Tokens++
	}
	for _, ep := range aiEps {
		if err := repo.upsertAIEndpoint(ctx, ep); err != nil {
			return nil, fmt.Errorf("迁移 AI 端点失败: %w", err)
		}
		summary.AIEndpoints++
	}

	if s.alertStore != nil {
		rules := s.alertStore.ListRules()
		if len(rules) > 0 {
			if err := repo.replaceAlertRules(ctx, rules); err != nil {
				return nil, fmt.Errorf("迁移告警规则失败: %w", err)
			}
			summary.AlertRules = len(rules)
		}
		events, _ := s.alertStore.ListEvents("")
		if len(events) > 0 {
			if err := repo.replaceAlertEvents(ctx, events); err != nil {
				return nil, fmt.Errorf("迁移告警事件失败: %w", err)
			}
			summary.AlertEvents = len(events)
		}
		hooks := s.alertStore.ListWebhooksInternal()
		if len(hooks) > 0 {
			if err := repo.replaceAlertWebhooks(ctx, hooks); err != nil {
				return nil, fmt.Errorf("迁移 Webhook 失败: %w", err)
			}
			summary.AlertWebhooks = len(hooks)
		}
	}

	if s.auditStore != nil {
		s.auditStore.mu.RLock()
		audits := append([]AuditEvent(nil), s.auditStore.events...)
		s.auditStore.mu.RUnlock()
		if len(audits) > 0 {
			if err := repo.replaceAuditEvents(ctx, audits); err != nil {
				return nil, fmt.Errorf("迁移审计日志失败: %w", err)
			}
			summary.AuditEvents = len(audits)
		}
	}

	if s.wsTargets != nil {
		s.wsTargets.mu.Lock()
		allWS := make(map[string][]protocol.WebSvcTargetConfig, len(s.wsTargets.targets))
		for k, v := range s.wsTargets.targets {
			allWS[k] = cloneTargetList(v)
			summary.WebserviceTarget += len(v)
		}
		s.wsTargets.mu.Unlock()
		if len(allWS) > 0 {
			if err := repo.replaceWebserviceTargets(ctx, allWS); err != nil {
				return nil, fmt.Errorf("迁移 Web 服务配置失败: %w", err)
			}
		}
	}

	return summary, nil
}

// MigrateActiveStoresToLocal snapshots live SQL-backed stores back into local JSON files under dataDir
// so switching from PostgreSQL/MySQL back to "local" preserves all cluster data automatically.
func (s *Server) MigrateActiveStoresToLocal(dataDir string) (*SQLMigrationSummary, error) {
	if strings.TrimSpace(dataDir) == "" {
		return &SQLMigrationSummary{Driver: "local"}, nil
	}
	summary := &SQLMigrationSummary{Driver: "local"}

	if sqlSt, ok := s.store.(*SQLStore); ok {
		dst, err := NewFileStore(dataDir)
		if err != nil {
			return nil, fmt.Errorf("准备本地存储目录失败: %w", err)
		}
		sqlSt.mem.mu.RLock()
		dst.mu.Lock()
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
		dst.state.ManualAIEndpoints = append([]protocol.ManualAIEndpoint(nil), sqlSt.mem.state.ManualAIEndpoints...)
		summary.AIEndpoints = len(dst.state.ManualAIEndpoints)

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
		copiedLogs := make(map[string][]protocol.DmesgEntry, len(sqlSt.mem.kernelLogs))
		for k, v := range sqlSt.mem.kernelLogs {
			copiedLogs[k] = append([]protocol.DmesgEntry(nil), v...)
			summary.KernelLogs += len(v)
		}
		dst.mu.Unlock()
		sqlSt.mem.mu.RUnlock()

		// Persist all kernel logs + state/metrics/sensors cleanly to disk.
		for nid, logs := range copiedLogs {
			_, _ = dst.MergeNodeKernelLogs(nid, logs)
		}
		if err := dst.Close(); err != nil {
			return nil, fmt.Errorf("导出本地状态文件失败: %w", err)
		}
	}

	if s.alertStore != nil {
		localAlerts, err := newAlertStore(dataDir)
		if err != nil {
			return nil, err
		}
		localAlerts.mu.Lock()
		localAlerts.rules = s.alertStore.ListRules()
		localAlerts.events, _ = s.alertStore.ListEvents("")
		localAlerts.webhooks = s.alertStore.ListWebhooksInternal()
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
	}

	if s.auditStore != nil {
		localAudit, err := newAuditStore(dataDir)
		if err != nil {
			return nil, err
		}
		s.auditStore.mu.RLock()
		audits := append([]AuditEvent(nil), s.auditStore.events...)
		s.auditStore.mu.RUnlock()
		localAudit.mu.Lock()
		localAudit.events = audits
		summary.AuditEvents = len(audits)
		pErr := localAudit.persistEventsLocked()
		localAudit.mu.Unlock()
		_ = localAudit.Close()
		if pErr != nil {
			return nil, fmt.Errorf("导出本地审计文件失败: %w", pErr)
		}
	}

	if s.wsTargets != nil {
		localWS := newWebservicesTargetStore(dataDir)
		s.wsTargets.mu.Lock()
		allWS := make(map[string][]protocol.WebSvcTargetConfig, len(s.wsTargets.targets))
		for k, v := range s.wsTargets.targets {
			allWS[k] = cloneTargetList(v)
			summary.WebserviceTarget += len(v)
		}
		s.wsTargets.mu.Unlock()
		localWS.mu.Lock()
		localWS.targets = allWS
		wErr := localWS.persistLocked()
		localWS.mu.Unlock()
		if wErr != nil {
			return nil, fmt.Errorf("导出本地 Web 服务配置失败: %w", wErr)
		}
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
