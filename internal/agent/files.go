package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

const maxTextEditReadBytes = 2 * 1024 * 1024 // 2 MiB inline editor limit

func init() {
	registerCommand("fs_list", handleFSList)
	registerCommand("fs_read", handleFSRead)
	registerCommand("fs_write", handleFSWrite)
	registerCommand("fs_mkdir", handleFSMkdir)
	registerCommand("fs_rename", handleFSRename)
	registerCommand("fs_delete", handleFSDelete)
	registerCommand("fs_chmod", handleFSChmod)
	registerCommand("fs_get_perms", handleFSGetPerms)
	registerCommand("fs_set_perms", handleFSSetPerms)
	registerCommand("fs_identities", handleFSIdentities)

	registerTimeout("fs_list", 20*time.Second)
	registerTimeout("fs_read", 20*time.Second)
	registerTimeout("fs_write", 20*time.Second)
	registerTimeout("fs_delete", 60*time.Second)
	registerTimeout("fs_get_perms", 20*time.Second)
	registerTimeout("fs_set_perms", 120*time.Second)
}

func parseTargetParams(params map[string]any) (protocol.ExecTargetType, string) {
	tRaw, _ := params["target_type"].(string)
	t := protocol.ExecTargetType(strings.TrimSpace(tRaw))
	if t == "" {
		t = protocol.TargetHost
	}
	id, _ := params["target_id"].(string)
	return t, strings.TrimSpace(id)
}

func listWindowsDrives() []string {
	var drives []string
	for c := 'C'; c <= 'Z'; c++ {
		root := string(c) + `:\`
		if _, err := os.Stat(root); err == nil {
			drives = append(drives, root)
		}
	}
	if _, err := os.Stat(`A:\`); err == nil {
		drives = append([]string{`A:\`}, drives...)
	}
	if _, err := os.Stat(`B:\`); err == nil {
		drives = append([]string{`B:\`}, drives...)
	}
	if len(drives) == 0 {
		drives = append(drives, `C:\`)
	}
	return drives
}

func resolveFSPath(ctx context.Context, targetType protocol.ExecTargetType, targetID, rawPath string) (virtualPath string, realPath string, err error) {
	if err := validateTargetID(targetType, targetID); err != nil {
		return "", "", err
	}
	if targetType != protocol.TargetHost {
		return resolveContainerFSPath(ctx, targetType, targetID, rawPath)
	}

	p := strings.TrimSpace(rawPath)
	if runtime.GOOS == "windows" {
		if p == "" {
			home, _ := os.UserHomeDir()
			p = defaultWindowsFSPath(home, os.Getenv("WINDIR"))
		}
		if p == "/" || p == `\` {
			return "/", "", nil // virtual drive root
		}
		cleaned := filepath.Clean(p)
		if len(cleaned) == 2 && cleaned[1] == ':' {
			cleaned += `\`
		}
		return cleaned, cleaned, nil
	}

	if p == "" {
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
			p = home
		} else {
			p = "/"
		}
	}
	cleaned := filepath.Clean(p)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned, cleaned, nil
}

func virtualParentPath(targetType protocol.ExecTargetType, virtualPath string) string {
	if targetType == protocol.TargetHost && runtime.GOOS == "windows" {
		if virtualPath == "/" {
			return ""
		}
		cleaned := filepath.Clean(virtualPath)
		parent := filepath.Dir(cleaned)
		if parent == cleaned {
			// Drive root like C:\ -> virtual "/" drive list
			return "/"
		}
		return parent
	}
	cleaned := path.Clean("/" + strings.ReplaceAll(virtualPath, "\\", "/"))
	if cleaned == "/" {
		return ""
	}
	return path.Dir(cleaned)
}

func joinVirtualPath(targetType protocol.ExecTargetType, dir, name string) string {
	if targetType == protocol.TargetHost && runtime.GOOS == "windows" {
		if dir == "/" {
			return name
		}
		return filepath.Join(dir, name)
	}
	return path.Join(dir, name)
}

func handleFSList(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)

	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}

	sep := "/"
	permModel := "unix"
	var roots []string
	if targetType == protocol.TargetHost && runtime.GOOS == "windows" {
		sep = `\`
		permModel = "windows"
		roots = listWindowsDrives()
		// Virtual Windows drive selector when at "/"
		if vPath == "/" {
			entries := make([]protocol.FileEntry, 0, len(roots))
			for _, drv := range roots {
				entries = append(entries, protocol.FileEntry{
					Name:     drv,
					Path:     drv,
					Mode:     "d----",
					WinAttrs: "-",
					IsDir:    true,
				})
			}
			return protocol.CommandResponse{
				OK:     true,
				Output: fmt.Sprintf("%d 个驱动器", len(entries)),
				Data: map[string]any{
					"result": protocol.FileListResult{
						TargetType: targetType,
						TargetID:   targetID,
						Path:       "/",
						Separator:  sep,
						PermModel:  permModel,
						Roots:      roots,
						Entries:    entries,
					},
				},
			}
		}
	} else {
		roots = []string{"/"}
	}

	dirEntries, err := os.ReadDir(rPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("读取目录失败: %v", err)}
	}

	entries := make([]protocol.FileEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		fullVirtual := joinVirtualPath(targetType, vPath, name)
		fullReal := filepath.Join(rPath, name)

		info, lErr := os.Lstat(fullReal)
		if lErr != nil {
			continue
		}
		isSymlink := info.Mode()&os.ModeSymlink != 0
		isDir := info.IsDir()
		size := info.Size()
		var linkTarget string
		if isSymlink {
			if lt, err := os.Readlink(fullReal); err == nil {
				linkTarget = lt
			}
			if targetInfo, sErr := os.Stat(fullReal); sErr == nil {
				isDir = targetInfo.IsDir()
				if !isDir {
					size = targetInfo.Size()
				}
			}
		}
		entry := protocol.FileEntry{
			Name:        name,
			Path:        fullVirtual,
			Size:        size,
			Mode:        info.Mode().String(),
			ModeOctal:   fmt.Sprintf("%04o", info.Mode().Perm()),
			ModTimeUnix: info.ModTime().Unix(),
			IsDir:       isDir,
			IsSymlink:   isSymlink,
			LinkTarget:  linkTarget,
		}
		enrichFileEntry(fullReal, info, &entry)
		entries = append(entries, entry)
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})

	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s (%d 项)", vPath, len(entries)),
		Data: map[string]any{
			"result": protocol.FileListResult{
				TargetType: targetType,
				TargetID:   targetID,
				Path:       vPath,
				Parent:     virtualParentPath(targetType, vPath),
				Separator:  sep,
				PermModel:  permModel,
				Roots:      roots,
				Entries:    entries,
			},
		},
	}
}

func handleFSRead(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)
	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少文件路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无法读取虚拟根目录"}
	}

	fi, err := os.Stat(rPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("读取文件信息失败: %v", err)}
	}
	if fi.IsDir() {
		return protocol.CommandResponse{OK: false, Error: "目标是一个目录，无法作为文本打开"}
	}

	f, err := os.Open(rPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("打开文件失败: %v", err)}
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, maxTextEditReadBytes+1)
	n, rErr := io.ReadFull(f, buf)
	if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("读取文件失败: %v", rErr)}
	}
	truncated := n > maxTextEditReadBytes
	if truncated {
		n = maxTextEditReadBytes
	}
	data := buf[:n]

	sampleLen := n
	if sampleLen > 8192 {
		sampleLen = 8192
	}
	sample := data[:sampleLen]
	isBinary := bytes.IndexByte(sample, 0) >= 0 || (!utf8.Valid(sample) && !truncated)
	content := ""
	if !isBinary {
		if truncated && !utf8.Valid(data) {
			for len(data) > 0 && !utf8.Valid(data[len(data)-minInt(4, len(data)):]) {
				data = data[:len(data)-1]
			}
		}
		content = string(data)
	}

	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已读取 %s (%d 字节)", vPath, fi.Size()),
		Data: map[string]any{
			"file": protocol.FileReadResult{
				Path:      vPath,
				Size:      fi.Size(),
				ModeOctal: fmt.Sprintf("%04o", fi.Mode().Perm()),
				Content:   content,
				IsBinary:  isBinary,
				Truncated: truncated,
			},
		},
	}
}

func handleFSWrite(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)
	content, _ := req.Params["content"].(string)
	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少保存路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无效的文件路径"}
	}

	mode := os.FileMode(0o644)
	if info, sErr := os.Stat(rPath); sErr == nil {
		if info.IsDir() {
			return protocol.CommandResponse{OK: false, Error: "目标路径是目录，无法覆盖写入"}
		}
		mode = info.Mode().Perm()
	} else if err := os.MkdirAll(filepath.Dir(rPath), 0o755); err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("创建父目录失败: %v", err)}
	}

	if err := os.WriteFile(rPath, []byte(content), mode); err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("写入文件失败: %v", err)}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已保存 %s (%d 字节)", vPath, len(content)),
	}
}

func handleFSMkdir(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)
	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少目录路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无效的目录路径"}
	}
	if err := os.MkdirAll(rPath, 0o755); err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("创建目录失败: %v", err)}
	}
	return protocol.CommandResponse{OK: true, Output: fmt.Sprintf("已创建目录 %s", vPath)}
}

func handleFSRename(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	oldRaw, _ := req.Params["old_path"].(string)
	newRaw, _ := req.Params["new_path"].(string)
	if strings.TrimSpace(oldRaw) == "" || strings.TrimSpace(newRaw) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少原路径或新路径"}
	}
	vOld, rOld, err := resolveFSPath(ctx, targetType, targetID, oldRaw)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	vNew, rNew, err := resolveFSPath(ctx, targetType, targetID, newRaw)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rOld == "" || rNew == "" {
		return protocol.CommandResponse{OK: false, Error: "无效的重命名路径"}
	}
	if err := os.Rename(rOld, rNew); err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("重命名失败: %v", err)}
	}
	return protocol.CommandResponse{OK: true, Output: fmt.Sprintf("已重命名 %s -> %s", vOld, vNew)}
}

func handleFSDelete(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)
	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少删除路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无法删除虚拟根目录"}
	}
	if err := os.RemoveAll(rPath); err != nil {
		return protocol.CommandResponse{OK: false, Error: fmt.Sprintf("删除失败: %v", err)}
	}
	return protocol.CommandResponse{OK: true, Output: fmt.Sprintf("已删除 %s", vPath)}
}

func handleFSChmod(ctx context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse {
	return handleFSSetPerms(ctx, req, cctx)
}

func handleFSGetPerms(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)
	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少目标路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无法读取虚拟根目录的权限"}
	}
	data, err := inspectTargetPerms(ctx, targetType, targetID, vPath, rPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("已读取 %s 权限信息", vPath),
		Data:   data,
	}
}

func handleFSSetPerms(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	rawPath, _ := req.Params["path"].(string)

	if strings.TrimSpace(rawPath) == "" {
		return protocol.CommandResponse{OK: false, Error: "缺少目标路径"}
	}
	vPath, rPath, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	if rPath == "" {
		return protocol.CommandResponse{OK: false, Error: "无效的文件路径"}
	}
	count, err := applyTargetPermsAndOwner(ctx, targetType, targetID, vPath, rPath, req.Params)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	msg := fmt.Sprintf("已更新 %s 权限/属性", vPath)
	if count > 1 {
		msg = fmt.Sprintf("已递归更新 %s（共 %d 项）", vPath, count)
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: msg,
		Data:   map[string]any{"updated": count},
	}
}

func handleFSIdentities(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	targetType, targetID := parseTargetParams(req.Params)
	users, groups, err := listTargetIdentities(ctx, targetType, targetID)
	if err != nil {
		return protocol.CommandResponse{OK: false, Error: err.Error()}
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("加载 %d 个用户，%d 个组", len(users), len(groups)),
		Data: map[string]any{
			"users":  users,
			"groups": groups,
		},
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
