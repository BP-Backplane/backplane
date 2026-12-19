package protocol

// Web-service diagnostics action names and service kinds.
const (
	// ActionWebSvcDiscover requests automatic discovery of web-service workloads.
	ActionWebSvcDiscover = "webservices_discover"
	// ActionWebSvcMetrics requests collected metrics for configured web services.
	ActionWebSvcMetrics = "webservices_metrics"
	// ActionWebSvcTargetsSave persists user-managed web-service target configs.
	ActionWebSvcTargetsSave = "webservices_targets_save"
	// ActionWebSvcTargetsList lists saved web-service target configs (masked).
	ActionWebSvcTargetsList = "webservices_targets_list"

	// Known web-service kinds.
	WebSvcKindNginx  = "nginx"
	WebSvcKindApache = "apache"
	WebSvcKindPHPFPM = "php-fpm"
	WebSvcKindMySQL  = "mysql"
	WebSvcKindTomcat = "tomcat"
)

// WebSvcDiscovery describes one auto-discovered web-service candidate.
type WebSvcDiscovery struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"` // one of the WebSvcKind* constants
	Name           string   `json:"name"`
	UnitName       string   `json:"unit_name,omitempty"`
	PIDs           []int    `json:"pids"`
	ListenPorts    []int    `json:"listen_ports"`
	Endpoints      []string `json:"endpoints"` // candidate status endpoint URLs
	ConfigPath     string   `json:"config_path,omitempty"`
	Status         string   `json:"status,omitempty"`
	HasCredentials bool     `json:"has_credentials"`
}

// WebSvcTargetConfig is the user-managed target configuration for probing a web service.
type WebSvcTargetConfig struct {
	ID         string `json:"id"`
	NodeID     string `json:"node_id"`
	Kind       string `json:"kind"` // one of the WebSvcKind* constants
	Name       string `json:"name"`
	StatusURL  string `json:"status_url,omitempty"`
	SocketPath string `json:"socket_path,omitempty"`
	Host       string `json:"host,omitempty"`
	Port       int    `json:"port,omitempty"`
	Username   string `json:"username,omitempty"`
	// Password is write-only: it is never echoed back in read responses.
	Password string `json:"password,omitempty"`
	Enabled  bool   `json:"enabled"`
	// APIKey is optional (e.g. MySQL cloud endpoints), masked in read responses —
	// aligned with the AI endpoint api_key pattern.
	APIKey string `json:"api_key,omitempty"`
}

// WebSvcTargetView is the sanitized read-back view of WebSvcTargetConfig:
// credentials are never included, only a HasPassword flag.
type WebSvcTargetView struct {
	ID          string `json:"id"`
	NodeID      string `json:"node_id"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	StatusURL   string `json:"status_url,omitempty"`
	SocketPath  string `json:"socket_path,omitempty"`
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port,omitempty"`
	Username    string `json:"username,omitempty"`
	HasPassword bool   `json:"has_password"`
	Enabled     bool   `json:"enabled"`
	APIKey      string `json:"api_key,omitempty"`
}

// WebSvcMetric is the collected health/usage metric for one web service.
type WebSvcMetric struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Status string `json:"status"` // "healthy" | "degraded" | "down" | "partial"
	// StatusSource names the probe that produced Status, e.g. "stub_status",
	// "mod_status", "mysqladmin", "process_probe", or "unavailable".
	StatusSource       string  `json:"status_source"`
	UnavailableReason  string  `json:"unavailable_reason,omitempty"`
	CollectedAtUnix    int64   `json:"collected_at_unix"`
	WorkerCount        int     `json:"worker_count"`
	RSSBytes           uint64  `json:"rss_bytes"`
	Threads            int     `json:"threads"`
	OpenFds            int     `json:"open_fds"`
	ActiveConns        int     `json:"active_conns"`
	ListenQueue        int     `json:"listen_queue"`
	MaxChildrenReached bool    `json:"max_children_reached"`
	RequestsTotal      uint64  `json:"requests_total"`
	RequestsPerSec     float64 `json:"requests_per_sec"`
	SlowQueries        uint64  `json:"slow_queries"`
	ThreadsRunning     int     `json:"threads_running"`
	MaxConnections     int     `json:"max_connections"`
	ConnectionUsagePct float64 `json:"connection_usage_pct"`
	BufferPoolHitPct   float64 `json:"buffer_pool_hit_pct"`
	BusyWorkers        int     `json:"busy_workers"`
	IdleWorkers        int     `json:"idle_workers"`
	Reading            int     `json:"reading"`
	Writing            int     `json:"writing"`
	Waiting            int     `json:"waiting"`
	// RawDetails carries raw key-value probe output (e.g. stub_status lines) for display.
	RawDetails map[string]string `json:"raw_details,omitempty"`
}

// DiagFinding is one diagnosed issue with evidence and suggestions.
type DiagFinding struct {
	ID          string   `json:"id"`
	Category    string   `json:"category"` // "cpu" | "io" | "memory" | "network" | "web_service" | "ai"
	Severity    string   `json:"severity"` // "critical" | "warning" | "info"
	Title       string   `json:"title"`
	Summary     string   `json:"summary"`
	Evidence    []string `json:"evidence"`
	Culprits    []string `json:"culprits"`
	Suggestions []string `json:"suggestions"`
}

// PerfAnalysisReport is the aggregated diagnostics report returned by ActionPerfDiagnose.
type PerfAnalysisReport struct {
	NodeID            string         `json:"node_id"`
	AnalyzedAtUnix    int64          `json:"analyzed_at_unix"`
	PlatformSupported bool           `json:"platform_supported"`
	Snapshot          *PerfSnapshot  `json:"snapshot"`
	WebServices       []WebSvcMetric `json:"web_services"`
	Findings          []DiagFinding  `json:"findings"`
	// OverallSeverity is the highest severity among findings:
	// "critical" > "warning" > "info"; "none" when there are no findings.
	OverallSeverity string   `json:"overall_severity"`
	Warnings        []string `json:"warnings,omitempty"`
}
