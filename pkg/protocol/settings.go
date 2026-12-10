package protocol

// Settings & lifecycle management command actions sent from Master to Agents.
const (
	ActionConfigUpdate       = "config_update"
	ActionAgentSelfUpdate    = "agent_self_update"
	ActionAgentSelfUninstall = "agent_self_uninstall"
)

// AgentIntervalsConfig carries dynamic sampling intervals pushed from Master to Agents.
type AgentIntervalsConfig struct {
	HeartbeatIntervalSec int `json:"heartbeat_interval_sec"`
	TopologyIntervalSec  int `json:"topology_interval_sec"`
}

// AgentSelfUpdateRequest instructs an Agent to download, verify, replace itself, and restart.
type AgentSelfUpdateRequest struct {
	DownloadURL    string `json:"download_url"`
	SHA256URL      string `json:"sha256_url,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	TargetVersion  string `json:"target_version,omitempty"`
}
