package master

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/buildinfo"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type giteaReleaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type giteaRelease struct {
	TagName     string              `json:"tag_name"`
	Name        string              `json:"name"`
	Body        string              `json:"body"`
	Prerelease  bool                `json:"prerelease"`
	Draft       bool                `json:"draft"`
	PublishedAt string              `json:"published_at"`
	HTMLURL     string              `json:"html_url"`
	Assets      []giteaReleaseAsset `json:"assets"`
}

// ReleaseAssetView describes one downloadable release asset paired with an optional SHA-256 digest.
type ReleaseAssetView struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
	SHA256      string `json:"sha256,omitempty"`
}

// AgentVersionSummary summarizes an enrolled node's running agent version vs target version.
type AgentVersionSummary struct {
	NodeID         string `json:"node_id"`
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	Status         string `json:"status"`
	CurrentVersion string `json:"current_version"`
	NeedsUpdate    bool   `json:"needs_update"`
	HostedReady    bool   `json:"hosted_ready"`
}

// UpdateCheckResult summarizes Master & Agent release availability for a channel.
type UpdateCheckResult struct {
	Channel          string                `json:"channel"`
	CurrentVersion   string                `json:"current_version"`
	CurrentCommit    string                `json:"current_commit,omitempty"`
	CurrentBuildTime string                `json:"current_build_time,omitempty"`
	MasterOS         string                `json:"master_os"`
	MasterArch       string                `json:"master_arch"`
	LatestVersion    string                `json:"latest_version"`
	ReleaseName      string                `json:"release_name"`
	ReleaseNotes     string                `json:"release_notes,omitempty"`
	PublishedAt      string                `json:"published_at,omitempty"`
	Prerelease       bool                  `json:"prerelease"`
	HasUpdate        bool                  `json:"has_update"`
	HTMLURL          string                `json:"html_url,omitempty"`
	Assets           []ReleaseAssetView    `json:"assets"`
	Agents           []AgentVersionSummary `json:"agents"`
}

// HostedAgentBinaryInfo reports one locally hosted agent binary under Master's /downloads directory.
type HostedAgentBinaryInfo struct {
	Filename string `json:"filename"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

// MasterUpdateResult summarizes downloaded release artifacts and restart state.
type MasterUpdateResult struct {
	OK             bool     `json:"ok"`
	TargetVersion  string   `json:"target_version"`
	MasterUpdated  bool     `json:"master_updated"`
	SyncedAgents   []string `json:"synced_agents"`
	RestartPending bool     `json:"restart_pending"`
	Message        string   `json:"message"`
}

func (s *Server) effectiveAgentBinDir() string {
	if strings.TrimSpace(s.cfg.AgentBinDir) != "" {
		return strings.TrimSpace(s.cfg.AgentBinDir)
	}
	if strings.TrimSpace(s.cfg.DataDir) != "" {
		return filepath.Join(s.cfg.DataDir, "agents")
	}
	return ""
}

func computeFileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), nil
}

func (s *Server) listHostedAgentBinaries() []HostedAgentBinaryInfo {
	var out []HostedAgentBinaryInfo
	platforms := [][2]string{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
	}
	for _, p := range platforms {
		cands := AgentBinaryCandidates(p[0], p[1])
		path := s.resolveAgentBinaryPath(cands[0], cands[1:]...)
		if path == "" {
			continue
		}
		sum, size, err := computeFileSHA256(path)
		if err != nil {
			continue
		}
		out = append(out, HostedAgentBinaryInfo{
			Filename: cands[0],
			OS:       p[0],
			Arch:     p[1],
			Size:     size,
			SHA256:   sum,
		})
	}
	return out
}

func (s *Server) fetchReleaseForChannel(ctx context.Context, cfg UpdateSettingsConfig, channel string) (*giteaRelease, map[string]string, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.RepoBaseURL), "/")
	if base == "" {
		base = "https://git.itouc.cn"
	}
	owner := strings.TrimSpace(cfg.RepoOwner)
	if owner == "" {
		owner = "Backplane"
	}
	repo := strings.TrimSpace(cfg.RepoName)
	if repo == "" {
		repo = "backplane"
	}

	client := &http.Client{Timeout: 20 * time.Second}
	doJSON := func(apiURL string, dst any) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept", "application/json")
		if strings.TrimSpace(cfg.ReleaseToken) != "" {
			req.Header.Set("Authorization", "token "+strings.TrimSpace(cfg.ReleaseToken))
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(dst)
	}

	apiPrefix := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases", base, owner, repo)
	var rel giteaRelease
	if channel == "latest" {
		if _, err := doJSON(apiPrefix+"/tags/latest", &rel); err != nil {
			return nil, nil, fmt.Errorf("获取 latest 构建版本失败: %w", err)
		}
	} else {
		_, err := doJSON(apiPrefix+"/latest", &rel)
		if err != nil || rel.Prerelease || rel.TagName == "latest" {
			var list []giteaRelease
			if _, lErr := doJSON(apiPrefix+"?limit=20", &list); lErr != nil {
				if err != nil {
					return nil, nil, fmt.Errorf("获取稳定版 Release 失败: %w", err)
				}
				return nil, nil, fmt.Errorf("获取稳定版列表失败: %w", lErr)
			}
			found := false
			for _, item := range list {
				if !item.Draft && !item.Prerelease && item.TagName != "latest" {
					rel = item
					found = true
					break
				}
			}
			if !found {
				return nil, nil, fmt.Errorf("仓库尚未发布任何稳定正式版本 (v* Tag)，请切换到 latest 渠道")
			}
		}
	}

	shaMap := make(map[string]string)
	for _, a := range rel.Assets {
		if a.Name != "SHA256SUMS.txt" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.BrowserDownloadURL, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("请求校验和清单失败: %w", err)
		}
		if strings.TrimSpace(cfg.ReleaseToken) != "" {
			req.Header.Set("Authorization", "token "+strings.TrimSpace(cfg.ReleaseToken))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("下载校验和清单失败: %w", err)
		}
		if resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return nil, nil, fmt.Errorf("下载校验和清单失败: HTTP %d", resp.StatusCode)
		}
		raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
		_ = resp.Body.Close()
		if rErr != nil {
			return nil, nil, fmt.Errorf("读取校验和清单失败: %w", rErr)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) != 2 {
				return nil, nil, fmt.Errorf("校验和清单格式错误: %q", line)
			}
			sum := strings.ToLower(fields[0])
			if len(sum) != 64 {
				return nil, nil, fmt.Errorf("校验和清单校验值非法: %q", line)
			}
			if _, dErr := hex.DecodeString(sum); dErr != nil {
				return nil, nil, fmt.Errorf("校验和清单校验值非法: %q", line)
			}
			shaMap[filepath.Base(fields[1])] = sum
		}
		break
	}

	return &rel, shaMap, nil
}

func computeVersionHasUpdate(channel, curVer, curCommit, targetVer, relName string) bool {
	if targetVer == "" {
		return false
	}
	if curVer == "" || curVer == "0.1.0-dev" {
		return true
	}
	if channel == "latest" {
		shortSHA := strings.TrimSpace(curCommit)
		if shortSHA == "" && strings.HasPrefix(curVer, "latest-") {
			shortSHA = strings.TrimPrefix(curVer, "latest-")
		}
		if shortSHA != "" && strings.Contains(strings.ToLower(relName), strings.ToLower(shortSHA)) {
			return false
		}
		return curVer != targetVer
	}
	return strings.TrimPrefix(curVer, "v") != strings.TrimPrefix(targetVer, "v")
}

func normalizeNodePlatform(osRaw, archRaw string) (string, string) {
	o := strings.ToLower(strings.TrimSpace(osRaw))
	switch o {
	case "linux", "darwin", "windows":
	default:
		if strings.Contains(o, "windows") {
			o = "windows"
		} else if strings.Contains(o, "darwin") || strings.Contains(o, "mac") {
			o = "darwin"
		} else {
			o = "linux"
		}
	}
	a := strings.ToLower(strings.TrimSpace(archRaw))
	switch a {
	case "amd64", "x86_64":
		a = "amd64"
	case "arm64", "aarch64":
		a = "arm64"
	}
	return o, a
}

func (s *Server) CheckForUpdates(ctx context.Context, channelOverride string) (*UpdateCheckResult, error) {
	settings := s.settingsStore.Get()
	channel := strings.ToLower(strings.TrimSpace(channelOverride))
	if channel != "latest" && channel != "stable" {
		channel = settings.Updates.Channel
	}
	if channel != "stable" {
		channel = "latest"
	}

	rel, shaMap, err := s.fetchReleaseForChannel(ctx, settings.Updates, channel)
	if err != nil {
		return nil, err
	}

	targetVersion := rel.TagName
	if channel == "latest" {
		// Extract short sha if Gitea named it "Backplane latest (abcd123)"
		if i := strings.LastIndex(rel.Name, "("); i >= 0 {
			if j := strings.Index(rel.Name[i:], ")"); j > 1 {
				sha := strings.TrimSpace(rel.Name[i+1 : i+j])
				if len(sha) >= 6 {
					targetVersion = "latest-" + sha
				}
			}
		}
	}

	assets := make([]ReleaseAssetView, 0, len(rel.Assets))
	for _, a := range rel.Assets {
		assets = append(assets, ReleaseAssetView{
			Name:        a.Name,
			Size:        a.Size,
			DownloadURL: a.BrowserDownloadURL,
			SHA256:      shaMap[a.Name],
		})
	}

	hosted := s.listHostedAgentBinaries()
	hostedMap := make(map[string]bool, len(hosted))
	for _, h := range hosted {
		hostedMap[h.Filename] = true
	}

	nodes := s.store.ListNodes()
	sort.Slice(nodes, func(i, j int) bool {
		return strings.ToLower(nodes[i].Host.Hostname) < strings.ToLower(nodes[j].Host.Hostname)
	})
	agents := make([]AgentVersionSummary, 0, len(nodes))
	for _, n := range nodes {
		osName, archName := normalizeNodePlatform(n.Host.OS, n.Host.Arch)
		cands := AgentBinaryCandidates(osName, archName)
		agents = append(agents, AgentVersionSummary{
			NodeID:         n.ID,
			Hostname:       n.Host.Hostname,
			OS:             osName,
			Arch:           archName,
			Status:         string(n.Status),
			CurrentVersion: n.AgentVersion,
			NeedsUpdate:    computeVersionHasUpdate(channel, n.AgentVersion, "", targetVersion, rel.Name),
			HostedReady:    hostedMap[cands[0]],
		})
	}

	return &UpdateCheckResult{
		Channel:          channel,
		CurrentVersion:   buildinfo.Version,
		CurrentCommit:    buildinfo.Commit,
		CurrentBuildTime: buildinfo.BuildTime,
		MasterOS:         runtime.GOOS,
		MasterArch:       runtime.GOARCH,
		LatestVersion:    targetVersion,
		ReleaseName:      rel.Name,
		ReleaseNotes:     rel.Body,
		PublishedAt:      rel.PublishedAt,
		Prerelease:       rel.Prerelease,
		HasUpdate:        computeVersionHasUpdate(channel, buildinfo.Version, buildinfo.Commit, targetVersion, rel.Name),
		HTMLURL:          rel.HTMLURL,
		Assets:           assets,
		Agents:           agents,
	}, nil
}

// validUpdateAssetName 校验 Release 资产文件名：仅允许无路径分隔符的普通文件名，
// 拒绝空名、路径穿越（..）、绝对路径、控制字符，防止替换到非预期位置。
func validUpdateAssetName(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return false
	}
	if name == "." || strings.HasPrefix(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// downloadAssetVerified 下载资产到临时文件，强制校验 SHA-256 后原子落盘。
// expectedSHA 缺失或非法直接报错（fail closed），不做未校验放行。
func downloadAssetVerified(ctx context.Context, client *http.Client, token, url, expectedSHA, destPath string, mode os.FileMode) (string, error) {
	if strings.TrimSpace(expectedSHA) == "" {
		return "", fmt.Errorf("缺少 SHA-256 校验值，拒绝应用未校验的更新: %s", filepath.Base(destPath))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "token "+strings.TrimSpace(token))
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".bp-dl-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}

	actual := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actual, strings.ToLower(strings.TrimSpace(expectedSHA))) {
		return "", fmt.Errorf("SHA-256 校验失败: got=%s want=%s", actual, expectedSHA)
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return "", err
	}
	cleanup = false
	return actual, nil
}

// ApplyMasterUpdate downloads Master + all hosted bp-agent-* binaries from the Release,
// verifies SHA-256 digests, atomically replaces backplaned, and schedules a Master restart.
func (s *Server) ApplyMasterUpdate(ctx context.Context, channelOverride string) (*MasterUpdateResult, error) {
	settings := s.settingsStore.Get()
	channel := strings.ToLower(strings.TrimSpace(channelOverride))
	if channel != "latest" && channel != "stable" {
		channel = settings.Updates.Channel
	}
	if channel != "stable" {
		channel = "latest"
	}

	rel, shaMap, err := s.fetchReleaseForChannel(ctx, settings.Updates, channel)
	if err != nil {
		return nil, err
	}

	client := &http.Client{Timeout: 120 * time.Second}
	token := settings.Updates.ReleaseToken

	// 1. 收集目标资产：全部 bp-agent-* 二进制 + Master 二进制。
	// 每项都必须在 SHA256SUMS.txt 清单里有合法的 64 位十六进制条目，
	// 缺失/非法直接报错（fail closed），不允许带病进入下载阶段。
	agentDir := s.effectiveAgentBinDir()
	type stagedUpdate struct {
		assetName string
		url       string
		sha       string
		dest      string
		mode      os.FileMode
		tmpName   string
	}
	var staged []stagedUpdate
	// 在任何下载/校验失败路径上都必须清理已落盘的 .bp-upd-* 临时文件，
	// 因此在进入下载循环前就注册 defer，让 staged 闭包随阶段递增逐步纳入每个临时文件。
	defer func() {
		for _, su := range staged {
			_ = os.Remove(su.tmpName)
		}
	}()
	var masterAsset *giteaReleaseAsset
	masterAssetName := fmt.Sprintf("backplaned-%s-%s", runtime.GOOS, runtime.GOARCH)
	for i := range rel.Assets {
		a := rel.Assets[i]
		isAgent := strings.HasPrefix(a.Name, "bp-agent-") && !strings.HasSuffix(a.Name, ".sha256")
		isMaster := a.Name == masterAssetName
		if !isAgent && !isMaster {
			continue
		}
		if !validUpdateAssetName(a.Name) {
			return nil, fmt.Errorf("资产文件名非法: %q", a.Name)
		}
		sum := strings.ToLower(strings.TrimSpace(shaMap[a.Name]))
		if sum == "" {
			return nil, fmt.Errorf("校验和清单缺少资产条目: %s", a.Name)
		}
		if _, dErr := hex.DecodeString(sum); dErr != nil {
			return nil, fmt.Errorf("校验和清单校验值非法: %s=%s", a.Name, sum)
		}
		var dest string
		if isMaster {
			exe, eErr := os.Executable()
			if eErr != nil {
				return nil, fmt.Errorf("定位 Master 可执行文件失败: %w", eErr)
			}
			if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
				exe = resolved
			}
			masterAsset = &rel.Assets[i]
			dest = exe
		} else {
			if agentDir == "" {
				continue // 未配置 Agent 目录时保持原行为：跳过 Agent 包
			}
			dest = filepath.Join(agentDir, a.Name)
		}
		dir := filepath.Dir(dest)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(dir, ".bp-upd-*")
		if err != nil {
			return nil, err
		}
		tmpName := tmp.Name()
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return nil, err
		}
		if _, dErr := downloadAssetVerified(ctx, client, token, a.BrowserDownloadURL, sum, tmpName, 0o755); dErr != nil {
			_ = os.Remove(tmpName)
			return nil, fmt.Errorf("下载并校验 %s 失败: %w", a.Name, dErr)
		}
		staged = append(staged, stagedUpdate{assetName: a.Name, url: a.BrowserDownloadURL, sha: sum, dest: dest, mode: 0o755, tmpName: tmpName})
	}

	// 2. 发布：逐个原子替换（临时文件与目标同目录，保证原子 rename），
	// Agent 二进制随后写 .sha256 sidecar；全部发布完成后再安排 Master 重启。
	var synced []string
	for _, su := range staged {
		if err := os.Rename(su.tmpName, su.dest); err != nil {
			return nil, fmt.Errorf("发布 %s 失败: %w", su.assetName, err)
		}
		if !strings.HasPrefix(su.assetName, "bp-agent-") {
			continue
		}
		_ = writeFileAtomic(su.dest+".sha256", []byte(fmt.Sprintf("%s  %s\n", su.sha, su.assetName)))
		synced = append(synced, su.assetName)
	}

	masterUpdated := false
	restartPending := false
	if masterAsset != nil {
		masterUpdated = true
		if s.cfg.RestartFn != nil {
			restartPending = true
			go func() {
				time.Sleep(350 * time.Millisecond)
				s.cfg.RestartFn()
			}()
		}
	}

	msg := fmt.Sprintf("已同步 %d 个平台 Agent 安装包", len(synced))
	if masterUpdated {
		if restartPending {
			msg = fmt.Sprintf("Master 已更新至 %s（同步 %d 个 Agent 包），正在重启生效", rel.TagName, len(synced))
		} else {
			msg = fmt.Sprintf("Master 二进制已更新至 %s（请重启服务生效）", rel.TagName)
		}
	}
	return &MasterUpdateResult{
		OK:             true,
		TargetVersion:  rel.TagName,
		MasterUpdated:  masterUpdated,
		SyncedAgents:   synced,
		RestartPending: restartPending,
		Message:        msg,
	}, nil
}

// BatchUpdateAgents concurrently pushes `agent_self_update` commands to selected (or all online) nodes.
func (s *Server) BatchUpdateAgents(ctx context.Context, nodeIDs []string, targetVersion string) []BroadcastNodeOutcome {
	var targetSet map[string]bool
	if len(nodeIDs) > 0 {
		targetSet = make(map[string]bool, len(nodeIDs))
		for _, id := range nodeIDs {
			if strings.TrimSpace(id) != "" {
				targetSet[strings.TrimSpace(id)] = true
			}
		}
	}

	var candidates []NodeRecord
	for _, n := range s.store.ListNodes() {
		if targetSet != nil && !targetSet[n.ID] {
			continue
		}
		if !s.hub.HasSession(n.ID) {
			if targetSet != nil {
				candidates = append(candidates, n)
			}
			continue
		}
		candidates = append(candidates, n)
	}

	outcomes := make([]BroadcastNodeOutcome, len(candidates))
	var wg sync.WaitGroup
	for i, n := range candidates {
		wg.Add(1)
		go func(idx int, rec NodeRecord) {
			defer wg.Done()
			if !s.hub.HasSession(rec.ID) {
				outcomes[idx] = BroadcastNodeOutcome{
					NodeID:   rec.ID,
					Hostname: rec.Host.Hostname,
					OK:       false,
					Error:    "节点当前离线",
				}
				return
			}
			osName, archName := normalizeNodePlatform(rec.Host.OS, rec.Host.Arch)
			cands := AgentBinaryCandidates(osName, archName)
			binPath := s.resolveAgentBinaryPath(cands[0], cands[1:]...)
			if binPath == "" {
				outcomes[idx] = BroadcastNodeOutcome{
					NodeID:   rec.ID,
					Hostname: rec.Host.Hostname,
					OK:       false,
					Error:    fmt.Sprintf("Master 暂未托管 %s，请先在更新检查中同步安装包", cands[0]),
				}
				return
			}
			sum, _, err := computeFileSHA256(binPath)
			if err != nil {
				outcomes[idx] = BroadcastNodeOutcome{
					NodeID:   rec.ID,
					Hostname: rec.Host.Hostname,
					OK:       false,
					Error:    "计算安装包校验和失败: " + err.Error(),
				}
				return
			}

			cctx, cancel := context.WithTimeout(ctx, 110*time.Second)
			defer cancel()
			resp, err := s.executor.ExecuteCommand(cctx, rec.ID, protocol.CommandRequest{
				Action: protocol.ActionAgentSelfUpdate,
				Params: map[string]any{
					"download_url":    "/downloads/" + cands[0],
					"sha256_url":      "/downloads/" + cands[0] + ".sha256",
					"expected_sha256": sum,
					"target_version":  targetVersion,
				},
			})
			if err != nil {
				outcomes[idx] = BroadcastNodeOutcome{
					NodeID:   rec.ID,
					Hostname: rec.Host.Hostname,
					OK:       false,
					Error:    s.redactErr(rec.ID, err),
				}
				return
			}
			if resp == nil || !resp.OK {
				errMsg := "自更新指令执行失败"
				if resp != nil && resp.Error != "" {
					errMsg = resp.Error
				}
				outcomes[idx] = BroadcastNodeOutcome{
					NodeID:   rec.ID,
					Hostname: rec.Host.Hostname,
					OK:       false,
					Error:    errMsg,
				}
				return
			}
			outcomes[idx] = BroadcastNodeOutcome{
				NodeID:   rec.ID,
				Hostname: rec.Host.Hostname,
				OK:       true,
				Message:  resp.Output,
			}
		}(i, n)
	}
	wg.Wait()
	return outcomes
}
