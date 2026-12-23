// sql_backend_upsert.go — SQL 行写入辅助（自 sql_backend.go 拆分）：upsertNodeState…replaceWebserviceTargets 与 hashKernelLogEntry。
package master

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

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
