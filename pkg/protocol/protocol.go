// Package protocol defines wire contracts, headers, and framing between Master and Agent.
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

const (
	// HeaderNodeID identifies the authenticated agent node on WebSocket connect.
	HeaderNodeID = "X-Backplane-Node-ID"
	// HeaderNodeSecret carries the issued node secret on WebSocket connect.
	HeaderNodeSecret = "X-Backplane-Node-Secret"

	// MaxFrameSize guards against malformed or oversized control frames (32 MiB).
	MaxFrameSize = 32 << 20
)

// FrameType classifies control messages sent over a multiplexed Yamux stream.
type FrameType string

const (
	FrameHeartbeat      FrameType = "heartbeat"
	FrameHostUpdate     FrameType = "host_update"
	FrameTopologyReport FrameType = "topology_report"
	FrameCommandReq     FrameType = "command_req"
	FrameCommandResp    FrameType = "command_resp"
	FrameTerminalOpen   FrameType = "terminal_open"
	FrameFileDownload   FrameType = "file_download"
	FrameFileUpload     FrameType = "file_upload"
	FrameAck            FrameType = "ack"
	FrameError          FrameType = "error"
)

// DMIInfo captures SMBIOS hardware vendor and board identifiers when available.
type DMIInfo struct {
	SysVendor   string `json:"sys_vendor,omitempty"`
	ProductName string `json:"product_name,omitempty"`
	BoardName   string `json:"board_name,omitempty"`
	BIOSVersion string `json:"bios_version,omitempty"`
}

// VirtPlatformInfo describes whether the host runs a hypervisor platform (e.g. pve).
type VirtPlatformInfo struct {
	Platform string `json:"platform,omitempty"` // "pve", "kvm", "none"
	Version  string `json:"version,omitempty"`
}

// BMCInfo records the local physical BMC interface reported by the host's own IPMI device.
type BMCInfo struct {
	IP              string `json:"ip,omitempty"`
	MAC             string `json:"mac,omitempty"`
	Channel         int    `json:"channel,omitempty"`
	Source          string `json:"source,omitempty"`
	FirmwareVersion string `json:"firmware_version,omitempty"`
}

// StoragePartition captures usage for one deduplicated local filesystem mount.
type StoragePartition struct {
	Device     string `json:"device"`
	MountPoint string `json:"mount_point"`
	FSType     string `json:"fs_type,omitempty"`
	TotalBytes uint64 `json:"total_bytes"`
	UsedBytes  uint64 `json:"used_bytes"`
}

// HostSummary captures baseline OS, hardware, and network identity for a node.
type HostSummary struct {
	Hostname          string             `json:"hostname"`
	OS                string             `json:"os"`
	OSPretty          string             `json:"os_pretty,omitempty"`
	Kernel            string             `json:"kernel"`
	Arch              string             `json:"arch"`
	CPUCores          int                `json:"cpu_cores"`
	CPUModel          string             `json:"cpu_model,omitempty"`
	MemTotalBytes     uint64             `json:"mem_total_bytes"`
	MemUsedBytes      uint64             `json:"mem_used_bytes"`
	StorageTotalBytes uint64             `json:"storage_total_bytes,omitempty"`
	StorageUsedBytes  uint64             `json:"storage_used_bytes,omitempty"`
	StoragePartitions []StoragePartition `json:"storage_partitions,omitempty"`
	UptimeSec         uint64             `json:"uptime_sec"`
	DMI               DMIInfo            `json:"dmi,omitempty"`
	Virtualization    VirtPlatformInfo   `json:"virtualization,omitempty"`
	BMC               BMCInfo            `json:"bmc,omitempty"`
	PrimaryIPs        []string           `json:"primary_ips,omitempty"`
	PrimaryCIDRs      []string           `json:"primary_cidrs,omitempty"`
	TunnelIPs         []string           `json:"tunnel_ips,omitempty"`
}

// SensorReading represents a single hardware sensor measurement (temperature, fan RPM, or power).
type SensorReading struct {
	Name   string  `json:"name"`
	Kind   string  `json:"kind"` // "temp", "fan", "power"
	Value  float64 `json:"value"`
	Unit   string  `json:"unit"`
	Source string  `json:"source,omitempty"`
}

// PortBinding records a listening network socket and its owning process.
type PortBinding struct {
	Proto   string `json:"proto"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	PID     int    `json:"pid,omitempty"`
	Process string `json:"process,omitempty"`
}

// HCCSLinkMetric captures per-port Huawei Ascend HCCS link lane/speed/traffic/error telemetry.
type HCCSLinkMetric struct {
	PortIndex    int    `json:"port_index"`
	LaneMode     int    `json:"lane_mode,omitempty"`
	LinkLaneMask string `json:"link_lane_mask,omitempty"`
	ActiveLanes  int    `json:"active_lanes"`
	SpeedGbps    int    `json:"speed_gbps"`
	TxPackets    uint64 `json:"tx_packets,omitempty"`
	TxBytes      uint64 `json:"tx_bytes,omitempty"`
	RxPackets    uint64 `json:"rx_packets,omitempty"`
	RxBytes      uint64 `json:"rx_bytes,omitempty"`
	RetryCount   uint64 `json:"retry_count,omitempty"`
	ErrorCount   uint64 `json:"error_count,omitempty"`
}

// HCCSCardStatus summarizes all HCCS interconnect ports on a single Ascend NPU card.
type HCCSCardStatus struct {
	HealthStatus   string           `json:"health_status"`
	ActiveLinks    int              `json:"active_links"`
	TotalLinks     int              `json:"total_links"`
	LaneMode       int              `json:"lane_mode,omitempty"`
	SpeedPerLink   int              `json:"speed_per_link_gbps,omitempty"`
	TotalSpeedGbps int              `json:"total_speed_gbps"`
	TotalTxBytes   uint64           `json:"total_tx_bytes,omitempty"`
	TotalRxBytes   uint64           `json:"total_rx_bytes,omitempty"`
	TotalRetries   uint64           `json:"total_retries,omitempty"`
	TotalErrors    uint64           `json:"total_errors,omitempty"`
	FirstErrorLane string           `json:"first_error_lane,omitempty"`
	Links          []HCCSLinkMetric `json:"links,omitempty"`
}

// GPUInterconnectStatus summarizes per-card interconnect link health and bandwidth across
// NVIDIA NVLink, MetaX MetaXLink/PCIe, Huawei HCCS, and AMD xGMI.
type GPUInterconnectStatus struct {
	Protocol         string  `json:"protocol"`      // e.g. "NVLink", "MetaXLink", "PCIe", "HCCS", "xGMI"
	HealthStatus     string  `json:"health_status"` // "OK" | "Degraded" | "Down"
	ActiveLinks      int     `json:"active_links"`
	TotalLinks       int     `json:"total_links"`
	LinkDetail       string  `json:"link_detail,omitempty"`        // e.g. "25.8 GB/s/L", "Gen4 x16"
	SpeedGbps        int     `json:"speed_gbps,omitempty"`         // unidirectional aggregate Gbps
	BandwidthUniGBs  float64 `json:"bandwidth_uni_gbs,omitempty"`  // unidirectional aggregate GB/s
	BandwidthBidiGBs float64 `json:"bandwidth_bidi_gbs,omitempty"` // bidirectional aggregate GB/s
	LiveTxMBs        float64 `json:"live_tx_mbs,omitempty"`        // real-time TX MB/s
	LiveRxMBs        float64 `json:"live_rx_mbs,omitempty"`        // real-time RX MB/s
	TotalTxBytes     uint64  `json:"total_tx_bytes,omitempty"`     // cumulative TX bytes
	TotalRxBytes     uint64  `json:"total_rx_bytes,omitempty"`     // cumulative RX bytes
	TotalRetries     uint64  `json:"total_retries,omitempty"`      // replay / retry counters
	TotalErrors      uint64  `json:"total_errors,omitempty"`       // recovery / CRC / uncorrectable errors
}

// GPUDynamicMetric captures live utilization, thermal, power, and ECC counters for a GPU.
type GPUDynamicMetric struct {
	Vendor         string                 `json:"vendor,omitempty"` // "nvidia", "huawei", "metax"
	Index          int                    `json:"index"`
	BDF            string                 `json:"bdf"`
	Name           string                 `json:"name"`
	VBIOS          string                 `json:"vbios,omitempty"`
	DriverVersion  string                 `json:"driver_version,omitempty"`
	UtilGPU        float64                `json:"util_gpu_pct"`
	UtilMem        float64                `json:"util_mem_pct"`
	MemUsedMB      uint64                 `json:"mem_used_mb"`
	MemTotalMB     uint64                 `json:"mem_total_mb"`
	TempC          float64                `json:"temp_c"`
	PowerW         float64                `json:"power_w"`
	PowerLimitW    float64                `json:"power_limit_w"`
	ECCCorrected   uint64                 `json:"ecc_corrected"`
	ECCUncorrected uint64                 `json:"ecc_uncorrected"`
	HCCS           *HCCSCardStatus        `json:"hccs,omitempty"`
	Interconnect   *GPUInterconnectStatus `json:"interconnect,omitempty"`
}

// RAIDMember describes a single physical disk or partition inside a RAID array.
type RAIDMember struct {
	Slot         string `json:"slot,omitempty"`
	Device       string `json:"device"`
	Role         string `json:"role,omitempty"`
	State        string `json:"state"`
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	SizeText     string `json:"size_text,omitempty"`
	Protocol     string `json:"protocol,omitempty"`
	TempC        int    `json:"temp_c,omitempty"`
	PowerOnHours int    `json:"power_on_hours,omitempty"`
	// Inferred marks members whose array assignment was guessed (capacity/geometry heuristics)
	// rather than read from a controller mapping table.
	Inferred bool `json:"inferred,omitempty"`
}

// RAIDArray captures software (mdadm/ZFS) or hardware RAID array health and member disks.
type RAIDArray struct {
	Device       string       `json:"device"`
	Name         string       `json:"name,omitempty"`
	Kind         string       `json:"kind"` // "mdadm", "zfs", "hwraid"
	Level        string       `json:"level"`
	State        string       `json:"state"`
	SizeText     string       `json:"size_text,omitempty"`
	UsedText     string       `json:"used_text,omitempty"`
	ChunkSize    string       `json:"chunk_size,omitempty"`
	Layout       string       `json:"layout,omitempty"`
	UUID         string       `json:"uuid,omitempty"`
	TotalDisks   int          `json:"total_disks"`
	ActiveDisks  int          `json:"active_disks"`
	WorkingDisks int          `json:"working_disks,omitempty"`
	FailedDisks  int          `json:"failed_disks,omitempty"`
	SpareDisks   int          `json:"spare_disks,omitempty"`
	SyncAction   string       `json:"sync_action,omitempty"`
	SyncProgress float64      `json:"sync_progress,omitempty"`
	Members      []RAIDMember `json:"members,omitempty"`
	// StateSource says where State came from: "controller" (reported by the RAID controller),
	// "members" (derived from member disk states because the controller does not report it),
	// or empty for software RAID.
	StateSource string `json:"state_source,omitempty"`
	// ControllerDisks is the number of physical disks seen on the controller when per-volume
	// membership could not be resolved.
	ControllerDisks int `json:"controller_disks,omitempty"`
}

// DmesgEntry represents one parsed line from kernel `dmesg -T -x`.
type DmesgEntry struct {
	Facility string `json:"facility,omitempty"`
	Level    string `json:"level"`
	Time     string `json:"time,omitempty"`
	Message  string `json:"message"`
	// Source marks where the entry originated (e.g. "dmesg", "journal", "kmsg"); empty for legacy producers.
	Source string `json:"source,omitempty"`
}

// BmcPowerRequest 携带远程 BMC 电源操作指令（on/off/cycle）。
// Controller 冻结的跨轨道公共契约：为下游轨道（任务 9/10/3 等）预留，请勿随意改字段。
type BmcPowerRequest struct {
	TargetIP  string `json:"target_ip"`
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`
	Operation string `json:"operation"` // "on", "off", "cycle"
	Confirm   bool   `json:"confirm,omitempty"`
}

// BmcErrorKind 对批量探测失败原因做归一化分类。
type BmcErrorKind string

const (
	BmcErrorTimeout     BmcErrorKind = "timeout"
	BmcErrorAuth        BmcErrorKind = "auth"
	BmcErrorUnreachable BmcErrorKind = "unreachable"
	BmcErrorTLS         BmcErrorKind = "tls"
	BmcErrorOther       BmcErrorKind = "other"
)

// BmcBatchProbeRequest 请求 Master 对一批 BMC IP 做有界并发 Redfish 探测。
// Controller 冻结的跨轨道公共契约：为下游轨道（任务 9/10/3 等）预留，请勿随意改字段。
type BmcBatchProbeRequest struct {
	IPs []string `json:"ips"`
}

// BmcBatchProbeItem 汇总单个 BMC IP 的探测结果与失败分类。
type BmcBatchProbeItem struct {
	IP        string       `json:"ip"`
	OK        bool         `json:"ok"`
	Error     string       `json:"error,omitempty"`
	ErrorKind BmcErrorKind `json:"error_kind,omitempty"`
	ElapsedMs int64        `json:"elapsed_ms"`
}

// BmcBatchProbeResponse 按请求顺序返回全部 IP 的批量探测结果。
type BmcBatchProbeResponse struct {
	Results []BmcBatchProbeItem `json:"results"`
}

// NodeTopologyReport carries a node's hardware/virtualization subgraph, sensors, and ports.
type NodeTopologyReport struct {
	NodeID              string              `json:"node_id"`
	CollectedAt         int64               `json:"collected_at_unix"`
	TopologyHash        string              `json:"topology_hash"`
	Graph               graph.TopologyGraph `json:"graph"`
	Sensors             []SensorReading     `json:"sensors,omitempty"`
	ListeningPorts      []PortBinding       `json:"listening_ports,omitempty"`
	SystemdServiceCount int                 `json:"systemd_service_count,omitempty"`
	GPUMetrics          []GPUDynamicMetric  `json:"gpu_metrics,omitempty"`
	KernelAlerts        []string            `json:"kernel_alerts,omitempty"`
	RAIDArrays          []RAIDArray         `json:"raid_arrays,omitempty"`
}

// EnrollRequest is sent by an unconfigured agent to register with a one-time or reusable token.
type EnrollRequest struct {
	Token        string      `json:"token"`
	AgentVersion string      `json:"agent_version"`
	Host         HostSummary `json:"host"`
}

// EnrollResponse returns the persistent node identity and runtime configuration.
type EnrollResponse struct {
	NodeID               string `json:"node_id"`
	NodeSecret           string `json:"node_secret"`
	HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
}

// InterfaceThroughput captures per-NIC RX/TX rates and resolved IPv4 addresses.
type InterfaceThroughput struct {
	Name   string   `json:"name"`
	Master string   `json:"master,omitempty"`
	IPs    []string `json:"ips,omitempty"`
	RxBps  float64  `json:"rx_bps"`
	TxBps  float64  `json:"tx_bps"`
}

// HeartbeatPayload is emitted periodically by an agent over the control stream.
type HeartbeatPayload struct {
	NodeID            string                `json:"node_id"`
	AgentVersion      string                `json:"agent_version,omitempty"`
	TimestampUnix     int64                 `json:"timestamp_unix"`
	UptimeSec         uint64                `json:"uptime_sec"`
	MemUsedBytes      uint64                `json:"mem_used_bytes"`
	CPUUsagePct       float64               `json:"cpu_usage_pct,omitempty"`
	StorageTotalBytes uint64                `json:"storage_total_bytes,omitempty"`
	StorageUsedBytes  uint64                `json:"storage_used_bytes,omitempty"`
	StoragePartitions []StoragePartition    `json:"storage_partitions,omitempty"`
	NetRxBps          float64               `json:"net_rx_bps,omitempty"`
	NetTxBps          float64               `json:"net_tx_bps,omitempty"`
	DiskReadBps       uint64                `json:"disk_read_bps,omitempty"`
	DiskWriteBps      uint64                `json:"disk_write_bps,omitempty"`
	DiskIOPS          float64               `json:"disk_iops,omitempty"`
	NetInterfaces     []InterfaceThroughput `json:"net_interfaces,omitempty"`
	LatencyMs         float64               `json:"latency_ms,omitempty"`
	Load1             float64               `json:"load1"`
	Load5             float64               `json:"load5"`
	Load15            float64               `json:"load15"`
}

// CommandRequest is pushed from Master to an Agent over a dedicated Yamux stream.
type CommandRequest struct {
	Action string         `json:"action"`
	Params map[string]any `json:"params,omitempty"`
}

// CommandResponse carries execution output and structured telemetry back to Master.
type CommandResponse struct {
	OK     bool           `json:"ok"`
	Output string         `json:"output,omitempty"`
	Data   map[string]any `json:"data,omitempty"`
	Error  string         `json:"error,omitempty"`
	// Code 是可选的结构化结果分类（omitempty，向后兼容）：Master 据此区分
	// 「后端不可用/旧版本不支持」与「检查执行失败」等语义（P1-15）。
	Code string `json:"code,omitempty"`
}

// Frame is the length-prefixed JSON envelope exchanged on the Yamux control stream.
type Frame struct {
	Type    FrameType       `json:"type"`
	Seq     uint64          `json:"seq,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   string          `json:"error,omitempty"`
}

// NewFrame marshals payload into a typed control Frame.
func NewFrame(frameType FrameType, seq uint64, payload any) (*Frame, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal frame payload: %w", err)
		}
		raw = b
	}
	return &Frame{
		Type:    frameType,
		Seq:     seq,
		Payload: raw,
	}, nil
}

// WriteFrame writes a 4-byte big-endian length-prefixed JSON frame to w.
func WriteFrame(w io.Writer, f *Frame) error {
	if f == nil {
		return errors.New("frame is nil")
	}
	body, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("marshal frame: %w", err)
	}
	if len(body) > MaxFrameSize {
		return fmt.Errorf("frame size %d exceeds max %d", len(body), MaxFrameSize)
	}

	pkt := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(pkt[:4], uint32(len(body)))
	copy(pkt[4:], body)
	_, err = w.Write(pkt)
	return err
}

// ReadFrame reads a 4-byte big-endian length-prefixed JSON frame from r.
func ReadFrame(r io.Reader) (*Frame, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(lenBuf[:])
	if size == 0 || size > MaxFrameSize {
		return nil, fmt.Errorf("invalid frame size %d", size)
	}

	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}

	var f Frame
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, fmt.Errorf("unmarshal frame: %w", err)
	}
	return &f, nil
}
