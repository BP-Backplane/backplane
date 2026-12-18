package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
)

func (s *Server) handleGetSystemInfo(w http.ResponseWriter, _ *http.Request) {
	started := s.cfg.StartTimeUnix
	if started <= 0 {
		started = time.Now().Unix()
	}
	exe, _ := os.Executable()
	total, online := s.store.NodeCounts()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":           buildinfo.Version,
		"commit":            buildinfo.Commit,
		"build_time":        buildinfo.BuildTime,
		"os":                runtime.GOOS,
		"arch":              runtime.GOARCH,
		"go_version":        runtime.Version(),
		"uptime_sec":        maxInt64(0, time.Now().Unix()-started),
		"executable":        exe,
		"data_dir":          s.cfg.DataDir,
		"agent_bin_dir":     s.effectiveAgentBinDir(),
		"active_db_driver":  s.activeDBDriver(),
		"restart_supported": s.cfg.RestartFn != nil,
		"total_nodes":       total,
		"online_nodes":      online,
		"hosted_agents":     s.listHostedAgentBinaries(),
	})
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func (s *Server) activeDBDriver() string {
	if s.cfg.ActiveDBDriver != "" {
		return s.cfg.ActiveDBDriver
	}
	return "local"
}

func (s *Server) handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsStore.View(s.activeDBDriver()))
}

func dbTargetChanged(a, b DatabaseSettingsConfig) bool {
	if a.Driver != b.Driver {
		return true
	}
	if b.Driver == "local" {
		return false
	}
	return a.Host != b.Host ||
		a.Port != b.Port ||
		a.Database != b.Database ||
		a.TablePrefix != b.TablePrefix
}

// migrationErrorStatus maps a migration failure to an HTTP status: server
// closing / ctx cancellation / deadline map to 503 (the migration was aborted
// by shutdown, not a bad target), everything else stays 502/500 as before.
func migrationErrorStatus(err error) int {
	if errors.Is(err, ErrServerClosing) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SystemSettings
		Broadcast   bool  `json:"broadcast"`
		AutoMigrate *bool `json:"auto_migrate,omitempty"`
	}
	raw, rErr := io.ReadAll(r.Body)
	if rErr != nil {
		writeJSONError(w, http.StatusBadRequest, "读取系统配置请求体失败")
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的系统配置 JSON: "+err.Error())
		return
	}

	prev := s.settingsStore.Get()
	// 旧版前端提交的 payload 不含 ai 段：沿用当前值，避免误关 AI 反向代理。
	if !jsonObjectHasKey(raw, "ai") {
		body.AI = prev.AI
	}
	candidate, err := normalizeAndValidateSettings(body.SystemSettings, prev)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	autoMigrate := true
	if body.AutoMigrate != nil {
		autoMigrate = *body.AutoMigrate
	}
	var migration *SQLMigrationSummary
	activeDriver := s.activeDBDriver()
	if autoMigrate && (dbTargetChanged(prev.Database, candidate.Database) || candidate.Database.Driver != activeDriver) {
		mctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		if candidate.Database.Driver != "local" {
			sum, mErr := s.MigrateToSQLDatabase(mctx, candidate.Database)
			if mErr != nil {
				// R6-C（P1-03）：迁移失败/被取消（含 Server.Close 取消）时配置
				// 一律不落盘——MigrateToSQLDatabase 内部已保证绝不静默跳过
				// 告警/审计导出；server 关闭中/取消/超时回 503，其余 502。
				writeJSONError(w, migrationErrorStatus(mErr), fmt.Sprintf("连接或自动迁移数据至 %s 失败（配置未保存）: %v", candidate.Database.Driver, mErr))
				return
			}
			migration = sum
		} else if activeDriver != "local" {
			// R7-C（P1-03）：回迁 ctx 派生自请求上下文（与 SQL 迁移的 mctx
			// 同源）：请求断开即取消回迁，Server.Close 取消经 beginMigration
			// 叠加注入；迁移内部各导出阶段检查 ctx，取消即整体失败不落盘。
			sum, mErr := s.MigrateActiveStoresToLocal(mctx, s.cfg.DataDir)
			if mErr != nil {
				// R6-C（P1-03）：回迁失败/被取消时配置一律不落盘，杜绝
				// 「迁移半途中断却保存 local 配置」。
				writeJSONError(w, migrationErrorStatus(mErr), fmt.Sprintf("回迁本地 JSON 存储失败（配置未保存）: %v", mErr))
				return
			}
			migration = sum
		}
	}

	saved, err := s.settingsStore.Update(candidate)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.applySettingsToRuntime(saved)

	var broadcast []BroadcastNodeOutcome
	if body.Broadcast {
		broadcast = s.broadcastAgentIntervals(r.Context())
	}

	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryNodeMeta,
		Action:   "settings_update",
		Status:   AuditStatusSuccess,
		Summary:  fmt.Sprintf("更新系统配置（心跳 %ds / 拓扑 %ds / DB %s）", saved.Intervals.HeartbeatIntervalSec, saved.Intervals.TopologyIntervalSec, saved.Database.Driver),
		Detail: map[string]string{
			"channel":   saved.Updates.Channel,
			"db_driver": saved.Database.Driver,
			"broadcast": fmt.Sprintf("%v", body.Broadcast),
			"migrated":  fmt.Sprintf("%v", migration != nil),
		},
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"settings":  s.settingsStore.View(s.activeDBDriver()),
		"broadcast": broadcast,
		"migration": migration,
	})
}

func (s *Server) handleBroadcastIntervals(w http.ResponseWriter, r *http.Request) {
	outcomes := s.broadcastAgentIntervals(r.Context())
	okCount := 0
	for _, o := range outcomes {
		if o.OK {
			okCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"total":     len(outcomes),
		"succeeded": okCount,
		"outcomes":  outcomes,
	})
}

func (s *Server) handleRestartMaster(w http.ResponseWriter, r *http.Request) {
	if s.cfg.RestartFn == nil {
		writeJSONError(w, http.StatusNotImplemented, "当前运行模式下未启用 Master 自重启控制器")
		return
	}
	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryService,
		Action:   "master_restart",
		Status:   AuditStatusSuccess,
		Summary:  "通过系统设置触发 Master 优雅重启",
	})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":      true,
		"message": "Master 正在优雅关闭并重启，请稍候自动重连...",
	})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(250 * time.Millisecond)
		s.cfg.RestartFn()
	}()
}

func (s *Server) handleCheckUpdates(w http.ResponseWriter, r *http.Request) {
	channel := r.URL.Query().Get("channel")
	res, err := s.CheckForUpdates(r.Context(), channel)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateMaster(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	res, err := s.ApplyMasterUpdate(ctx, body.Channel)
	if err != nil {
		s.recordAuditBestEffort(r, AuditEvent{
			Category: AuditCategoryService,
			Action:   "master_update",
			Status:   AuditStatusFailed,
			Summary:  "Master 检查并应用更新失败: " + err.Error(),
		})
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryService,
		Action:   "master_update",
		Target:   res.TargetVersion,
		Status:   AuditStatusSuccess,
		Summary:  res.Message,
	})
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBatchUpdateAgents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NodeIDs       []string `json:"node_ids"`
		TargetVersion string   `json:"target_version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的批量更新请求: "+err.Error())
		return
	}
	seen := make(map[string]struct{}, len(body.NodeIDs))
	selected := make([]string, 0, len(body.NodeIDs))
	for _, nodeID := range body.NodeIDs {
		nodeID = strings.TrimSpace(nodeID)
		if nodeID == "" {
			continue
		}
		if _, ok := seen[nodeID]; ok {
			continue
		}
		seen[nodeID] = struct{}{}
		selected = append(selected, nodeID)
	}
	if len(selected) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请至少选择一台 Agent；不会因目标为空而升级整个集群")
		return
	}
	if len(selected) > 512 {
		writeJSONError(w, http.StatusBadRequest, "单次最多可选择 512 台 Agent")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	outcomes := s.BatchUpdateAgents(ctx, selected, body.TargetVersion)
	okCount := 0
	for _, o := range outcomes {
		if o.OK {
			okCount++
		}
	}
	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryService,
		Action:   "agent_batch_update",
		Target:   body.TargetVersion,
		Status:   AuditStatusSuccess,
		Summary:  fmt.Sprintf("向 %d 台在线节点下发 Agent 自更新（成功 %d 台）", len(outcomes), okCount),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"total":     len(outcomes),
		"succeeded": okCount,
		"outcomes":  outcomes,
	})
}

func (s *Server) mergeDraftDBConfig(raw DatabaseSettingsConfig) (DatabaseSettingsConfig, error) {
	saved := s.settingsStore.Get()
	merged := saved
	merged.Database = raw
	norm, err := normalizeAndValidateSettings(merged, saved)
	if err != nil {
		return DatabaseSettingsConfig{}, err
	}
	return norm.Database, nil
}

func (s *Server) handleTestDBConnection(w http.ResponseWriter, r *http.Request) {
	var dbCfg DatabaseSettingsConfig
	if err := json.NewDecoder(r.Body).Decode(&dbCfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的数据库配置: "+err.Error())
		return
	}
	merged, err := s.mergeDraftDBConfig(dbCfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := TestSQLConnection(ctx, merged)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMigrateDB(w http.ResponseWriter, r *http.Request) {
	var dbCfg DatabaseSettingsConfig
	if err := json.NewDecoder(r.Body).Decode(&dbCfg); err != nil {
		writeJSONError(w, http.StatusBadRequest, "无效的数据库配置: "+err.Error())
		return
	}
	merged, err := s.mergeDraftDBConfig(dbCfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	sum, err := s.MigrateToSQLDatabase(ctx, merged)
	if err != nil {
		// R6-C（P1-03）：迁移失败/被取消时不落盘任何配置（本 handler 本就不写
		// settings，仅透传错误），server 关闭中/取消/超时统一 503。
		writeJSONError(w, migrationErrorStatus(err), err.Error())
		return
	}
	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryNodeMeta,
		Action:   "db_migrate",
		Target:   merged.Driver,
		Status:   AuditStatusSuccess,
		Summary:  fmt.Sprintf("已初始化 %s 表结构并迁移数据（%d 节点 / %d 审计 / %d 告警事件）", sum.Driver, sum.Nodes, sum.AuditEvents, sum.AlertEvents),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"summary": sum,
	})
}

// recordAuditBestEffort emits an audit entry via Server.auditRecord (populating Actor, ClientIP, and lock-safe store access).
func (s *Server) recordAuditBestEffort(r *http.Request, ev AuditEvent) {
	s.auditRecord(r, ev.Category, ev.Action, ev.NodeID, ev.Target, ev.Status, ev.Summary, ev.Detail)
}

// Keep filepath used in updater.go consistent if needed.
var _ = filepath.Join
