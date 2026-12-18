//go:build linux

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type linuxProcInfo struct {
	PID         int
	PPID        int
	Cmdline     string
	ContainerID string
	SystemdUnit string
	RSSBytes    uint64
	UptimeSec   uint64
}

type dockerContainerInfo struct {
	ID     string
	Name   string
	Image  string
	Status string
	Ports  string
}

var (
	dockerCgroupRe  = regexp.MustCompile(`(?:docker[-/]|containers/|cri-containerd[-/]|libpod-)([0-9a-f]{12,64})`)
	systemdCgroupRe = regexp.MustCompile(`([A-Za-z0-9@._-]+\.service)`)
	ssPidRe         = regexp.MustCompile(`pid=(\d+)`)
)

// CollectAIServicesSnapshot discovers running AI inference servers, routers, Ollama, ComfyUI, Triton,
// and GPU training workloads on Linux (both bare processes/systemd and Docker containers), correlates
// GPU/NPU VRAM across worker child processes, and scrapes live /v1/models + Prometheus /metrics.
func CollectAIServicesSnapshot(ctx context.Context, manuals []protocol.ManualAIEndpoint) protocol.AIServicesSnapshot {
	snap := protocol.AIServicesSnapshot{
		CollectedAtUnix: time.Now().UTC().Unix(),
		Services:        []protocol.AIServiceRecord{},
	}

	// 1. Collect GPU/NPU dynamic metrics and active compute processes in parallel.
	var (
		gpus      []protocol.GPUDynamicMetric
		gpuProcs  []protocol.AIGPUProcess
		dockers   map[string]dockerContainerInfo
		portByPID map[int][]listenEndpoint
		wg        sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		gpus, _, _ = topology.CollectGPUInfo()
	}()
	go func() {
		defer wg.Done()
		gpuProcs = collectLinuxGPUProcesses(ctx)
	}()
	go func() {
		defer wg.Done()
		dockers = listRunningDockerContainers(ctx)
	}()
	go func() {
		defer wg.Done()
		portByPID = collectListeningPortsByPID(ctx)
	}()
	wg.Wait()

	snap.GPUs = gpus
	snap.GPUProcesses = gpuProcs

	// 2. Scan /proc for cmdlines, PPIDs, container IDs, systemd units, RSS, uptime.
	procs := scanLinuxProcesses()

	// 3. Map GPU compute PIDs to their owning container ID or root ancestor PID.
	gpuByContainer := make(map[string][]protocol.AIGPUProcess)
	gpuByPID := make(map[int][]protocol.AIGPUProcess)
	for _, gp := range gpuProcs {
		gpuByPID[gp.PID] = append(gpuByPID[gp.PID], gp)
		if p, ok := procs[gp.PID]; ok && p.ContainerID != "" {
			gpuByContainer[p.ContainerID] = append(gpuByContainer[p.ContainerID], gp)
		}
	}

	// Build child->parent map to roll up worker GPU memory under parent process when not containerized.
	childrenByPPID := make(map[int][]int, len(procs))
	for pid, p := range procs {
		childrenByPPID[p.PPID] = append(childrenByPPID[p.PPID], pid)
	}
	collectSubtreeGPU := func(rootPID int) []protocol.AIGPUProcess {
		var res []protocol.AIGPUProcess
		visited := make(map[int]bool)
		queue := []int{rootPID}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			res = append(res, gpuByPID[cur]...)
			queue = append(queue, childrenByPPID[cur]...)
		}
		return res
	}

	// 4. Identify candidate AI services.
	var services []protocol.AIServiceRecord
	claimedContainers := make(map[string]bool)
	claimedPIDs := make(map[int]bool)
	seenEndpoints := make(map[string]bool)

	// Sort PIDs ascending so parent API servers / container entrypoints are evaluated before worker forks.
	pids := make([]int, 0, len(procs))
	for pid := range procs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)

	for _, pid := range pids {
		p := procs[pid]
		if p.Cmdline == "" {
			continue
		}
		lowCmd := strings.ToLower(p.Cmdline)
		// Skip internal worker forks (vLLM TP workers, multiprocessing spawn, docker CLI wrappers).
		if strings.Contains(lowCmd, "vllm::worker") ||
			strings.Contains(lowCmd, "multiprocessing.spawn") ||
			strings.Contains(lowCmd, "multiprocessing.resource_tracker") ||
			strings.HasPrefix(lowCmd, "docker run ") ||
			strings.HasPrefix(lowCmd, "docker exec ") {
			continue
		}
		if p.ContainerID != "" && claimedContainers[p.ContainerID] {
			continue
		}
		// Skip child of an already-claimed non-container process.
		if p.ContainerID == "" && isDescendantOfAny(pid, procs, claimedPIDs) {
			continue
		}

		cName, cImage := "", ""
		if p.ContainerID != "" {
			if dc, ok := dockers[p.ContainerID]; ok {
				cName = dc.Name
				cImage = dc.Image
			}
		}

		// Determine listening port for this PID (or its children inside the same container).
		var primaryListen listenEndpoint
		if eps := portByPID[pid]; len(eps) > 0 {
			primaryListen = pickBestAIEndpoint(eps)
		}

		// Aggregate VRAM for this candidate.
		var attachedGPU []protocol.AIGPUProcess
		if p.ContainerID != "" {
			attachedGPU = gpuByContainer[p.ContainerID]
		} else {
			attachedGPU = collectSubtreeGPU(pid)
		}
		vramSum, gpuIndices, vendor := summarizeGPUProcs(attachedGPU)

		cls := ClassifyAIProcess(p.Cmdline, cName, primaryListen.Port, vramSum)
		if !cls.Matched {
			continue
		}

		// Avoid matching helper kv-master/kv-meta containers that don't expose an inference API or use GPU.
		if cls.Engine == "router" && primaryListen.Port == 0 && vramSum == 0 {
			continue
		}

		if p.ContainerID != "" {
			claimedContainers[p.ContainerID] = true
		}
		claimedPIDs[pid] = true

		listenAddr := primaryListen.Addr
		port := cls.Port
		if primaryListen.Port > 0 {
			port = primaryListen.Port
		}
		endpoint := ""
		if cls.APIType != "" && cls.APIType != "none" && port > 0 {
			probeHost := "127.0.0.1"
			if listenAddr != "" && listenAddr != "0.0.0.0" && listenAddr != "::" && listenAddr != "*" {
				probeHost = listenAddr
			}
			endpoint = fmt.Sprintf("http://%s:%d", probeHost, port)
			if seenEndpoints[endpoint] {
				continue
			}
			seenEndpoints[endpoint] = true
		}

		source := "process"
		id := fmt.Sprintf("pid:%d", pid)
		if cName != "" {
			source = "docker"
			id = "docker:" + cName
		} else if p.SystemdUnit != "" {
			source = "systemd"
			id = "systemd:" + p.SystemdUnit
		}

		rec := protocol.AIServiceRecord{
			ID:            id,
			Name:          cls.Name,
			Engine:        cls.Engine,
			Role:          cls.Role,
			Source:        source,
			Status:        "running",
			PID:           pid,
			ContainerName: cName,
			ContainerID:   p.ContainerID,
			Image:         cImage,
			SystemdUnit:   p.SystemdUnit,
			ListenAddr:    listenAddr,
			Port:          port,
			Endpoint:      endpoint,
			APIType:       cls.APIType,
			TensorPar:     cls.TensorPar,
			MaxModelLen:   cls.MaxModelLen,
			GPUVendor:     vendor,
			GPUIndices:    gpuIndices,
			VRAMUsedMB:    vramSum,
			GPUProcesses:  attachedGPU,
			RSSBytes:      p.RSSBytes,
			UptimeSec:     p.UptimeSec,
			Cmdline:       trimCmdline(p.Cmdline, 2048),
			Capabilities: protocol.AIServiceCapabilities{
				CanStop:         source == "docker" || source == "systemd" || pid > 1,
				CanRestart:      source == "docker" || source == "systemd",
				CanLogs:         source == "docker" || source == "systemd",
				CanBenchmark:    cls.APIType == "openai" || cls.APIType == "ollama" || cls.APIType == "vllm-pjh",
				CanManageModels: cls.APIType == "ollama",
			},
		}
		if cls.ModelHint != "" {
			rec.Models = []protocol.AIModelInfo{{
				ID:          cls.ModelHint,
				Name:        cls.ModelHint,
				MaxModelLen: cls.MaxModelLen,
				Loaded:      true,
			}}
		}
		services = append(services, rec)
	}

	// 5. Probe discovered endpoints in parallel to fetch live /v1/models, Ollama /api/ps, and /metrics.
	var probeWG sync.WaitGroup
	for i := range services {
		if services[i].Endpoint == "" {
			continue
		}
		probeWG.Add(1)
		go func(idx int) {
			defer probeWG.Done()
			enrichAIServiceFromHTTP(ctx, &services[idx], "")
		}(i)
	}
	probeWG.Wait()

	// 6. Merge any manually registered custom endpoints.
	services = probeManualEndpoints(ctx, services, manuals)

	// Sort deterministically: inference before training, then VRAM desc, then name.
	sort.SliceStable(services, func(i, j int) bool {
		iTrain := services[i].Role == "training"
		jTrain := services[j].Role == "training"
		if iTrain != jTrain {
			return !iTrain
		}
		if services[i].VRAMUsedMB != services[j].VRAMUsedMB {
			return services[i].VRAMUsedMB > services[j].VRAMUsedMB
		}
		return services[i].Name < services[j].Name
	})

	snap.Services = services
	return snap
}

func collectLinuxGPUProcesses(ctx context.Context) []protocol.AIGPUProcess {
	var all []protocol.AIGPUProcess

	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		uOut, _ := runQuickCmd(ctx, 4*time.Second, "nvidia-smi", "--query-gpu=index,uuid", "--format=csv,noheader")
		uuidMap := ParseNvidiaUUIDIndexMap(uOut)
		if pOut, err := runQuickCmd(ctx, 4*time.Second, "nvidia-smi", "--query-compute-apps=pid,gpu_uuid,gpu_name,process_name,used_memory", "--format=csv,noheader,nounits"); err == nil {
			all = append(all, ParseNvidiaComputeApps(pOut, uuidMap)...)
		}
	}
	if _, err := exec.LookPath("mx-smi"); err == nil {
		if pOut, err := runQuickCmd(ctx, 4*time.Second, "mx-smi", "--show-process"); err == nil {
			all = append(all, ParseMetaXShowProcess(pOut)...)
		}
	}
	if _, err := exec.LookPath("npu-smi"); err == nil {
		if pOut, err := runQuickCmd(ctx, 4*time.Second, "npu-smi", "info"); err == nil {
			all = append(all, ParseNPUSMIProcesses(pOut)...)
		}
	}
	return all
}

func listRunningDockerContainers(ctx context.Context) map[string]dockerContainerInfo {
	res := make(map[string]dockerContainerInfo)
	if _, err := exec.LookPath("docker"); err != nil {
		return res
	}
	out, err := runQuickCmd(ctx, 4*time.Second, "docker", "ps", "--no-trunc", "--format", "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}")
	if err != nil {
		return res
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 4 {
			continue
		}
		id := strings.TrimSpace(parts[0])
		info := dockerContainerInfo{
			ID:     id,
			Name:   strings.TrimSpace(parts[1]),
			Image:  strings.TrimSpace(parts[2]),
			Status: strings.TrimSpace(parts[3]),
		}
		if len(parts) >= 5 {
			info.Ports = strings.TrimSpace(parts[4])
		}
		res[id] = info
		if len(id) >= 12 {
			res[id[:12]] = info
		}
	}
	return res
}

type listenEndpoint struct {
	Addr string
	Port int
}

func collectListeningPortsByPID(ctx context.Context) map[int][]listenEndpoint {
	res := make(map[int][]listenEndpoint)
	out, err := runQuickCmd(ctx, 4*time.Second, "ss", "-tlnp")
	if err != nil {
		return res
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "LISTEN") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		local := fields[3]
		idx := strings.LastIndex(local, ":")
		if idx < 0 {
			continue
		}
		port, err := strconv.Atoi(local[idx+1:])
		if err != nil || port <= 0 {
			continue
		}
		addr := strings.Trim(local[:idx], "[]")
		matches := ssPidRe.FindAllStringSubmatch(line, -1)
		for _, m := range matches {
			pid, err := strconv.Atoi(m[1])
			if err == nil && pid > 0 {
				res[pid] = append(res[pid], listenEndpoint{Addr: addr, Port: port})
			}
		}
	}
	return res
}

func pickBestAIEndpoint(eps []listenEndpoint) listenEndpoint {
	if len(eps) == 0 {
		return listenEndpoint{}
	}
	// Prefer well-known AI/HTTP ports over ephemeral IPC ports (>20000).
	best := eps[0]
	score := func(p int) int {
		switch p {
		case 11434, 8000, 8100, 8200, 8080, 30000, 9997, 8188:
			return 100
		}
		if p >= 1000 && p < 15000 {
			return 50
		}
		return 10
	}
	for _, ep := range eps[1:] {
		if score(ep.Port) > score(best.Port) {
			best = ep
		}
	}
	return best
}

func scanLinuxProcesses() map[int]linuxProcInfo {
	out := make(map[int]linuxProcInfo)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	bootUptimeSec := readProcUptimeSec()
	clkTck := uint64(100)

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pdir := filepath.Join("/proc", e.Name())
		rawCmd, err := os.ReadFile(filepath.Join(pdir, "cmdline"))
		if err != nil || len(rawCmd) == 0 {
			continue
		}
		cmd := strings.TrimSpace(strings.ReplaceAll(string(rawCmd), "\x00", " "))
		if cmd == "" {
			continue
		}

		info := linuxProcInfo{
			PID:     pid,
			Cmdline: cmd,
		}
		if statBytes, err := os.ReadFile(filepath.Join(pdir, "stat")); err == nil {
			s := string(statBytes)
			if rp := strings.LastIndexByte(s, ')'); rp > 0 && rp+2 < len(s) {
				f := strings.Fields(s[rp+2:])
				if len(f) >= 22 {
					info.PPID, _ = strconv.Atoi(f[1])
					if startTicks, err := strconv.ParseUint(f[19], 10, 64); err == nil && bootUptimeSec > 0 {
						startSec := startTicks / clkTck
						if bootUptimeSec > startSec {
							info.UptimeSec = bootUptimeSec - startSec
						}
					}
					if rssPages, err := strconv.ParseUint(f[21], 10, 64); err == nil {
						info.RSSBytes = rssPages * uint64(os.Getpagesize())
					}
				}
			}
		}
		if cgBytes, err := os.ReadFile(filepath.Join(pdir, "cgroup")); err == nil {
			cg := string(cgBytes)
			if m := dockerCgroupRe.FindStringSubmatch(cg); len(m) == 2 {
				info.ContainerID = m[1]
			} else if m := systemdCgroupRe.FindStringSubmatch(cg); len(m) == 2 {
				unit := m[1]
				if unit != "user@0.service" && !strings.HasPrefix(unit, "session-") {
					info.SystemdUnit = unit
				}
			}
		}
		out[pid] = info
	}
	return out
}

func readProcUptimeSec() uint64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || f < 0 {
		return 0
	}
	return uint64(f)
}

func isDescendantOfAny(pid int, procs map[int]linuxProcInfo, roots map[int]bool) bool {
	cur := pid
	for depth := 0; depth < 16; depth++ {
		p, ok := procs[cur]
		if !ok || p.PPID <= 1 || p.PPID == cur {
			return false
		}
		if roots[p.PPID] {
			return true
		}
		cur = p.PPID
	}
	return false
}

func summarizeGPUProcs(procs []protocol.AIGPUProcess) (totalVRAM uint64, indices []int, vendor string) {
	seenIdx := make(map[int]bool)
	for _, p := range procs {
		totalVRAM += p.VRAMUsedMB
		if !seenIdx[p.GPUIndex] {
			seenIdx[p.GPUIndex] = true
			indices = append(indices, p.GPUIndex)
		}
		if vendor == "" && p.Vendor != "" {
			vendor = p.Vendor
		}
	}
	sort.Ints(indices)
	return totalVRAM, indices, vendor
}

func trimCmdline(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func runQuickCmd(ctx context.Context, timeout time.Duration, name string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, name, args...).CombinedOutput()
	return string(out), err
}

// controlAIServicePlatform stops, starts, or restarts a discovered AI service on Linux.
func controlAIServicePlatform(ctx context.Context, source, target, operation string, pid int) (string, error) {
	op := strings.ToLower(strings.TrimSpace(operation))
	if op != "start" && op != "stop" && op != "restart" {
		return "", fmt.Errorf("不支持的操作: %s", operation)
	}

	switch source {
	case "docker":
		if strings.TrimSpace(target) == "" {
			return "", fmt.Errorf("缺少容器名称")
		}
		out, err := runQuickCmd(ctx, 30*time.Second, "docker", op, target)
		if err != nil {
			return "", fmt.Errorf("docker %s %s 失败: %s", op, target, strings.TrimSpace(out))
		}
		return fmt.Sprintf("容器 %s 已执行 %s", target, op), nil

	case "systemd":
		if strings.TrimSpace(target) == "" {
			return "", fmt.Errorf("缺少 systemd unit 名称")
		}
		if target == "bp-agent.service" || target == "backplaned.service" {
			return "", fmt.Errorf("禁止通过 AI 服务接口操作核心服务 %s", target)
		}
		out, err := runQuickCmd(ctx, 20*time.Second, "systemctl", op, target)
		if err != nil {
			return "", fmt.Errorf("systemctl %s %s 失败: %s", op, target, strings.TrimSpace(out))
		}
		return fmt.Sprintf("服务 %s 已执行 %s", target, op), nil

	case "process":
		if op != "stop" {
			return "", fmt.Errorf("裸进程仅支持停止 (stop)，不支持 %s", op)
		}
		if pid <= 1 || pid == os.Getpid() {
			return "", fmt.Errorf("无效的目标 PID: %d", pid)
		}
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			return "", fmt.Errorf("向 PID %d 发送 SIGTERM 失败: %w", pid, err)
		}
		return fmt.Sprintf("已向进程 PID %d 发送停止信号 (SIGTERM)", pid), nil

	default:
		return "", fmt.Errorf("当前服务来源 (%s) 不支持远程启停", source)
	}
}

// fetchAIServiceLogsPlatform returns recent stdout/stderr logs for a containerized or systemd AI service.
func fetchAIServiceLogsPlatform(ctx context.Context, source, target string, lines int) (string, error) {
	if lines <= 0 || lines > 500 {
		lines = 120
	}
	switch source {
	case "docker":
		if strings.TrimSpace(target) == "" {
			return "", fmt.Errorf("缺少容器名称")
		}
		out, err := runQuickCmd(ctx, 10*time.Second, "docker", "logs", "--tail", strconv.Itoa(lines), target)
		if err != nil && strings.TrimSpace(out) == "" {
			return "", fmt.Errorf("读取容器 %s 日志失败: %w", target, err)
		}
		return out, nil

	case "systemd":
		if strings.TrimSpace(target) == "" {
			return "", fmt.Errorf("缺少 systemd unit 名称")
		}
		out, err := runQuickCmd(ctx, 10*time.Second, "journalctl", "-u", target, "-n", strconv.Itoa(lines), "--no-pager")
		if err != nil && strings.TrimSpace(out) == "" {
			return "", fmt.Errorf("读取服务 %s 日志失败: %w", target, err)
		}
		return out, nil

	default:
		return "", fmt.Errorf("当前服务来源 (%s) 暂不支持直接拉取运行日志", source)
	}
}
