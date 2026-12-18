package master

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// ProbeIntervalsConfig controls sampling, polling, timeout, and cache TTL durations.
type ProbeIntervalsConfig struct {
	HeartbeatIntervalSec   int `json:"heartbeat_interval_sec"`
	HeartbeatTimeoutSec    int `json:"heartbeat_timeout_sec"`
	TopologyIntervalSec    int `json:"topology_interval_sec"`
	AIPollIntervalSec      int `json:"ai_poll_interval_sec"`
	AlertEvalIntervalSec   int `json:"alert_eval_interval_sec"`
	WebOverviewCacheTTLSec int `json:"web_overview_cache_ttl_sec"`
	PerfCacheTTLSec        int `json:"perf_cache_ttl_sec"`
}

// UpdateSettingsConfig controls release source repository and channel preferences.
type UpdateSettingsConfig struct {
	Channel      string `json:"channel"`       // "latest" or "stable"
	RepoBaseURL  string `json:"repo_base_url"` // e.g. "https://git.itouc.cn"
	RepoOwner    string `json:"repo_owner"`    // e.g. "Backplane"
	RepoName     string `json:"repo_name"`     // e.g. "backplane"
	ReleaseToken string `json:"release_token,omitempty"`
}

// DatabaseSettingsConfig stores bootstrap storage backend selection (requires Master restart on switch).
type DatabaseSettingsConfig struct {
	Driver             string `json:"driver"` // "local" | "postgres" | "mysql"
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Database           string `json:"database"`
	Username           string `json:"username"`
	Password           string `json:"password,omitempty"`
	SSLMode            string `json:"ssl_mode"`     // postgres: disable/require/verify-full; mysql: false/true/skip-verify/preferred
	TablePrefix        string `json:"table_prefix"` // e.g. "bp_"
	MaxOpenConns       int    `json:"max_open_conns"`
	MaxIdleConns       int    `json:"max_idle_conns"`
	ConnMaxLifetimeSec int    `json:"conn_max_lifetime_sec"`
}

// AISettingsConfig toggles optional Master-side AI features.
type AISettingsConfig struct {
	// ProxyEnabled controls the L7 reverse proxy (/api/v1/ai/proxy/{service_id}/{path...})
	// used for per-IP request attribution. When disabled the proxy returns 403 and no
	// traffic is routed through Master; direct connections to inference engines are unaffected.
	ProxyEnabled bool `json:"proxy_enabled"`
}

// RetentionConfig configures automatic pruning limits for metrics, logs, and audits.
type RetentionConfig struct {
	MetricsHours int `json:"metrics_hours"`
	SensorHours  int `json:"sensor_hours"`
	KernelLines  int `json:"kernel_lines"`
	AuditMaxRows int `json:"audit_max_rows"`
	AlertMaxRows int `json:"alert_max_rows"`
}

// SystemSettings represents persisted Master + Cluster runtime settings.
type SystemSettings struct {
	Intervals ProbeIntervalsConfig   `json:"intervals"`
	Updates   UpdateSettingsConfig   `json:"updates"`
	Database  DatabaseSettingsConfig `json:"database"`
	Retention RetentionConfig        `json:"retention"`
	AI        AISettingsConfig       `json:"ai"`
}

// SystemSettingsView is the HTTP-safe redacted settings view returned to UI clients.
type SystemSettingsView struct {
	Intervals       ProbeIntervalsConfig `json:"intervals"`
	Updates         UpdateSettingsView   `json:"updates"`
	Database        DatabaseSettingsView `json:"database"`
	Retention       RetentionConfig      `json:"retention"`
	AI              AISettingsConfig     `json:"ai"`
	ActiveDBDriver  string               `json:"active_db_driver"`
	RestartRequired bool                 `json:"restart_required"`
}

type UpdateSettingsView struct {
	Channel         string `json:"channel"`
	RepoBaseURL     string `json:"repo_base_url"`
	RepoOwner       string `json:"repo_owner"`
	RepoName        string `json:"repo_name"`
	HasReleaseToken bool   `json:"has_release_token"`
}

type DatabaseSettingsView struct {
	Driver             string `json:"driver"`
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Database           string `json:"database"`
	Username           string `json:"username"`
	HasPassword        bool   `json:"has_password"`
	SSLMode            string `json:"ssl_mode"`
	TablePrefix        string `json:"table_prefix"`
	MaxOpenConns       int    `json:"max_open_conns"`
	MaxIdleConns       int    `json:"max_idle_conns"`
	ConnMaxLifetimeSec int    `json:"conn_max_lifetime_sec"`
}

// BroadcastNodeOutcome captures per-node live push result when pushing config or updates.
type BroadcastNodeOutcome struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname,omitempty"`
	OK       bool   `json:"ok"`
	Message  string `json:"message,omitempty"`
	Error    string `json:"error,omitempty"`
}

// DefaultSystemSettings builds baseline defaults honoring optional CLI heartbeat flags.
func DefaultSystemSettings(hbInterval, hbTimeout time.Duration) SystemSettings {
	hbSec := int(hbInterval.Seconds())
	if hbSec <= 0 {
		hbSec = 5
	}
	toSec := int(hbTimeout.Seconds())
	if toSec <= 0 {
		toSec = 15
	}
	if toSec <= hbSec {
		toSec = hbSec * 3
	}
	return SystemSettings{
		Intervals: ProbeIntervalsConfig{
			HeartbeatIntervalSec:   hbSec,
			HeartbeatTimeoutSec:    toSec,
			TopologyIntervalSec:    30,
			AIPollIntervalSec:      15,
			AlertEvalIntervalSec:   10,
			WebOverviewCacheTTLSec: 10,
			PerfCacheTTLSec:        60,
		},
		Updates: UpdateSettingsConfig{
			Channel:     "latest",
			RepoBaseURL: "https://git.itouc.cn",
			RepoOwner:   "Backplane",
			RepoName:    "backplane",
		},
		Database: DatabaseSettingsConfig{
			Driver:             "local",
			Host:               "127.0.0.1",
			Port:               5432,
			Database:           "backplane",
			Username:           "backplane",
			SSLMode:            "disable",
			TablePrefix:        "bp_",
			MaxOpenConns:       20,
			MaxIdleConns:       5,
			ConnMaxLifetimeSec: 300,
		},
		Retention: RetentionConfig{
			MetricsHours: 168,
			SensorHours:  24,
			KernelLines:  100000,
			AuditMaxRows: 2000,
			AlertMaxRows: 1000,
		},
		AI: AISettingsConfig{
			ProxyEnabled: true,
		},
	}
}

func normalizeAndValidateSettings(in SystemSettings, prev SystemSettings) (SystemSettings, error) {
	out := in

	// Intervals bounds validation & clamping
	if out.Intervals.HeartbeatIntervalSec < 2 || out.Intervals.HeartbeatIntervalSec > 300 {
		return out, fmt.Errorf("Agent 心跳间隔必须在 2 ~ 300 秒之间") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if out.Intervals.HeartbeatTimeoutSec < 6 || out.Intervals.HeartbeatTimeoutSec > 600 {
		return out, fmt.Errorf("离线超时判定必须在 6 ~ 600 秒之间")
	}
	if out.Intervals.HeartbeatTimeoutSec <= out.Intervals.HeartbeatIntervalSec {
		return out, fmt.Errorf("离线超时判定 (%ds) 必须大于心跳间隔 (%ds)", out.Intervals.HeartbeatTimeoutSec, out.Intervals.HeartbeatIntervalSec)
	}
	if out.Intervals.TopologyIntervalSec < 5 || out.Intervals.TopologyIntervalSec > 600 {
		return out, fmt.Errorf("拓扑/传感器刷新间隔必须在 5 ~ 600 秒之间")
	}
	if out.Intervals.AIPollIntervalSec < 5 || out.Intervals.AIPollIntervalSec > 300 {
		return out, fmt.Errorf("AI 服务采集间隔必须在 5 ~ 300 秒之间")
	}
	if out.Intervals.AlertEvalIntervalSec < 3 || out.Intervals.AlertEvalIntervalSec > 300 {
		return out, fmt.Errorf("告警规则评估间隔必须在 3 ~ 300 秒之间")
	}
	if out.Intervals.WebOverviewCacheTTLSec < 2 || out.Intervals.WebOverviewCacheTTLSec > 300 {
		return out, fmt.Errorf("Web 总览缓存 TTL 必须在 2 ~ 300 秒之间") //nolint:staticcheck // ST1005: 错误串以专有名词开头（有意保留大写）
	}
	if out.Intervals.PerfCacheTTLSec < 5 || out.Intervals.PerfCacheTTLSec > 600 {
		return out, fmt.Errorf("性能分析缓存 TTL 必须在 5 ~ 600 秒之间")
	}

	// Updates
	out.Updates.Channel = strings.ToLower(strings.TrimSpace(out.Updates.Channel))
	if out.Updates.Channel != "stable" {
		out.Updates.Channel = "latest"
	}
	out.Updates.RepoBaseURL = strings.TrimRight(strings.TrimSpace(out.Updates.RepoBaseURL), "/")
	if out.Updates.RepoBaseURL == "" {
		out.Updates.RepoBaseURL = "https://git.itouc.cn"
	}
	out.Updates.RepoOwner = strings.TrimSpace(out.Updates.RepoOwner)
	if out.Updates.RepoOwner == "" {
		out.Updates.RepoOwner = "Backplane"
	}
	out.Updates.RepoName = strings.TrimSpace(out.Updates.RepoName)
	if out.Updates.RepoName == "" {
		out.Updates.RepoName = "backplane"
	}
	if strings.TrimSpace(out.Updates.ReleaseToken) == "" {
		out.Updates.ReleaseToken = prev.Updates.ReleaseToken
	}

	// Database
	out.Database.Driver = strings.ToLower(strings.TrimSpace(out.Database.Driver))
	if out.Database.Driver == "" {
		out.Database.Driver = "local"
	}
	switch out.Database.Driver {
	case "local", "postgres", "mysql":
	default:
		return out, fmt.Errorf("不支持的数据库类型: %s", out.Database.Driver)
	}
	out.Database.Host = strings.TrimSpace(out.Database.Host)
	out.Database.Database = strings.TrimSpace(out.Database.Database)
	out.Database.Username = strings.TrimSpace(out.Database.Username)
	out.Database.TablePrefix = sanitizeTablePrefix(out.Database.TablePrefix)
	if out.Database.Port <= 0 {
		if out.Database.Driver == "mysql" {
			out.Database.Port = 3306
		} else {
			out.Database.Port = 5432
		}
	}
	if out.Database.SSLMode == "" {
		if out.Database.Driver == "mysql" {
			out.Database.SSLMode = "false"
		} else {
			out.Database.SSLMode = "disable"
		}
	}
	if out.Database.MaxOpenConns <= 0 {
		out.Database.MaxOpenConns = 20
	}
	if out.Database.MaxIdleConns <= 0 {
		out.Database.MaxIdleConns = 5
	}
	if out.Database.ConnMaxLifetimeSec <= 0 {
		out.Database.ConnMaxLifetimeSec = 300
	}
	if out.Database.Password == "" {
		out.Database.Password = prev.Database.Password
	}
	if out.Database.Driver != "local" {
		if out.Database.Host == "" || out.Database.Database == "" || out.Database.Username == "" {
			return out, fmt.Errorf("启用 %s 时 Host、数据库名与用户名均不能为空", out.Database.Driver)
		}
	}

	// Retention
	if out.Retention.MetricsHours < 1 {
		out.Retention.MetricsHours = 168
	}
	if out.Retention.SensorHours < 1 {
		out.Retention.SensorHours = 24
	}
	if out.Retention.KernelLines < 1000 {
		out.Retention.KernelLines = 100000
	}
	if out.Retention.AuditMaxRows < 100 {
		out.Retention.AuditMaxRows = 2000
	}
	if out.Retention.AlertMaxRows < 100 {
		out.Retention.AlertMaxRows = 1000
	}

	return out, nil
}

func jsonObjectHasKey(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func sanitizeTablePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "bp_"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "bp_"
	}
	res := b.String()
	if !strings.HasSuffix(res, "_") {
		res += "_"
	}
	return res
}

// SettingsStore persists SystemSettings to dataDir/settings.json atomically (0600).
type SettingsStore struct {
	mu       sync.RWMutex
	filePath string
	current  SystemSettings
}

// LoadOrInitSettings loads persisted settings or initializes from defaults.
func LoadOrInitSettings(dataDir string, hbInterval, hbTimeout time.Duration) (*SettingsStore, error) {
	def := DefaultSystemSettings(hbInterval, hbTimeout)
	st := &SettingsStore{current: def}
	if dataDir == "" {
		return st, nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建配置目录失败: %w", err)
	}
	st.filePath = filepath.Join(dataDir, "settings.json")
	raw, err := os.ReadFile(st.filePath)
	if err == nil && len(raw) > 0 {
		var saved SystemSettings
		if jErr := json.Unmarshal(raw, &saved); jErr == nil {
			// 旧版 settings.json 没有 ai 段，解码后 ProxyEnabled 为 false；
			// 为避免升级后 AI 反向代理被静默关闭，缺段时沿用默认值。
			if !jsonObjectHasKey(raw, "ai") {
				saved.AI = def.AI
			}
			if norm, nErr := normalizeAndValidateSettings(saved, def); nErr == nil {
				st.current = norm
			}
		}
	}
	return st, nil
}

// Get returns a copy of current settings including secrets (for internal Master use only).
func (st *SettingsStore) Get() SystemSettings {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.current
}

// View returns an HTTP-safe redacted settings view.
func (st *SettingsStore) View(activeDBDriver string) SystemSettingsView {
	st.mu.RLock()
	cur := st.current
	st.mu.RUnlock()
	if activeDBDriver == "" {
		activeDBDriver = "local"
	}
	return SystemSettingsView{
		Intervals: cur.Intervals,
		Updates: UpdateSettingsView{
			Channel:         cur.Updates.Channel,
			RepoBaseURL:     cur.Updates.RepoBaseURL,
			RepoOwner:       cur.Updates.RepoOwner,
			RepoName:        cur.Updates.RepoName,
			HasReleaseToken: cur.Updates.ReleaseToken != "",
		},
		Database: DatabaseSettingsView{
			Driver:             cur.Database.Driver,
			Host:               cur.Database.Host,
			Port:               cur.Database.Port,
			Database:           cur.Database.Database,
			Username:           cur.Database.Username,
			HasPassword:        cur.Database.Password != "",
			SSLMode:            cur.Database.SSLMode,
			TablePrefix:        cur.Database.TablePrefix,
			MaxOpenConns:       cur.Database.MaxOpenConns,
			MaxIdleConns:       cur.Database.MaxIdleConns,
			ConnMaxLifetimeSec: cur.Database.ConnMaxLifetimeSec,
		},
		Retention:       cur.Retention,
		AI:              cur.AI,
		ActiveDBDriver:  activeDBDriver,
		RestartRequired: cur.Database.Driver != activeDBDriver,
	}
}

// Update validates, merges blank secret fields, persists to disk, and returns saved settings.
func (st *SettingsStore) Update(next SystemSettings) (SystemSettings, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	norm, err := normalizeAndValidateSettings(next, st.current)
	if err != nil {
		return SystemSettings{}, err
	}
	if st.filePath != "" {
		raw, err := json.MarshalIndent(norm, "", "  ")
		if err != nil {
			return SystemSettings{}, err
		}
		if err := writeFileAtomic(st.filePath, raw); err != nil {
			return SystemSettings{}, fmt.Errorf("保存系统设置失败: %w", err)
		}
	}
	st.current = norm
	return norm, nil
}

// applySettingsToRuntime pushes persisted interval settings to all Master runtime loops immediately.
func (s *Server) applySettingsToRuntime(cur SystemSettings) {
	s.settingsMu.Lock()
	s.cfg.HeartbeatInterval = time.Duration(cur.Intervals.HeartbeatIntervalSec) * time.Second
	s.cfg.HeartbeatTimeout = time.Duration(cur.Intervals.HeartbeatTimeoutSec) * time.Second
	s.settingsMu.Unlock()

	if s.hub != nil {
		s.hub.SetReaperTimeout(time.Duration(cur.Intervals.HeartbeatTimeoutSec) * time.Second)
	}
	if s.aiMonitor != nil {
		s.aiMonitor.SetPollInterval(time.Duration(cur.Intervals.AIPollIntervalSec) * time.Second)
	}
	// 评估器指针经 atomic.Load 快照读取（R5-C）：与 Server.Close 的 Swap(nil)
	// 无 data race；Close 竞态下拿到 nil 则跳过——评估循环已停，无需再调节奏。
	if ev := s.alertEval.Load(); ev != nil {
		ev.SetInterval(time.Duration(cur.Intervals.AlertEvalIntervalSec) * time.Second)
	}
	s.SetWebOverviewCacheTTL(time.Duration(cur.Intervals.WebOverviewCacheTTLSec) * time.Second)
	s.SetPerfCacheTTLForTest(time.Duration(cur.Intervals.PerfCacheTTLSec) * time.Second)

	// AI 反向代理开关：热生效，无需重启。
	s.aiProxyEnabled.Store(cur.AI.ProxyEnabled)
}

func (s *Server) currentAgentIntervals() protocol.AgentIntervalsConfig {
	cur := s.settingsStore.Get()
	return protocol.AgentIntervalsConfig{
		HeartbeatIntervalSec: cur.Intervals.HeartbeatIntervalSec,
		TopologyIntervalSec:  cur.Intervals.TopologyIntervalSec,
	}
}

func (s *Server) pushIntervalsToNode(ctx context.Context, nodeID string, cfg protocol.AgentIntervalsConfig) BroadcastNodeOutcome {
	hostname := ""
	if rec, ok := s.store.GetNode(nodeID); ok {
		hostname = rec.Host.Hostname
	}
	if s.executor == nil {
		return BroadcastNodeOutcome{NodeID: nodeID, Hostname: hostname, OK: false, Error: "command executor unavailable"}
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	resp, err := s.executor.ExecuteCommand(cctx, nodeID, protocol.CommandRequest{
		Action: protocol.ActionConfigUpdate,
		Params: map[string]any{
			"heartbeat_interval_sec": cfg.HeartbeatIntervalSec,
			"topology_interval_sec":  cfg.TopologyIntervalSec,
		},
	})
	if err != nil {
		return BroadcastNodeOutcome{NodeID: nodeID, Hostname: hostname, OK: false, Error: s.redactErr(nodeID, err)}
	}
	if resp == nil || !resp.OK {
		errMsg := "下发失败"
		if resp != nil && resp.Error != "" {
			errMsg = resp.Error
		}
		return BroadcastNodeOutcome{NodeID: nodeID, Hostname: hostname, OK: false, Error: errMsg}
	}
	return BroadcastNodeOutcome{NodeID: nodeID, Hostname: hostname, OK: true, Message: resp.Output}
}

// broadcastAgentIntervals pushes updated Heartbeat & Topology intervals concurrently to all online Agents.
func (s *Server) broadcastAgentIntervals(ctx context.Context) []BroadcastNodeOutcome {
	if s.hub == nil {
		return nil
	}
	ids := s.hub.OnlineNodeIDs()
	if len(ids) == 0 {
		return []BroadcastNodeOutcome{}
	}
	cfg := s.currentAgentIntervals()
	outcomes := make([]BroadcastNodeOutcome, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, nodeID string) {
			defer wg.Done()
			outcomes[idx] = s.pushIntervalsToNode(ctx, nodeID, cfg)
		}(i, id)
	}
	wg.Wait()
	return outcomes
}
