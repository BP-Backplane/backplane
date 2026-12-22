//go:build linux || darwin

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type identityEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func readPasswdOrGroup(filePath string) []identityEntry {
	f, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	var list []identityEntry
	seen := make(map[string]bool)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 {
			continue
		}
		name := strings.TrimSpace(parts[0])
		id, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if name == "" || err != nil || seen[name] {
			continue
		}
		seen[name] = true
		list = append(list, identityEntry{ID: id, Name: name})
	}
	sort.Slice(list, func(i, j int) bool {
		// Put root (0) first, then common normal users/groups (1000..59999), then system accounts.
		rank := func(id int) int {
			if id == 0 {
				return 0
			}
			if id >= 1000 && id < 60000 {
				return 1
			}
			return 2
		}
		ri, rj := rank(list[i].ID), rank(list[j].ID)
		if ri != rj {
			return ri < rj
		}
		if list[i].ID != list[j].ID {
			return list[i].ID < list[j].ID
		}
		return list[i].Name < list[j].Name
	})
	return list
}

// resolveIdentityFilePath 通过受限根解析身份文件（/etc/passwd、/etc/group）的宿主机绝对路径：
// 宿主机目标即路径本身；容器目标为 rootfs 内受限解析结果。
func resolveIdentityFilePath(ctx context.Context, targetType protocol.ExecTargetType, targetID, rawPath string) (string, error) {
	root, _, rel, err := resolveFSRoot(ctx, targetType, targetID, rawPath)
	if err != nil {
		return "", err
	}
	defer func() {
		if root.root != nil {
			_ = root.root.Close()
		}
	}()
	return root.abs(rel), nil
}

func listTargetIdentities(ctx context.Context, targetType protocol.ExecTargetType, targetID string) ([]identityEntry, []identityEntry, error) {
	passwdPath, err := resolveIdentityFilePath(ctx, targetType, targetID, "/etc/passwd")
	if err != nil {
		return nil, nil, err
	}
	groupPath, err := resolveIdentityFilePath(ctx, targetType, targetID, "/etc/group")
	if err != nil {
		return nil, nil, err
	}
	users := readPasswdOrGroup(passwdPath)
	groups := readPasswdOrGroup(groupPath)
	return users, groups, nil
}

func resolveTargetUID(ctx context.Context, targetType protocol.ExecTargetType, targetID, ownerSpec string) (int, error) {
	spec := strings.TrimSpace(ownerSpec)
	if spec == "" {
		return -1, nil
	}
	if uid, err := strconv.Atoi(spec); err == nil && uid >= 0 {
		return uid, nil
	}
	passwdPath, err := resolveIdentityFilePath(ctx, targetType, targetID, "/etc/passwd")
	if err == nil {
		for _, u := range readPasswdOrGroup(passwdPath) {
			if u.Name == spec {
				return u.ID, nil
			}
		}
	}
	if targetType == protocol.TargetHost {
		if u, uErr := user.Lookup(spec); uErr == nil {
			if uid, pErr := strconv.Atoi(u.Uid); pErr == nil {
				return uid, nil
			}
		}
	}
	return -1, fmt.Errorf("未找到用户 %q（可直接输入数字 UID）", spec)
}

func resolveTargetGID(ctx context.Context, targetType protocol.ExecTargetType, targetID, groupSpec string) (int, error) {
	spec := strings.TrimSpace(groupSpec)
	if spec == "" {
		return -1, nil
	}
	if gid, err := strconv.Atoi(spec); err == nil && gid >= 0 {
		return gid, nil
	}
	groupPath, err := resolveIdentityFilePath(ctx, targetType, targetID, "/etc/group")
	if err == nil {
		for _, g := range readPasswdOrGroup(groupPath) {
			if g.Name == spec {
				return g.ID, nil
			}
		}
	}
	if targetType == protocol.TargetHost {
		if g, gErr := user.LookupGroup(spec); gErr == nil {
			if gid, pErr := strconv.Atoi(g.Gid); pErr == nil {
				return gid, nil
			}
		}
	}
	return -1, fmt.Errorf("未找到用户组 %q（可直接输入数字 GID）", spec)
}

func inspectTargetPerms(ctx context.Context, targetType protocol.ExecTargetType, targetID string, root *fsRoot, rel, vPath string) (map[string]any, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, fmt.Errorf("读取目标属性失败: %v", err)
	}
	owner, group := fileOwnerGroup(info)
	return map[string]any{
		"perm_model": "unix",
		"unix": map[string]any{
			"path":       vPath,
			"is_dir":     info.IsDir(),
			"mode":       info.Mode().String(),
			"mode_octal": fmt.Sprintf("%04o", info.Mode().Perm()),
			"owner":      owner,
			"group":      group,
		},
	}, nil
}

func applyTargetPermsAndOwner(ctx context.Context, targetType protocol.ExecTargetType, targetID string, root *fsRoot, rel, vPath string, params map[string]any) (int, error) {
	modeStr, _ := params["mode"].(string)
	ownerSpec, _ := params["owner"].(string)
	groupSpec, _ := params["group"].(string)
	recursive, _ := params["recursive"].(bool)
	return applyUnixPermAndOwner(ctx, targetType, targetID, root, rel, vPath, modeStr, ownerSpec, groupSpec, recursive)
}

func applyUnixPermAndOwner(ctx context.Context, targetType protocol.ExecTargetType, targetID string, root *fsRoot, rel, vPath, modeStr, ownerSpec, groupSpec string, recursive bool) (int, error) {
	var parsedMode *os.FileMode
	if m := strings.TrimSpace(modeStr); m != "" {
		val, err := strconv.ParseUint(m, 8, 32)
		if err != nil {
			return 0, fmt.Errorf("无效的八进制权限 %q", m)
		}
		fm := os.FileMode(val)
		parsedMode = &fm
	}

	uid, err := resolveTargetUID(ctx, targetType, targetID, ownerSpec)
	if err != nil {
		return 0, err
	}
	gid, err := resolveTargetGID(ctx, targetType, targetID, groupSpec)
	if err != nil {
		return 0, err
	}
	if parsedMode == nil && uid < 0 && gid < 0 {
		return 0, fmt.Errorf("未指定需要修改的权限或属主/属组")
	}

	applyOne := func(rel string, isSymlink bool) error {
		hostPath := root.abs(rel)
		if uid >= 0 || gid >= 0 {
			if isSymlink {
				if err := os.Lchown(hostPath, uid, gid); err != nil {
					return err
				}
			} else {
				if err := os.Chown(hostPath, uid, gid); err != nil {
					return err
				}
			}
		}
		// Never chmod symlinks because Linux chmod dereferences them onto target paths.
		if parsedMode != nil && !isSymlink {
			sysMode := uint32(*parsedMode & 0o7777)
			if sysMode == 0 && *parsedMode != 0 {
				sysMode = uint32(parsedMode.Perm())
			}
			if err := syscall.Chmod(hostPath, sysMode); err != nil {
				return err
			}
		}
		return nil
	}

	linfo, err := root.Lstat(rel)
	if err != nil {
		return 0, fmt.Errorf("读取目标属性失败: %v", err)
	}
	if !recursive || !linfo.IsDir() {
		isSymlink := linfo.Mode()&os.ModeSymlink != 0
		if err := applyOne(rel, isSymlink); err != nil {
			return 0, fmt.Errorf("应用权限或属主失败 (%s): %v", vPath, err)
		}
		return 1, nil
	}

	count := 0
	walkErr := walkRootDir(root, rel, func(childRel string, d fs.DirEntry) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		isSymlink := d.Type()&os.ModeSymlink != 0
		if err := applyOne(childRel, isSymlink); err != nil {
			return fmt.Errorf("%s: %v", childRel, err)
		}
		count++
		return nil
	})
	return count, walkErr
}

// walkRootDir 在受限根内递归遍历 rel，回调使用根内相对路径：
// 容器目标相对 rootfs 根（root.base），宿主机目标即绝对路径本身。
func walkRootDir(root *fsRoot, rel string, fn func(childRel string, d fs.DirEntry) error) error {
	hostPath := root.abs(rel)
	base := root.base
	return filepath.WalkDir(hostPath, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		childRel := strings.TrimPrefix(p, base)
		childRel = strings.TrimPrefix(childRel, "/")
		return fn(childRel, d)
	})
}
