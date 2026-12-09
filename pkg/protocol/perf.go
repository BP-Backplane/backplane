package protocol

// Perf action names used over the control channel.
const (
	// ActionPerfDeepSnapshot requests a full CPU/IO/memory/network snapshot.
	ActionPerfDeepSnapshot = "perf_deep_snapshot"
	// ActionPerfDiagnose requests an aggregated diagnostics analysis report.
	ActionPerfDiagnose = "perf_diagnose"
)

// CoreCPUStat captures per-core CPU utilization percentages (0-100) and detected anomalies.
type CoreCPUStat struct {
	// CoreID is either the aggregate "cpu" or a single core "cpu0".."cpuN".
	CoreID     string   `json:"core_id"`
	UserPct    float64  `json:"user_pct"`
	NicePct    float64  `json:"nice_pct"`
	SystemPct  float64  `json:"system_pct"`
	IdlePct    float64  `json:"idle_pct"`
	IowaitPct  float64  `json:"iowait_pct"`
	IrqPct     float64  `json:"irq_pct"`
	SoftirqPct float64  `json:"softirq_pct"`
	StealPct   float64  `json:"steal_pct"`
	BusyPct    float64  `json:"busy_pct"`
	Anomalies  []string `json:"anomalies,omitempty"` // "high_iowait","high_softirq","high_steal","single_core_saturated","high_user_or_sys"
}

// SoftirqCoreStat captures per-core softirq rates (interrupts/sec) from /proc/softirqs deltas.
type SoftirqCoreStat struct {
	CoreID        string  `json:"core_id"`
	NetRxPerSec   float64 `json:"net_rx_per_sec"`
	NetTxPerSec   float64 `json:"net_tx_per_sec"`
	BlockPerSec   float64 `json:"block_per_sec"`
	TimerPerSec   float64 `json:"timer_per_sec"`
	TaskletPerSec float64 `json:"tasklet_per_sec"`
	RcuPerSec     float64 `json:"rcu_per_sec"`
	SchedPerSec   float64 `json:"sched_per_sec"`
	TotalPerSec   float64 `json:"total_per_sec"`
}

// SoftirqDelta is a rate-converted snapshot of per-core softirq activity.
type SoftirqDelta struct {
	PerCore         []SoftirqCoreStat `json:"per_core"`
	CollectedAtUnix int64             `json:"collected_at_unix"`
}

// PSIMetric captures PSI (Pressure Stall Information) averages: Avg10/Avg60/Avg300 in
// percent-of-time-stalled, TotalUs in microseconds of total stall time.
type PSIMetric struct {
	Avg10   float64 `json:"avg10"`
	Avg60   float64 `json:"avg60"`
	Avg300  float64 `json:"avg300"`
	TotalUs float64 `json:"total_us"`
}

// PSIStats groups PSI metrics. When the kernel does not expose PSI, Available is
// false and every metric pointer is nil — callers must never fabricate values.
type PSIStats struct {
	CPUSome   *PSIMetric `json:"cpu_some"`
	CPUFull   *PSIMetric `json:"cpu_full"`
	IOSome    *PSIMetric `json:"io_some"`
	IOFull    *PSIMetric `json:"io_full"`
	MemSome   *PSIMetric `json:"mem_some"`
	MemFull   *PSIMetric `json:"mem_full"`
	Available bool       `json:"available"`
}

// ProcStatusCounters captures rates derived from /proc/stat context-switch and
// interrupt counters, plus current process state counts.
type ProcStatusCounters struct {
	CtxtPerSec   float64 `json:"ctxt_per_sec"`
	IntrPerSec   float64 `json:"intr_per_sec"`
	ProcsRunning int     `json:"procs_running"`
	ProcsBlocked int     `json:"procs_blocked"`
}

// MemPressureStats captures memory/swap pressure indicators: total & available
// byte amounts, usage percentage, and swap in/out rates.
type MemPressureStats struct {
	MemTotalBytes     uint64  `json:"mem_total_bytes"`
	MemAvailableBytes uint64  `json:"mem_available_bytes"`
	MemUsedPct        float64 `json:"mem_used_pct"`
	SwapTotalBytes    uint64  `json:"swap_total_bytes"`
	SwapFreeBytes     uint64  `json:"swap_free_bytes"`
	PswpinPerSec      float64 `json:"pswpin_per_sec"`
	PswpoutPerSec     float64 `json:"pswpout_per_sec"`
}

// NetworkPerfCounters captures TCP retransmission pressure and related counters.
type NetworkPerfCounters struct {
	RetransSegsPerSec float64 `json:"retrans_segs_per_sec"`
	OutSegsPerSec     float64 `json:"out_segs_per_sec"`
	RetransPct        float64 `json:"retrans_pct"`
	TcpEstablished    int     `json:"tcp_established"`
	TcpTimeWait       int     `json:"tcp_time_wait"`
	TcpCloseWait      int     `json:"tcp_close_wait"`
	RxDropPerSec      float64 `json:"rx_drop_per_sec"`
	TxDropPerSec      float64 `json:"tx_drop_per_sec"`
	RxErrPerSec       float64 `json:"rx_err_per_sec"`
	TxErrPerSec       float64 `json:"tx_err_per_sec"`
}

// DiskPerfStat captures per-block-device IO throughput, IOPS, utilization, and saturation level.
type DiskPerfStat struct {
	Name            string  `json:"name"` // e.g. "sda", "nvme0n1", "vda1"
	Kind            string  `json:"kind"` // "disk" or "partition"
	Model           string  `json:"model,omitempty"`
	SizeBytes       uint64  `json:"size_bytes"`
	ReadBps         uint64  `json:"read_bps"`
	WriteBps        uint64  `json:"write_bps"`
	ReadIOPS        float64 `json:"read_iops"`
	WriteIOPS       float64 `json:"write_iops"`
	InFlight        uint64  `json:"in_flight"`
	UtilPct         float64 `json:"util_pct"`
	AwaitMs         float64 `json:"await_ms"`
	SaturationLevel string  `json:"saturation_level"` // "none" | "high" | "critical"
}

// ProcessPerfItem captures per-process CPU, memory, and IO usage.
type ProcessPerfItem struct {
	Pid      int     `json:"pid"`
	Ppid     int     `json:"ppid"`
	Command  string  `json:"command"`
	State    string  `json:"state"`          // e.g. "D" (uninterruptible IO), "R" (running), "S" (sleeping)
	Unit     string  `json:"unit,omitempty"` // owning systemd unit when known
	CPUPct   float64 `json:"cpu_pct"`
	RSSBytes uint64  `json:"rss_bytes"`
	ReadBps  uint64  `json:"read_bps"`
	WriteBps uint64  `json:"write_bps"`
	Wchan    string  `json:"wchan,omitempty"` // kernel wait channel when blocked
}

// PerfSnapshot is the full aggregated performance snapshot for one collection.
// PlatformSupported indicates whether the host platform can supply the metrics;
// when false, UnavailableReason explains why and metric fields stay nil.
type PerfSnapshot struct {
	PlatformSupported bool                 `json:"platform_supported"`
	UnavailableReason string               `json:"unavailable_reason,omitempty"`
	CollectedAtUnix   int64                `json:"collected_at_unix"`
	AggregateCPU      *CoreCPUStat         `json:"aggregate_cpu"`
	PerCoreCPU        []CoreCPUStat        `json:"per_core_cpu"`
	Softirqs          *SoftirqDelta        `json:"softirqs"`
	PSI               PSIStats             `json:"psi"`
	ProcCounters      *ProcStatusCounters  `json:"proc_counters"`
	MemoryPressure    *MemPressureStats    `json:"memory_pressure"`
	NetworkPerf       *NetworkPerfCounters `json:"network_perf"`
	Disks             []DiskPerfStat       `json:"disks"`
	DStateProcesses   []ProcessPerfItem    `json:"d_state_processes"`
	TopCPUProcesses   []ProcessPerfItem    `json:"top_cpu_processes"`
	TopIOProcesses    []ProcessPerfItem    `json:"top_io_processes"`
	Warnings          []string             `json:"warnings,omitempty"`
}
