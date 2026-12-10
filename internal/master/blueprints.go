package master

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// DefaultBlueprintRepoURL is the upstream Git repository hosting server/device 3D blueprints.
const DefaultBlueprintRepoURL = "https://git.itouc.cn/Backplane/Backplane-Blueprint"

//go:embed all:blueprints_seed
var embeddedBlueprintSeed embed.FS

// BlueprintCatalogEntry describes one hardware model registered in catalog.json.
type BlueprintCatalogEntry struct {
	ID          string   `json:"id"`
	Path        string   `json:"path"`
	Category    string   `json:"category"`
	Brand       string   `json:"brand"`
	Model       string   `json:"model"`
	DisplayName string   `json:"display_name"`
	FormFactor  string   `json:"form_factor"`
	Vendors     []string `json:"vendors"`
	Products    []string `json:"products"`
	Boards      []string `json:"boards,omitempty"`
}

// BlueprintCatalog represents catalog.json inside Backplane-Blueprint.
type BlueprintCatalog struct {
	Version   string                  `json:"version"`
	UpdatedAt string                  `json:"updated_at"`
	Entries   []BlueprintCatalogEntry `json:"entries"`
}

type blueprintSyncMeta struct {
	RepoURL      string `json:"repo_url"`
	SyncedAtUnix int64  `json:"synced_at_unix"`
	EntryCount   int    `json:"entry_count"`
}

// BlueprintMatchResponse is returned by GET /api/v1/nodes/{id}/blueprint.
type BlueprintMatchResponse struct {
	Matched      bool                   `json:"matched"`
	Source       string                 `json:"source"`
	RepoURL      string                 `json:"repo_url"`
	SyncedAtUnix int64                  `json:"synced_at_unix,omitempty"`
	Entry        *BlueprintCatalogEntry `json:"entry,omitempty"`
	Blueprint    json.RawMessage        `json:"blueprint,omitempty"`
}

type blueprintManager struct {
	dataDir string
	mu      sync.RWMutex
	client  *http.Client
}

func newBlueprintManager(dataDir string) *blueprintManager {
	return &blueprintManager{
		dataDir: dataDir,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (m *blueprintManager) localRoot() string {
	if strings.TrimSpace(m.dataDir) == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "blueprints")
}

func sanitizeBlueprintRelPath(raw string) (string, error) {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")), "/")
	if cleaned == "" || cleaned == "." || strings.Contains(cleaned, "..") {
		return "", errors.New("无效的蓝图路径")
	}
	return cleaned, nil
}

func (m *blueprintManager) readAssetLocked(rel string) (data []byte, source string, err error) {
	cleanRel, err := sanitizeBlueprintRelPath(rel)
	if err != nil {
		return nil, "", err
	}
	if root := m.localRoot(); root != "" {
		localPath := filepath.Join(root, filepath.FromSlash(cleanRel))
		if b, readErr := os.ReadFile(localPath); readErr == nil {
			return b, "synced", nil
		}
	}
	seedPath := path.Join("blueprints_seed", cleanRel)
	b, readErr := embeddedBlueprintSeed.ReadFile(seedPath)
	if readErr != nil {
		return nil, "", os.ErrNotExist
	}
	return b, "builtin", nil
}

func (m *blueprintManager) loadCatalog() (cat BlueprintCatalog, source string, meta blueprintSyncMeta, err error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if root := m.localRoot(); root != "" {
		if b, mErr := os.ReadFile(filepath.Join(root, "sync_meta.json")); mErr == nil {
			_ = json.Unmarshal(b, &meta)
		}
	}
	if meta.RepoURL == "" {
		meta.RepoURL = DefaultBlueprintRepoURL
	}

	raw, src, err := m.readAssetLocked("catalog.json")
	if err != nil {
		return cat, "", meta, err
	}
	if err := json.Unmarshal(raw, &cat); err != nil {
		return cat, src, meta, fmt.Errorf("解析蓝图索引 catalog.json: %w", err)
	}
	return cat, src, meta, nil
}

func (m *blueprintManager) readAsset(rel string) ([]byte, string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.readAssetLocked(rel)
}

func normalizeDMIToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	replacer := strings.NewReplacer(",", "", ".", "", "_", " ", "-", " ")
	fields := strings.Fields(replacer.Replace(s))
	return strings.Join(fields, " ")
}

func tokenListMatches(candidates []string, target string) int {
	nt := normalizeDMIToken(target)
	if nt == "" {
		return 0
	}
	best := 0
	for _, c := range candidates {
		nc := normalizeDMIToken(c)
		if nc == "" {
			continue
		}
		if nc == nt {
			if best < 3 {
				best = 3
			}
			continue
		}
		if strings.Contains(nt, nc) || strings.Contains(nc, nt) {
			if best < 1 {
				best = 1
			}
		}
	}
	return best
}

func matchBlueprintEntry(entries []BlueprintCatalogEntry, dmi *protocol.DMIInfo) *BlueprintCatalogEntry {
	if dmi == nil {
		return nil
	}
	vendor := strings.TrimSpace(dmi.SysVendor)
	product := strings.TrimSpace(dmi.ProductName)
	board := strings.TrimSpace(dmi.BoardName)
	if vendor == "" && product == "" && board == "" {
		return nil
	}

	bestIdx := -1
	bestScore := 0
	for i := range entries {
		e := &entries[i]
		pScore := tokenListMatches(e.Products, product)
		bScore := tokenListMatches(e.Boards, board)
		vScore := tokenListMatches(e.Vendors, vendor)

		score := 0
		if pScore > 0 {
			score = pScore*10 + vScore*3 + bScore
		} else if bScore >= 3 && (vScore > 0 || vendor == "") {
			score = 15 + vScore*3
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return nil
	}
	entryCopy := entries[bestIdx]
	return &entryCopy
}

func (m *blueprintManager) MatchNode(node *NodeRecord) (BlueprintMatchResponse, error) {
	cat, src, meta, err := m.loadCatalog()
	if err != nil {
		return BlueprintMatchResponse{
			Matched:      false,
			Source:       "none",
			RepoURL:      DefaultBlueprintRepoURL,
			SyncedAtUnix: meta.SyncedAtUnix,
		}, err
	}
	resp := BlueprintMatchResponse{
		Matched:      false,
		Source:       src,
		RepoURL:      meta.RepoURL,
		SyncedAtUnix: meta.SyncedAtUnix,
	}
	if node == nil {
		return resp, nil
	}
	entry := matchBlueprintEntry(cat.Entries, &node.Host.DMI)
	if entry == nil {
		return resp, nil
	}
	raw, bpSrc, err := m.readAsset(entry.Path)
	if err != nil {
		return resp, nil
	}
	resp.Matched = true
	resp.Source = bpSrc
	resp.Entry = entry
	resp.Blueprint = json.RawMessage(raw)
	return resp, nil
}

// SyncFromRemote downloads the blueprint repository tarball archive and caches catalog + blueprints locally.
func (m *blueprintManager) SyncFromRemote(ctx context.Context, repoURL string) (blueprintSyncMeta, error) {
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		repoURL = DefaultBlueprintRepoURL
	}
	repoURL = strings.TrimSuffix(strings.TrimSuffix(repoURL, "/"), ".git")
	if !strings.HasPrefix(repoURL, "http://") && !strings.HasPrefix(repoURL, "https://") {
		return blueprintSyncMeta{}, errors.New("蓝图仓库地址必须以 http:// 或 https:// 开头")
	}
	root := m.localRoot()
	if root == "" {
		return blueprintSyncMeta{}, errors.New("当前 Master 未配置持久化目录，无法缓存远程蓝图库")
	}

	var body []byte
	var lastErr error
	for _, branch := range []string{"main", "master"} {
		archiveURL := fmt.Sprintf("%s/archive/%s.tar.gz", repoURL, branch)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := m.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusOK {
			b, rErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
			_ = resp.Body.Close()
			if rErr == nil && len(b) > 0 {
				body = b
				break
			}
			lastErr = rErr
			continue
		}
		_ = resp.Body.Close()
		lastErr = fmt.Errorf("HTTP %d (%s)", resp.StatusCode, archiveURL)
	}
	if len(body) == 0 {
		if lastErr == nil {
			lastErr = errors.New("蓝图仓库归档为空")
		}
		return blueprintSyncMeta{}, fmt.Errorf("拉取远程蓝图库失败: %w", lastErr)
	}

	tmpDir := root + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return blueprintSyncMeta{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if err := extractBlueprintArchive(body, tmpDir); err != nil {
		return blueprintSyncMeta{}, err
	}
	catRaw, err := os.ReadFile(filepath.Join(tmpDir, "catalog.json"))
	if err != nil {
		return blueprintSyncMeta{}, fmt.Errorf("远程蓝图库缺少 catalog.json: %w", err)
	}
	var cat BlueprintCatalog
	if err := json.Unmarshal(catRaw, &cat); err != nil {
		return blueprintSyncMeta{}, fmt.Errorf("远程 catalog.json 格式无效: %w", err)
	}

	meta := blueprintSyncMeta{
		RepoURL:      repoURL,
		SyncedAtUnix: time.Now().Unix(),
		EntryCount:   len(cat.Entries),
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(tmpDir, "sync_meta.json"), metaBytes, 0o644); err != nil {
		return blueprintSyncMeta{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	bakDir := root + ".bak"
	_ = os.RemoveAll(bakDir)
	hadOld := false
	if _, statErr := os.Stat(root); statErr == nil {
		if err := os.Rename(root, bakDir); err != nil {
			return blueprintSyncMeta{}, err
		}
		hadOld = true
	}
	if err := os.Rename(tmpDir, root); err != nil {
		if hadOld {
			_ = os.Rename(bakDir, root)
		}
		return blueprintSyncMeta{}, err
	}
	_ = os.RemoveAll(bakDir)
	return meta, nil
}

func extractBlueprintArchive(targz []byte, destDir string) error {
	gzr, err := gzip.NewReader(strings.NewReader(string(targz)))
	if err != nil {
		return fmt.Errorf("解压蓝图归档失败: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	var totalBytes int64
	const maxTotalBytes = 64 * 1024 * 1024
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("读取蓝图归档失败: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// Gitea/Git archives typically prefix every entry with "<repo>-<branch>/".
		rel := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(hdr.Name, "\\", "/")), "/")
		if idx := strings.IndexByte(rel, '/'); idx >= 0 {
			rel = rel[idx+1:]
		} else {
			continue
		}
		cleanRel, relErr := sanitizeBlueprintRelPath(rel)
		if relErr != nil || strings.HasPrefix(cleanRel, ".git") {
			continue
		}
		if hdr.Size < 0 || hdr.Size > 16*1024*1024 {
			return fmt.Errorf("蓝图文件过大: %s", cleanRel)
		}
		totalBytes += hdr.Size
		if totalBytes > maxTotalBytes {
			return errors.New("蓝图归档总大小超出限制")
		}
		targetPath := filepath.Join(destDir, filepath.FromSlash(cleanRel))
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, cpErr := io.CopyN(out, tr, hdr.Size)
		clErr := out.Close()
		if cpErr != nil && cpErr != io.EOF {
			return cpErr
		}
		if clErr != nil {
			return clErr
		}
	}
	return nil
}

func (s *Server) blueprints() *blueprintManager {
	s.blueprintOnce.Do(func() {
		if s.blueprintMgr == nil {
			s.blueprintMgr = newBlueprintManager(s.cfg.DataDir)
		}
	})
	return s.blueprintMgr
}

func (s *Server) handleGetBlueprintCatalog(w http.ResponseWriter, _ *http.Request) {
	cat, src, meta, err := s.blueprints().loadCatalog()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("加载蓝图索引失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source":         src,
		"repo_url":       meta.RepoURL,
		"synced_at_unix": meta.SyncedAtUnix,
		"version":        cat.Version,
		"updated_at":     cat.UpdatedAt,
		"entries":        cat.Entries,
	})
}

func (s *Server) handleGetBlueprintItem(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("path")
	raw, src, err := s.blueprints().readAsset(rel)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "未找到指定蓝图文件")
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("X-Blueprint-Source", src)
	if strings.HasSuffix(strings.ToLower(rel), ".json") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	} else if strings.HasSuffix(strings.ToLower(rel), ".glb") {
		w.Header().Set("Content-Type", "model/gltf-binary")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleGetNodeBlueprint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	nodeRec, ok := s.store.GetNode(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "未找到指定节点")
		return
	}
	resp, err := s.blueprints().MatchNode(nodeRec)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("匹配节点蓝图失败: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncBlueprints(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RepoURL string `json:"repo_url"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 8*1024)).Decode(&req)
	}
	meta, err := s.blueprints().SyncFromRemote(r.Context(), req.RepoURL)
	if err != nil {
		s.recordAuditBestEffort(r, AuditEvent{
			Category: AuditCategoryOperations,
			Action:   "blueprints_sync",
			Target:   req.RepoURL,
			Status:   AuditStatusFailed,
			Summary:  fmt.Sprintf("同步 3D 蓝图库失败: %v", err),
		})
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.recordAuditBestEffort(r, AuditEvent{
		Category: AuditCategoryOperations,
		Action:   "blueprints_sync",
		Target:   meta.RepoURL,
		Status:   AuditStatusSuccess,
		Summary:  fmt.Sprintf("已同步 3D 蓝图库（%d 款机型）", meta.EntryCount),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"repo_url":       meta.RepoURL,
		"synced_at_unix": meta.SyncedAtUnix,
		"entry_count":    meta.EntryCount,
	})
}
