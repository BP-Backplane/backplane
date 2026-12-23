package agent

import (
	"fmt"
	"path/filepath"
	"strings"
)

type mirrorTargets struct {
	debianMain     string
	debianSecurity string
	ubuntuMain     string
	ubuntuSecurity string
	pveNoSub       string
	cephNoSub      string
	supportsPVE    bool
}

func resolveMirrorTargets(osInfo AptOSInfo, req AptMirrorRequest) (mirrorTargets, error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}

	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return mirrorTargets{}, fmt.Errorf("请选择镜像源预设")
	}

	if presetID == "custom" {
		base, err := validateCustomBaseURL(req.CustomBaseURL)
		if err != nil {
			return mirrorTargets{}, err
		}
		debMain := base + "/debian"
		debSec := base + "/debian-security"
		ubuPath := "/ubuntu"
		if osInfo.HasUbuntuPorts {
			ubuPath = "/ubuntu-ports"
		}
		ubuMain := base + ubuPath
		// If user pasted a direct repo path like https://mirror.example.com/ubuntu or /debian, honor it directly.
		lowBase := strings.ToLower(base)
		switch {
		case strings.HasSuffix(lowBase, "/debian"):
			debMain = base
			debSec = strings.TrimSuffix(base, "/debian") + "/debian-security"
		case strings.HasSuffix(lowBase, "/ubuntu-ports"):
			ubuMain = base
		case strings.HasSuffix(lowBase, "/ubuntu"):
			ubuMain = base
		}
		ubuSec := ubuMain
		if !req.IncludeSecurity {
			debSec = proto + "://security.debian.org/debian-security"
			if osInfo.HasUbuntuPorts {
				ubuSec = "http://ports.ubuntu.com/ubuntu-ports"
			} else {
				ubuSec = proto + "://security.ubuntu.com/ubuntu"
			}
		}
		return mirrorTargets{
			debianMain:     debMain,
			debianSecurity: debSec,
			ubuntuMain:     ubuMain,
			ubuntuSecurity: ubuSec,
		}, nil
	}

	if presetID == "official" {
		debMain := proto + "://deb.debian.org/debian"
		debSec := proto + "://security.debian.org/debian-security"
		ubuMain := "http://archive.ubuntu.com/ubuntu"
		ubuSec := "http://security.ubuntu.com/ubuntu"
		if proto == "https" {
			// Ubuntu official archive/security supports HTTPS too, though ports.ubuntu.com prefers http/https.
			ubuMain = "https://archive.ubuntu.com/ubuntu"
			ubuSec = "https://security.ubuntu.com/ubuntu"
		}
		if osInfo.HasUbuntuPorts {
			ubuMain = proto + "://ports.ubuntu.com/ubuntu-ports"
			ubuSec = proto + "://ports.ubuntu.com/ubuntu-ports"
		}
		return mirrorTargets{
			debianMain:     debMain,
			debianSecurity: debSec,
			ubuntuMain:     ubuMain,
			ubuntuSecurity: ubuSec,
			pveNoSub:       "http://download.proxmox.com/debian/pve",
			cephNoSub:      "http://download.proxmox.com/debian/ceph-quincy",
			supportsPVE:    true,
		}, nil
	}

	var host string
	var supportsPVE bool
	for _, p := range BuiltinMirrorPresets() {
		if p.ID == presetID {
			host = p.Host
			supportsPVE = p.SupportsProxmox
			break
		}
	}
	if host == "" {
		return mirrorTargets{}, fmt.Errorf("未知的镜像源预设: %s", presetID)
	}

	debMain := fmt.Sprintf("%s://%s/debian", proto, host)
	debSec := fmt.Sprintf("%s://%s/debian-security", proto, host)
	ubuPath := "/ubuntu"
	if osInfo.HasUbuntuPorts {
		ubuPath = "/ubuntu-ports"
	}
	ubuMain := fmt.Sprintf("%s://%s%s", proto, host, ubuPath)
	ubuSec := ubuMain

	if !req.IncludeSecurity {
		debSec = proto + "://security.debian.org/debian-security"
		if osInfo.HasUbuntuPorts {
			ubuSec = proto + "://ports.ubuntu.com/ubuntu-ports"
		} else {
			ubuSec = proto + "://security.ubuntu.com/ubuntu"
		}
	}

	var pveNoSub string
	if supportsPVE {
		pveNoSub = fmt.Sprintf("%s://%s/proxmox/debian/pve", proto, host)
	}

	return mirrorTargets{
		debianMain:     debMain,
		debianSecurity: debSec,
		ubuntuMain:     ubuMain,
		ubuntuSecurity: ubuSec,
		pveNoSub:       pveNoSub,
		supportsPVE:    supportsPVE,
	}, nil
}

// BuildMirrorPlan computes the exact set of file updates for a mirror switch request without writing disk.
func BuildMirrorPlan(snap AptSourcesSnapshot, req AptMirrorRequest, aptDir string) (*AptMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	targets, err := resolveMirrorTargets(snap.OS, req)
	if err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "rewrite"
	}
	if mode != "rewrite" && mode != "template" {
		return nil, fmt.Errorf("不支持的换源模式: %s", mode)
	}

	plan := &AptMirrorPlan{
		Changes: []AptPlannedFileChange{},
	}

	if snap.OS.IsPVE && !targets.supportsPVE && strings.ToLower(req.PresetID) != "custom" {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("所选镜像源 (%s) 暂不提供 Proxmox VE 仓库镜像，PVE 专属源将保持不变", req.PresetID))
	}

	if mode == "template" {
		return buildTemplateMirrorPlan(snap, req, targets, aptDir, plan)
	}

	matchedDistroRepos := 0
	for _, f := range snap.Files {
		if !f.Exists {
			continue
		}
		var after string
		var changed bool
		var matched int
		if f.Format == "sources" {
			after, changed, matched = rewriteDeb822File(f.Content, f.Path, targets, req)
		} else {
			after, changed, matched = rewriteListFile(f.Content, f.Path, targets, req)
		}
		matchedDistroRepos += matched
		if changed {
			plan.Changes = append(plan.Changes, AptPlannedFileChange{
				Path:          f.Path,
				Action:        "update",
				BeforeContent: f.Content,
				AfterContent:  after,
				Changed:       true,
				Summary:       fmt.Sprintf("更新 %s 中的软件源配置", f.Name),
			})
		}
	}

	if matchedDistroRepos == 0 {
		// Host had no active/recognized main OS repos (e.g. empty sources.list); generate canonical template.
		return buildTemplateMirrorPlan(snap, req, targets, aptDir, plan)
	}

	return plan, nil
}

func buildTemplateMirrorPlan(snap AptSourcesSnapshot, req AptMirrorRequest, targets mirrorTargets, aptDir string, plan *AptMirrorPlan) (*AptMirrorPlan, error) {
	codename := snap.OS.Codename
	if codename == "" {
		return nil, fmt.Errorf("无法识别系统发行版代号 (VERSION_CODENAME)，请改用手动编辑或智能替换模式")
	}

	// Prefer DEB822 if ubuntu.sources or debian.sources already exists on the node.
	var targetFile *AptSourceFile
	useDeb822 := false
	for i := range snap.Files {
		f := &snap.Files[i]
		if f.Exists && (f.Name == "ubuntu.sources" || f.Name == "debian.sources") {
			targetFile = f
			useDeb822 = true
			break
		}
	}

	var targetPath, beforeContent, afterContent string
	if useDeb822 && targetFile != nil {
		targetPath = targetFile.Path
		beforeContent = targetFile.Content
		afterContent = generateTemplateDeb822(snap.OS, targets, req)
	} else {
		targetPath = filepath.Join(aptDir, "sources.list")
		for _, f := range snap.Files {
			if f.Path == targetPath {
				beforeContent = f.Content
				break
			}
		}
		afterContent = generateTemplateList(snap.OS, targets, req)
	}

	action := "update"
	if beforeContent == "" {
		action = "create"
	}
	changed := strings.ReplaceAll(beforeContent, "\r\n", "\n") != strings.ReplaceAll(afterContent, "\r\n", "\n")
	plan.Changes = append(plan.Changes, AptPlannedFileChange{
		Path:          targetPath,
		Action:        action,
		BeforeContent: beforeContent,
		AfterContent:  afterContent,
		Changed:       changed,
		Summary:       fmt.Sprintf("按 %s (%s) 标准模板生成软件源", snap.OS.ID, codename),
	})

	if req.DisableEnterprise {
		for _, f := range snap.Files {
			if !f.Exists {
				continue
			}
			var after string
			var entChanged bool
			if f.Format == "sources" {
				after, entChanged, _ = rewriteDeb822File(f.Content, f.Path, targets, req)
			} else {
				after, entChanged, _ = rewriteListFile(f.Content, f.Path, targets, req)
			}
			if entChanged && f.Path != targetPath {
				plan.Changes = append(plan.Changes, AptPlannedFileChange{
					Path:          f.Path,
					Action:        "update",
					BeforeContent: f.Content,
					AfterContent:  after,
					Changed:       true,
					Summary:       fmt.Sprintf("禁用 %s 中的企业订阅源", f.Name),
				})
			}
		}
	}

	return plan, nil
}

func generateTemplateList(osInfo AptOSInfo, targets mirrorTargets, req AptMirrorRequest) string {
	codename := osInfo.Codename
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	if isUbuntuOS(osInfo) {
		comps := "main restricted universe multiverse"
		suites := []string{codename, codename + "-updates", codename + "-backports"}
		for _, s := range suites {
			fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.ubuntuMain, s, comps)
			if req.IncludeDebSrc {
				fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.ubuntuMain, s, comps)
			} else {
				fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.ubuntuMain, s, comps)
			}
		}
		fmt.Fprintf(&b, "deb %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		if req.IncludeDebSrc {
			fmt.Fprintf(&b, "deb-src %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		} else {
			fmt.Fprintf(&b, "# deb-src %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		}
		return b.String()
	}

	// Debian
	comps := "main contrib non-free"
	if codename == "bookworm" || codename == "trixie" || codename == "forky" || codename == "sid" {
		comps = "main contrib non-free non-free-firmware"
	}
	suites := []string{codename, codename + "-updates", codename + "-backports"}
	for _, s := range suites {
		fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.debianMain, s, comps)
		if req.IncludeDebSrc {
			fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.debianMain, s, comps)
		} else {
			fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.debianMain, s, comps)
		}
	}
	secSuite := codename + "-security"
	if codename == "buster" {
		secSuite = "buster/updates"
	}
	fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	if req.IncludeDebSrc {
		fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	} else {
		fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	}
	return b.String()
}

func generateTemplateDeb822(osInfo AptOSInfo, targets mirrorTargets, req AptMirrorRequest) string {
	codename := osInfo.Codename
	types := "deb"
	if req.IncludeDebSrc {
		types = "deb deb-src"
	}
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	if isUbuntuOS(osInfo) {
		fmt.Fprintf(&b, "Types: %s\n", types)
		fmt.Fprintf(&b, "URIs: %s/\n", targets.ubuntuMain)
		fmt.Fprintf(&b, "Suites: %s %s-updates %s-backports\n", codename, codename, codename)
		b.WriteString("Components: main restricted universe multiverse\n")
		b.WriteString("Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n\n")

		fmt.Fprintf(&b, "Types: %s\n", types)
		fmt.Fprintf(&b, "URIs: %s/\n", targets.ubuntuSecurity)
		fmt.Fprintf(&b, "Suites: %s-security\n", codename)
		b.WriteString("Components: main restricted universe multiverse\n")
		b.WriteString("Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n")
		return b.String()
	}

	comps := "main contrib non-free"
	if codename == "bookworm" || codename == "trixie" || codename == "forky" || codename == "sid" {
		comps = "main contrib non-free non-free-firmware"
	}
	secSuite := codename + "-security"
	if codename == "buster" {
		secSuite = "buster/updates"
	}
	fmt.Fprintf(&b, "Types: %s\n", types)
	fmt.Fprintf(&b, "URIs: %s/\n", targets.debianMain)
	fmt.Fprintf(&b, "Suites: %s %s-updates %s-backports\n", codename, codename, codename)
	fmt.Fprintf(&b, "Components: %s\n", comps)
	b.WriteString("Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg\n\n")

	fmt.Fprintf(&b, "Types: %s\n", types)
	fmt.Fprintf(&b, "URIs: %s/\n", targets.debianSecurity)
	fmt.Fprintf(&b, "Suites: %s\n", secSuite)
	fmt.Fprintf(&b, "Components: %s\n", comps)
	b.WriteString("Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg\n")
	return b.String()
}

func rewriteListFile(content, filePath string, targets mirrorTargets, req AptMirrorRequest) (after string, changed bool, matchedDistro int) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	out := make([]string, len(lines))
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		commented := false
		body := trimmed
		if strings.HasPrefix(body, "#") {
			candidate := strings.TrimSpace(strings.TrimLeft(body, "#"))
			if !startsWithDebKeyword(candidate) {
				continue
			}
			commented = true
			body = candidate
		}
		entry, ok := parseSingleListLine(body, i+1, !commented, raw)
		if !ok || len(entry.URIs) == 0 {
			continue
		}
		cls := classifyDistroURI(entry.URIs[0], entry.Suites, filePath)
		if cls == repoOther {
			continue
		}
		if cls == repoPVEEnterprise {
			if req.DisableEnterprise && !commented {
				out[i] = "# " + strings.TrimSpace(raw)
				changed = true
			}
			continue
		}
		if cls != repoPVENoSub {
			matchedDistro++
		}

		newURI, replaced := targetURIForClass(cls, targets, entry.URIs[0])
		isDebSrc := len(entry.Types) > 0 && entry.Types[0] == "deb-src"

		// Determine desired comment state for deb-src lines when active or commented deb-src matches distro.
		wantCommented := commented
		if isDebSrc && (!commented || req.IncludeDebSrc) {
			wantCommented = !req.IncludeDebSrc
		}
		// Never uncomment a commented `deb ` line automatically unless it's deb-src with IncludeDebSrc.
		if !isDebSrc && commented {
			continue
		}

		rebuilt := body
		if replaced && newURI != entry.URIs[0] {
			rebuilt = replaceFirstTokenOccurrence(body, entry.URIs[0], newURI)
		}
		if wantCommented {
			rebuilt = "# " + rebuilt
		}
		if rebuilt != raw {
			out[i] = rebuilt
			changed = true
		}
	}
	res := strings.Join(out, "\n")
	return res, changed, matchedDistro
}

func replaceFirstTokenOccurrence(line, oldVal, newVal string) string {
	idx := strings.Index(line, oldVal)
	if idx < 0 {
		return line
	}
	return line[:idx] + newVal + line[idx+len(oldVal):]
}
