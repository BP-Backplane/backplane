package master

// 设置解析与校验的表驱动单测：覆盖 normalizeAndValidateSettings 全部边界分支、
// sanitizeTablePrefix、DefaultSystemSettings、LoadOrInitSettings 各加载形态。
// 均为纯逻辑测试，不触碰磁盘上的运行中服务（仅用 t.TempDir）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func baseSettings() SystemSettings {
	return DefaultSystemSettings(5*time.Second, 15*time.Second)
}

func TestSanitizeTablePrefix(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "bp_"},
		{"   ", "bp_"},
		{"bp", "bp_"},
		{"bp_", "bp_"},
		{"my_bp", "my_bp_"},
		{"a-b!c", "abc_"},
		{"!!!", "bp_"},
		{"  Spaced  ", "Spaced_"},
	}
	for _, c := range cases {
		if got := sanitizeTablePrefix(c.in); got != c.want {
			t.Errorf("sanitizeTablePrefix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDefaultSystemSettings(t *testing.T) {
	// 默认值路径。
	s := DefaultSystemSettings(5*time.Second, 15*time.Second)
	if s.Intervals.HeartbeatIntervalSec != 5 || s.Intervals.HeartbeatTimeoutSec != 15 {
		t.Fatalf("unexpected defaults: %+v", s.Intervals)
	}
	if s.Database.Driver != "local" || s.Updates.Channel != "latest" {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	// 非法/零值回退：心跳按 5s，超时按心跳 *3。
	s = DefaultSystemSettings(0, 0)
	if s.Intervals.HeartbeatIntervalSec != 5 || s.Intervals.HeartbeatTimeoutSec != 15 {
		t.Fatalf("zero intervals fallback failed: %+v", s.Intervals)
	}
	s = DefaultSystemSettings(10*time.Second, 10*time.Second)
	if s.Intervals.HeartbeatTimeoutSec != 30 {
		t.Fatalf("timeout <= heartbeat must scale to 3x: %+v", s.Intervals)
	}
}

func TestNormalizeAndValidateSettingsValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		mut  func(s *SystemSettings)
	}{
		{"heartbeat too small", func(s *SystemSettings) { s.Intervals.HeartbeatIntervalSec = 1 }},
		{"heartbeat too large", func(s *SystemSettings) { s.Intervals.HeartbeatIntervalSec = 301 }},
		{"timeout too small", func(s *SystemSettings) { s.Intervals.HeartbeatTimeoutSec = 5 }},
		{"timeout too large", func(s *SystemSettings) { s.Intervals.HeartbeatTimeoutSec = 601 }},
		{"timeout <= heartbeat", func(s *SystemSettings) {
			s.Intervals.HeartbeatIntervalSec = 20
			s.Intervals.HeartbeatTimeoutSec = 20
		}},
		{"topology too small", func(s *SystemSettings) { s.Intervals.TopologyIntervalSec = 4 }},
		{"topology too large", func(s *SystemSettings) { s.Intervals.TopologyIntervalSec = 601 }},
		{"ai poll too small", func(s *SystemSettings) { s.Intervals.AIPollIntervalSec = 4 }},
		{"ai poll too large", func(s *SystemSettings) { s.Intervals.AIPollIntervalSec = 301 }},
		{"alert eval too small", func(s *SystemSettings) { s.Intervals.AlertEvalIntervalSec = 2 }},
		{"alert eval too large", func(s *SystemSettings) { s.Intervals.AlertEvalIntervalSec = 301 }},
		{"web ttl too small", func(s *SystemSettings) { s.Intervals.WebOverviewCacheTTLSec = 1 }},
		{"web ttl too large", func(s *SystemSettings) { s.Intervals.WebOverviewCacheTTLSec = 301 }},
		{"perf ttl too small", func(s *SystemSettings) { s.Intervals.PerfCacheTTLSec = 4 }},
		{"perf ttl too large", func(s *SystemSettings) { s.Intervals.PerfCacheTTLSec = 601 }},
		{"unsupported driver", func(s *SystemSettings) { s.Database.Driver = "oracle" }},
		{"postgres missing host", func(s *SystemSettings) {
			s.Database.Driver = "postgres"
			s.Database.Host = "  "
		}},
		{"postgres missing database", func(s *SystemSettings) {
			s.Database.Driver = "postgres"
			s.Database.Host = "db"
			s.Database.Database = ""
		}},
		{"postgres missing username", func(s *SystemSettings) {
			s.Database.Driver = "postgres"
			s.Database.Host = "db"
			s.Database.Database = "backplane"
			s.Database.Username = ""
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := baseSettings()
			c.mut(&s)
			if _, err := normalizeAndValidateSettings(s, baseSettings()); err == nil {
				t.Fatalf("expected validation error for %s", c.name)
			}
		})
	}
}

func TestNormalizeAndValidateSettingsDefaults(t *testing.T) {
	prev := baseSettings()
	prev.Updates.ReleaseToken = "tok"
	prev.Database.Password = "pw"

	in := SystemSettings{
		Intervals: ProbeIntervalsConfig{
			HeartbeatIntervalSec: 10, HeartbeatTimeoutSec: 30,
			TopologyIntervalSec: 60, AIPollIntervalSec: 30,
			AlertEvalIntervalSec: 30, WebOverviewCacheTTLSec: 30, PerfCacheTTLSec: 60,
		},
		Updates: UpdateSettingsConfig{Channel: " STABLE ", RepoBaseURL: "https://gitea.example.com/"},
		// Database 全零值：应回退默认端口/SSL/连接池参数。
	}

	out, err := normalizeAndValidateSettings(in, prev)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if out.Updates.Channel != "stable" {
		t.Errorf("channel = %q, want stable", out.Updates.Channel)
	}
	if out.Updates.RepoBaseURL != "https://gitea.example.com" {
		t.Errorf("repo base url not trimmed: %q", out.Updates.RepoBaseURL)
	}
	if out.Updates.RepoOwner != "Backplane" || out.Updates.RepoName != "backplane" {
		t.Errorf("repo owner/name fallback failed: %+v", out.Updates)
	}
	if out.Updates.ReleaseToken != "tok" {
		t.Errorf("release token must be preserved from prev: %q", out.Updates.ReleaseToken)
	}
	// 空 driver → local；local 不要求 host/库/用户非空。
	if out.Database.Driver != "local" || out.Database.Port != 5432 || out.Database.SSLMode != "disable" {
		t.Errorf("local defaults failed: %+v", out.Database)
	}
	if out.Database.MaxOpenConns != 20 || out.Database.MaxIdleConns != 5 || out.Database.ConnMaxLifetimeSec != 300 {
		t.Errorf("pool defaults failed: %+v", out.Database)
	}
	if out.Database.Password != "pw" {
		t.Errorf("password must be preserved from prev: %q", out.Database.Password)
	}
	// Retention 默认值兜底。
	if out.Retention.MetricsHours != 168 || out.Retention.SensorHours != 24 ||
		out.Retention.KernelLines != 100000 || out.Retention.AuditMaxRows != 2000 || out.Retention.AlertMaxRows != 1000 {
		t.Errorf("retention defaults failed: %+v", out.Retention)
	}

	// mysql 专属默认：端口 3306、SSL false。
	in.Database.Driver = " MYSQL "
	in.Database.Host = "db"
	in.Database.Database = "bp"
	in.Database.Username = "bp"
	out, err = normalizeAndValidateSettings(in, prev)
	if err != nil {
		t.Fatalf("normalize mysql: %v", err)
	}
	if out.Database.Driver != "mysql" || out.Database.Port != 3306 || out.Database.SSLMode != "false" {
		t.Errorf("mysql defaults failed: %+v", out.Database)
	}
}

func TestLoadOrInitSettingsForms(t *testing.T) {
	// 空 dataDir：纯内存，无文件。
	st, err := LoadOrInitSettings("", 5*time.Second, 15*time.Second)
	if err != nil {
		t.Fatalf("empty dir: %v", err)
	}
	if st.Get().Database.Driver != "local" || st.filePath != "" {
		t.Fatalf("unexpected in-memory store: %+v", st.Get())
	}

	dir := t.TempDir()
	// 文件不存在：用默认值初始化。
	st, err = LoadOrInitSettings(dir, 5*time.Second, 15*time.Second)
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if st.Get().Intervals.HeartbeatIntervalSec != 5 {
		t.Fatalf("unexpected init: %+v", st.Get())
	}

	// 空文件：保持默认。
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrInitSettings(dir, 5*time.Second, 15*time.Second); err != nil {
		t.Fatalf("empty file: %v", err)
	}

	// 损坏 JSON：回退默认。
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = LoadOrInitSettings(dir, 5*time.Second, 15*time.Second)
	if err != nil {
		t.Fatalf("corrupt file: %v", err)
	}
	if st.Get().Intervals.HeartbeatIntervalSec != 5 {
		t.Fatalf("corrupt file must fall back to defaults: %+v", st.Get())
	}

	// 合法文件但值非法（校验失败）：同样回退默认。
	bad := baseSettings()
	bad.Intervals.HeartbeatIntervalSec = 1
	raw, _ := json.Marshal(bad)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = LoadOrInitSettings(dir, 5*time.Second, 15*time.Second)
	if err != nil {
		t.Fatalf("invalid saved values: %v", err)
	}
	if st.Get().Intervals.HeartbeatIntervalSec != 5 {
		t.Fatalf("invalid saved values must fall back to defaults: %+v", st.Get())
	}

	// Update 校验失败不修改当前值。
	if _, err := st.Update(bad); err == nil {
		t.Fatal("expected Update validation failure")
	}
	if st.Get().Intervals.HeartbeatIntervalSec != 5 {
		t.Fatalf("failed Update must not mutate state: %+v", st.Get())
	}
}
