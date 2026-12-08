package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDnfBackendRegistrationAndDetect(t *testing.T) {
	b, ok := getPkgManager("dnf")
	if !ok {
		t.Fatalf("expected dnf backend to be registered in init()")
	}
	if b.ID() != "dnf" {
		t.Fatalf("expected ID() == dnf, got %q", b.ID())
	}
	if b.Label() != "DNF / YUM (RHEL 系)" {
		t.Fatalf("unexpected Label(): %q", b.Label())
	}

	if got := (dnfEnv{hasDnf: true, hasYum: true}).updateCmd(); got != "dnf makecache" {
		t.Fatalf("expected dnf makecache when dnf exists, got %q", got)
	}
	if got := (dnfEnv{hasDnf: false, hasYum: true}).updateCmd(); got != "yum makecache" {
		t.Fatalf("expected yum makecache when only yum exists, got %q", got)
	}
	if got := (dnfEnv{hasDnf: false, hasYum: false}).updateCmd(); got != "dnf makecache" {
		t.Fatalf("expected default dnf makecache, got %q", got)
	}

	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=rocky\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"9.4\"\nPRETTY_NAME=\"Rocky Linux 9.4\"\n"), 0o644)

	if detectDnfWithEnv(dnfEnv{reposDir: reposDir, hasDnf: true, goos: "darwin"}) {
		t.Fatalf("expected detect false on non-linux")
	}
	if detectDnfWithEnv(dnfEnv{reposDir: filepath.Join(tmp, "missing"), hasDnf: true, goos: "linux"}) {
		t.Fatalf("expected detect false when reposDir missing")
	}
	if detectDnfWithEnv(dnfEnv{reposDir: reposDir, hasDnf: false, hasYum: false, goos: "linux"}) {
		t.Fatalf("expected detect false when neither dnf nor yum is present")
	}
	if !detectDnfWithEnv(dnfEnv{reposDir: reposDir, hasYum: true, goos: "linux"}) {
		t.Fatalf("expected detect true on linux with reposDir and yum")
	}

	_ = os.WriteFile(filepath.Join(reposDir, "rocky.repo"), []byte("[baseos]\nname=BaseOS\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"), 0o644)
	snap := collectDnfSnapshotWithEnv(context.Background(), dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
	})
	if !snap.Supported || snap.Manager != "dnf" || snap.UpdateCmd != "dnf makecache" {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}
	if !snap.Capabilities.CanCreateFile || !snap.Capabilities.CanDeleteFile || !snap.Capabilities.SupportsProtocol || snap.Capabilities.SupportsTemplate {
		t.Fatalf("unexpected capabilities: %+v", snap.Capabilities)
	}
	if len(snap.Capabilities.NewFileFormats) != 1 || snap.Capabilities.NewFileFormats[0] != "repo" {
		t.Fatalf("unexpected NewFileFormats: %+v", snap.Capabilities.NewFileFormats)
	}
	if len(snap.Files) != 1 || snap.Files[0].Format != "ini" || !snap.Files[0].CanDelete || snap.Files[0].IsMain {
		t.Fatalf("unexpected files in snapshot: %+v", snap.Files)
	}
	if len(snap.ActiveMirrors) != 1 || snap.ActiveMirrors[0] != "dl.rockylinux.org" {
		t.Fatalf("unexpected ActiveMirrors: %+v", snap.ActiveMirrors)
	}
}

func TestDnfParseRepoContent(t *testing.T) {
	content := `# Rocky Linux repos
; Semicolon comment

[baseos]
name=Rocky Linux $releasever - BaseOS
baseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/
        https://mirrors.example.com/rocky/$releasever/BaseOS/$basearch/os/
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-9
       https://dl.rockylinux.org/pub/rocky/RPM-GPG-KEY-Rocky-9

[appstream]
name=Rocky Linux $releasever - AppStream
mirrorlist=https://mirrors.rockylinux.org/mirrorlist?arch=$basearch&repo=AppStream-$releasever
enabled=yes

[crb]
name=CRB
metalink=https://mirrors.example.org/metalink?repo=crb
enabled=0

[devel]
name=Devel
baseurl=https://dl.rockylinux.org/pub/rocky/$releasever/devel/$basearch/os/
enabled=false
`
	entries := ParseDnfRepoContent(content)
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d: %+v", len(entries), entries)
	}

	// [baseos]: enabled omitted -> defaults to true; multiline baseurl & gpgkey
	if entries[0].Section != "baseos" || entries[0].Name != "Rocky Linux $releasever - BaseOS" || !entries[0].Enabled {
		t.Fatalf("unexpected entry 0: %+v", entries[0])
	}
	if len(entries[0].Types) != 1 || entries[0].Types[0] != "rpm" {
		t.Fatalf("expected rpm type, got %+v", entries[0].Types)
	}
	if len(entries[0].URIs) != 2 {
		t.Fatalf("expected 2 multiline baseurls, got %+v", entries[0].URIs)
	}
	if !strings.Contains(entries[0].SignedBy, "RPM-GPG-KEY-Rocky-9") || !strings.Contains(entries[0].SignedBy, "https://dl.rockylinux.org/pub/rocky/RPM-GPG-KEY-Rocky-9") {
		t.Fatalf("unexpected SignedBy: %q", entries[0].SignedBy)
	}

	// [appstream]: enabled=yes -> true; mirrorlist
	if entries[1].Section != "appstream" || !entries[1].Enabled || len(entries[1].URIs) != 1 {
		t.Fatalf("unexpected entry 1: %+v", entries[1])
	}

	// [crb]: enabled=0 -> false; metalink
	if entries[2].Section != "crb" || entries[2].Enabled || len(entries[2].URIs) != 1 {
		t.Fatalf("unexpected entry 2: %+v", entries[2])
	}

	// [devel]: enabled=false -> false
	if entries[3].Section != "devel" || entries[3].Enabled {
		t.Fatalf("unexpected entry 3: %+v", entries[3])
	}
}

func TestDnfValidatePathAndContent(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	if err := os.MkdirAll(reposDir, 0o755); err != nil {
		t.Fatal(err)
	}

	validPath := filepath.Join(reposDir, "Rocky-BaseOS_9.repo")
	if got, err := ValidateDnfRepoPath(reposDir, validPath); err != nil || got != validPath {
		t.Fatalf("expected valid path, got %q err=%v", got, err)
	}

	invalidPaths := []string{
		"",
		filepath.Join(reposDir, "../passwd"),
		filepath.Join(reposDir, "sub", "test.repo"),
		filepath.Join(reposDir, ".hidden.repo"),
		filepath.Join(reposDir, "bad.txt"),
		filepath.Join(reposDir, "bad repo.repo"),
		"/etc/passwd",
	}
	for _, p := range invalidPaths {
		if _, err := ValidateDnfRepoPath(reposDir, p); err == nil {
			t.Fatalf("expected path %q to be rejected", p)
		}
	}

	// Symlink must be rejected
	targetFile := filepath.Join(tmp, "real.repo")
	_ = os.WriteFile(targetFile, []byte("[x]\nname=x\n"), 0o644)
	symPath := filepath.Join(reposDir, "link.repo")
	if err := os.Symlink(targetFile, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateDnfRepoPath(reposDir, symPath); err == nil {
		t.Fatalf("expected symlink %q to be rejected", symPath)
	}

	// Valid content with comments, DNF vars, and multiline baseurl/gpgkey
	validContent := `# comment
; another comment

[baseos]
name=Rocky Linux $releasever - BaseOS
baseurl=
    https://dl.rockylinux.org/$contentdir/$releasever/BaseOS/$basearch/os/
    http://mirror.example.com/rocky/$releasever/BaseOS/$basearch/os/
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-9
       https://dl.rockylinux.org/pub/rocky/RPM-GPG-KEY-Rocky-9
enabled=1
`
	if diags := ValidateDnfRepoContent(validContent); len(diags) != 0 {
		t.Fatalf("expected valid content to pass, got %+v", diags)
	}

	invalidCases := []struct {
		name    string
		content string
	}{
		{"before_section", "name=orphan\n[baseos]\nname=ok\n"},
		{"empty_section", "[]\nname=bad\n"},
		{"whitespace_section", "[   ]\nname=bad\n"},
		{"unclosed_section", "[baseos\nname=bad\n"},
		{"trailing_after_section", "[baseos] garbage\nname=bad\n"},
		{"missing_equals", "[baseos]\nnot_a_kv_line\n"},
		{"bad_indented_cont", "[baseos]\nname=BaseOS\n  dangling_continuation\n"},
		{"bad_baseurl_scheme", "[baseos]\nbaseurl=javascript:alert(1)\n"},
		{"bad_mirrorlist", "[baseos]\nmirrorlist=not-a-url\n"},
		{"empty_metalink", "[baseos]\nmetalink=\n"},
		{"empty_baseurl", "[baseos]\nbaseurl=\nname=next\n"},
		{"bad_multiline_baseurl", "[baseos]\nbaseurl=https://ok.example.com/repo/\n  bad://\n"},
	}
	for _, tc := range invalidCases {
		diags := ValidateDnfRepoContent(tc.content)
		if len(diags) == 0 {
			t.Errorf("case %s: expected validation diagnostic, got none", tc.name)
		}
	}
}

func TestDnfMirrorRewriteRockyAndRestoreOfficial(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	_ = os.MkdirAll(reposDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)

	rockyRepo := `[baseos]
name=Rocky Linux $releasever - BaseOS
mirrorlist=https://mirrors.rockylinux.org/mirrorlist?arch=$basearch&repo=BaseOS-$releasever$rltype
#baseurl=http://dl.rockylinux.org/$contentdir/$releasever/BaseOS/$basearch/os/
gpgcheck=1
enabled=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-Rocky-9

[crb]
name=Rocky Linux $releasever - CRB
mirrorlist=https://mirrors.rockylinux.org/mirrorlist?arch=$basearch&repo=CRB-$releasever$rltype
#baseurl=http://dl.rockylinux.org/$contentdir/$releasever/CRB/$basearch/os/
gpgcheck=1
enabled=0
`
	repoPath := filepath.Join(reposDir, "rocky.repo")
	_ = os.WriteFile(repoPath, []byte(rockyRepo), 0o644)

	env := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
	}

	// Switch official -> tuna
	res, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "tuna",
		Protocol: "https",
	})
	if err != nil {
		t.Fatalf("apply tuna failed: %v", err)
	}
	afterTunaBytes, _ := os.ReadFile(repoPath)
	afterTuna := string(afterTunaBytes)
	if !strings.Contains(afterTuna, "# mirrorlist=https://mirrors.rockylinux.org/mirrorlist?arch=$basearch&repo=BaseOS-$releasever$rltype") {
		t.Fatalf("expected mirrorlist commented out:\n%s", afterTuna)
	}
	if !strings.Contains(afterTuna, "baseurl=https://mirrors.tuna.tsinghua.edu.cn/rocky/$releasever/BaseOS/$basearch/os/") {
		t.Fatalf("expected BaseOS baseurl rewritten to tuna:\n%s", afterTuna)
	}
	if !strings.Contains(afterTuna, "baseurl=https://mirrors.tuna.tsinghua.edu.cn/rocky/$releasever/CRB/$basearch/os/") {
		t.Fatalf("expected CRB baseurl rewritten to tuna:\n%s", afterTuna)
	}
	snapAfter := res["snapshot"].(PkgSourcesSnapshot)
	if len(snapAfter.ActiveMirrors) != 1 || snapAfter.ActiveMirrors[0] != "mirrors.tuna.tsinghua.edu.cn" {
		t.Fatalf("unexpected ActiveMirrors after tuna: %+v", snapAfter.ActiveMirrors)
	}

	// Switch tuna -> aliyun
	if _, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "aliyun",
		Protocol: "https",
	}); err != nil {
		t.Fatalf("apply aliyun failed: %v", err)
	}
	afterAliyunBytes, _ := os.ReadFile(repoPath)
	afterAliyun := string(afterAliyunBytes)
	if !strings.Contains(afterAliyun, "baseurl=https://mirrors.aliyun.com/rocky/$releasever/BaseOS/$basearch/os/") {
		t.Fatalf("expected BaseOS baseurl rewritten to aliyun:\n%s", afterAliyun)
	}

	// Restore back to official
	if _, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "official",
		Protocol: "https",
	}); err != nil {
		t.Fatalf("restore official failed: %v", err)
	}
	afterOfficialBytes, _ := os.ReadFile(repoPath)
	afterOfficial := string(afterOfficialBytes)
	if !strings.Contains(afterOfficial, "\nmirrorlist=https://mirrors.rockylinux.org/mirrorlist?arch=$basearch&repo=BaseOS-$releasever$rltype\n") {
		t.Fatalf("expected mirrorlist uncommented when restored to official:\n%s", afterOfficial)
	}
	if !strings.Contains(afterOfficial, "# baseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/") {
		t.Fatalf("expected baseurl commented and restored to official:\n%s", afterOfficial)
	}

	// Idempotent check
	plan, err := previewDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "official",
		Protocol: "https",
	})
	if err != nil {
		t.Fatalf("preview official failed: %v", err)
	}
	if len(plan.Changes) != 0 {
		t.Fatalf("expected 0 changes on idempotent official preview, got %+v", plan.Changes)
	}
}

func TestDnfMirrorRewriteAlmaCentOSFedoraEPELOpenEulerAnolis(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	_ = os.MkdirAll(reposDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=centos\nVERSION_ID=\"9\"\n"), 0o644)

	files := map[string]string{
		"almalinux-baseos.repo": `[baseos]
name=AlmaLinux $releasever - BaseOS
mirrorlist=https://mirrors.almalinux.org/mirrorlist/$releasever/baseos
# baseurl=https://repo.almalinux.org/almalinux/$releasever/BaseOS/$basearch/os/
enabled=1
`,
		"centos-stream.repo": `[baseos]
name=CentOS Stream $releasever - BaseOS
metalink=https://mirrors.centos.org/metalink?repo=centos-baseos-$stream&arch=$basearch&protocol=https,http
enabled=1
`,
		"CentOS-Base.repo": `[base]
name=CentOS-$releasever - Base
mirrorlist=http://mirrorlist.centos.org/?release=$releasever&arch=$basearch&repo=os&infra=$infra
#baseurl=http://mirror.centos.org/centos/$releasever/os/$basearch/
enabled=1

[vault-base]
name=CentOS-7.9.2009 - Base
baseurl=https://vault.centos.org/7.9.2009/os/$basearch/
enabled=1
`,
		"fedora.repo": `[fedora]
name=Fedora $releasever - $basearch
#baseurl=http://download.example/pub/fedora/linux/releases/$releasever/Everything/$basearch/os/
metalink=https://mirrors.fedoraproject.org/metalink?repo=fedora-$releasever&arch=$basearch
enabled=1
`,
		"epel.repo": `[epel]
name=Extra Packages for Enterprise Linux $releasever - $basearch
#baseurl=https://download.example/pub/epel/$releasever/Everything/$basearch/
metalink=https://mirrors.fedoraproject.org/metalink?repo=epel-$releasever&arch=$basearch
enabled=1
`,
		"openEuler.repo": `[OS]
name=OS
baseurl=http://repo.openeuler.org/openEuler-22.03-LTS/OS/$basearch/
enabled=1
`,
		"AnolisOS-BaseOS.repo": `[BaseOS]
name=AnolisOS-$releasever - BaseOS
baseurl=http://mirrors.openanolis.cn/anolis/$releasever/BaseOS/$basearch/os
enabled=1
`,
	}
	for name, content := range files {
		_ = os.WriteFile(filepath.Join(reposDir, name), []byte(content), 0o644)
	}

	env := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
	}

	if _, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "ustc",
		Protocol: "https",
	}); err != nil {
		t.Fatalf("apply ustc failed: %v", err)
	}

	expectations := map[string][]string{
		"almalinux-baseos.repo": {
			"# mirrorlist=https://mirrors.almalinux.org/mirrorlist/$releasever/baseos",
			"baseurl=https://mirrors.ustc.edu.cn/almalinux/$releasever/BaseOS/$basearch/os/",
		},
		"centos-stream.repo": {
			"# metalink=https://mirrors.centos.org/metalink?repo=centos-baseos-$stream&arch=$basearch&protocol=https,http",
			"baseurl=https://mirrors.ustc.edu.cn/centos-stream/$stream/BaseOS/$basearch/os/",
		},
		"CentOS-Base.repo": {
			"baseurl=https://mirrors.ustc.edu.cn/centos/$releasever/os/$basearch/",
			"baseurl=https://mirrors.ustc.edu.cn/centos-vault/7.9.2009/os/$basearch/",
		},
		"fedora.repo": {
			"# metalink=https://mirrors.fedoraproject.org/metalink?repo=fedora-$releasever&arch=$basearch",
			"baseurl=https://mirrors.ustc.edu.cn/fedora/releases/$releasever/Everything/$basearch/os/",
		},
		"epel.repo": {
			"# metalink=https://mirrors.fedoraproject.org/metalink?repo=epel-$releasever&arch=$basearch",
			"baseurl=https://mirrors.ustc.edu.cn/epel/$releasever/Everything/$basearch/",
		},
		"openEuler.repo": {
			"baseurl=https://mirrors.ustc.edu.cn/openeuler/openEuler-22.03-LTS/OS/$basearch/",
		},
		"AnolisOS-BaseOS.repo": {
			"baseurl=https://mirrors.ustc.edu.cn/anolis/$releasever/BaseOS/$basearch/os",
		},
	}

	for name, wants := range expectations {
		raw, _ := os.ReadFile(filepath.Join(reposDir, name))
		got := string(raw)
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Errorf("%s: expected %q in:\n%s", name, w, got)
			}
		}
	}

	// Restore all to official
	if _, err := applyDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "official",
		Protocol: "https",
	}); err != nil {
		t.Fatalf("restore official failed: %v", err)
	}

	officialExpectations := map[string][]string{
		"almalinux-baseos.repo": {
			"\nmirrorlist=https://mirrors.almalinux.org/mirrorlist/$releasever/baseos\n",
			"# baseurl=https://repo.almalinux.org/almalinux/$releasever/BaseOS/$basearch/os/",
		},
		"centos-stream.repo": {
			"\nmetalink=https://mirrors.centos.org/metalink?repo=centos-baseos-$stream&arch=$basearch&protocol=https,http\n",
			"# baseurl=https://mirror.stream.centos.org/$stream/BaseOS/$basearch/os/",
		},
		"CentOS-Base.repo": {
			"\nmirrorlist=http://mirrorlist.centos.org/?release=$releasever&arch=$basearch&repo=os&infra=$infra\n",
			"baseurl=https://vault.centos.org/7.9.2009/os/$basearch/",
		},
		"fedora.repo": {
			"\nmetalink=https://mirrors.fedoraproject.org/metalink?repo=fedora-$releasever&arch=$basearch\n",
			"# baseurl=https://download.fedoraproject.org/pub/fedora/linux/releases/$releasever/Everything/$basearch/os/",
		},
		"epel.repo": {
			"\nmetalink=https://mirrors.fedoraproject.org/metalink?repo=epel-$releasever&arch=$basearch\n",
			"# baseurl=https://download.fedoraproject.org/pub/epel/$releasever/Everything/$basearch/",
		},
		"openEuler.repo": {
			"baseurl=https://repo.openeuler.org/openEuler-22.03-LTS/OS/$basearch/",
		},
		"AnolisOS-BaseOS.repo": {
			"baseurl=https://mirrors.openanolis.cn/anolis/$releasever/BaseOS/$basearch/os",
		},
	}

	for name, wants := range officialExpectations {
		raw, _ := os.ReadFile(filepath.Join(reposDir, name))
		got := string(raw)
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Errorf("official %s: expected %q in:\n%s", name, w, got)
			}
		}
	}
}

func TestDnfThirdPartyReposPreserved(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	_ = os.MkdirAll(reposDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)

	thirdParty := map[string]string{
		"docker-ce.repo": `[docker-ce-stable]
name=Docker CE Stable - $basearch
baseurl=https://download.docker.com/linux/centos/$releasever/$basearch/stable
enabled=1
`,
		"docker-ce-tuna.repo": `[docker-ce-tuna]
name=Docker CE TUNA
baseurl=https://mirrors.tuna.tsinghua.edu.cn/docker-ce/linux/centos/$releasever/$basearch/stable
enabled=1
`,
		"kubernetes.repo": `[kubernetes]
name=Kubernetes
baseurl=https://pkgs.k8s.io/core:/stable:/v1.30/rpm/
enabled=1
`,
		"microsoft.repo": `[packages-microsoft-com-prod]
name=Microsoft Prod
baseurl=https://packages.microsoft.com/centos/8/prod/
enabled=1
`,
		"nvidia-container-toolkit.repo": `[nvidia-container-toolkit]
name=NVIDIA Container Toolkit
baseurl=https://nvidia.github.io/libnvidia-container/stable/rpm/$basearch
enabled=1
`,
	}
	for name, content := range thirdParty {
		_ = os.WriteFile(filepath.Join(reposDir, name), []byte(content), 0o644)
	}
	_ = os.WriteFile(filepath.Join(reposDir, "rocky.repo"), []byte("[baseos]\nname=BaseOS\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"), 0o644)

	env := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
	}

	plan, err := previewDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "aliyun",
		Protocol: "https",
	})
	if err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if len(plan.Changes) != 1 || filepath.Base(plan.Changes[0].Path) != "rocky.repo" {
		t.Fatalf("expected ONLY rocky.repo to change, got %+v", plan.Changes)
	}
}

func TestDnfCustomMirrorURLAndProtocol(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	_ = os.MkdirAll(reposDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(reposDir, "rocky.repo"), []byte("[baseos]\nname=BaseOS\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"), 0o644)

	env := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
	}

	if _, err := previewDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID:      "custom",
		CustomBaseURL: "ftp://invalid.example.com",
	}); err == nil {
		t.Fatalf("expected invalid custom URL scheme to fail")
	}

	plan, err := previewDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID:      "custom",
		CustomBaseURL: "https://mirror.corp.internal/rocky/",
	})
	if err != nil {
		t.Fatalf("custom preview failed: %v", err)
	}
	if len(plan.Changes) != 1 || !strings.Contains(plan.Changes[0].AfterContent, "baseurl=https://mirror.corp.internal/rocky/$releasever/BaseOS/$basearch/os/") {
		t.Fatalf("unexpected custom mirror rewrite: %+v", plan.Changes)
	}

	httpPlan, err := previewDnfMirrorWithEnv(context.Background(), env, PkgMirrorRequest{
		PresetID: "tencent",
		Protocol: "http",
	})
	if err != nil {
		t.Fatalf("http preset preview failed: %v", err)
	}
	if len(httpPlan.Changes) != 1 || !strings.Contains(httpPlan.Changes[0].AfterContent, "baseurl=http://mirrors.cloud.tencent.com/rocky/$releasever/BaseOS/$basearch/os/") {
		t.Fatalf("expected http protocol rewrite, got %+v", httpPlan.Changes)
	}
}

func TestDnfSaveApplyRollbackAndDelete(t *testing.T) {
	tmp := t.TempDir()
	reposDir := filepath.Join(tmp, "yum.repos.d")
	_ = os.MkdirAll(reposDir, 0o755)
	osRel := filepath.Join(tmp, "os-release")
	_ = os.WriteFile(osRel, []byte("ID=rocky\nVERSION_ID=\"9.4\"\n"), 0o644)

	origContent := "[baseos]\nname=Rocky\nbaseurl=https://dl.rockylinux.org/pub/rocky/$releasever/BaseOS/$basearch/os/\nenabled=1\n"
	repoPath := filepath.Join(reposDir, "rocky.repo")
	_ = os.WriteFile(repoPath, []byte(origContent), 0o644)

	failEnv := dnfEnv{
		reposDir:      reposDir,
		osReleasePath: osRel,
		hasDnf:        true,
		goos:          "linux",
		goarch:        "amd64",
		runUpdateFn: func(context.Context) (string, int64, error) {
			return "Errors during downloading metadata", 85, fmt.Errorf("exit status 1")
		},
	}

	// Save existing file with rollback on makecache failure
	res, err := saveDnfRepoFileWithEnv(context.Background(), failEnv, repoPath, "[baseos]\nname=Broken\nbaseurl=https://bad.example/rocky/\n", true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected save rollback, got res=%+v err=%v", res, err)
	}
	disk, _ := os.ReadFile(repoPath)
	if string(disk) != origContent {
		t.Fatalf("expected original content restored after save rollback, got:\n%s", string(disk))
	}

	// Save NEW file with rollback removes it on failure
	newRepoPath := filepath.Join(reposDir, "new-custom.repo")
	res, err = saveDnfRepoFileWithEnv(context.Background(), failEnv, newRepoPath, "[custom]\nname=Custom\nbaseurl=https://bad.example/rpm/\n", true, true)
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected new file rollback, got res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(newRepoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected new file removed after rollback")
	}

	// Apply mirror with rollback on makecache failure
	res, err = applyDnfMirrorWithEnv(context.Background(), failEnv, PkgMirrorRequest{
		PresetID:        "tuna",
		Protocol:        "https",
		RunUpdate:       true,
		RollbackOnError: true,
	})
	if err == nil || res["rolled_back"] != true {
		t.Fatalf("expected apply rollback, got res=%+v err=%v", res, err)
	}
	disk2, _ := os.ReadFile(repoPath)
	if string(disk2) != origContent {
		t.Fatalf("expected original content restored after apply rollback, got:\n%s", string(disk2))
	}

	// Successful save + delete
	okEnv := failEnv
	okEnv.runUpdateFn = func(context.Context) (string, int64, error) {
		return "Metadata cache created.", 42, nil
	}
	if _, err := saveDnfRepoFileWithEnv(context.Background(), okEnv, newRepoPath, "[custom]\nname=Custom\nbaseurl=https://example.com/rpm/\n", true, true); err != nil {
		t.Fatalf("save new repo failed: %v", err)
	}
	if _, err := deleteDnfRepoFileWithEnv(context.Background(), okEnv, newRepoPath); err != nil {
		t.Fatalf("delete repo failed: %v", err)
	}
	if _, statErr := os.Stat(newRepoPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be deleted", newRepoPath)
	}
}
