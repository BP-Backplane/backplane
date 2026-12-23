// sql_migration.go — 存储初始化与本地 JSON ↔ SQL 迁移（自 sql_backend.go 拆分）：OpenConfiguredStores、MigrateToSQLDatabase、MigrateActiveStoresToLocal 等。
package master

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
