package agent

import (
	"fmt"
	"net/url"
	"strings"
)

// This file mirrors the URL classification / subpath-inference logic used by the
// DNF / YUM .repo rewriting pipeline in pkg_dnf.go. Everything here is pure
// computation over URLs and parsed section lines; disk I/O and command execution
// stay in pkg_dnf.go.

type dnfRepoClass int

const (
	dnfRepoOther dnfRepoClass = iota
	dnfRepoRocky
	dnfRepoAlma
	dnfRepoCentOSStream
	dnfRepoCentOS
	dnfRepoCentOSVault
	dnfRepoFedora
	dnfRepoEPEL
	dnfRepoOpenEuler
	dnfRepoAnolis
)

var thirdPartyDnfHosts = map[string]bool{
	"download.docker.com":        true,
	"pkgs.k8s.io":                true,
	"packages.cloud.google.com":  true,
	"packages.microsoft.com":     true,
	"nvidia.github.io":           true,
	"rpm.nodesource.com":         true,
	"copr.fedorainfracloud.org":  true,
	"mirrors.rpmfusion.org":      true,
	"download1.rpmfusion.org":    true,
	"repo.mysql.com":             true,
	"yum.postgresql.org":         true,
	"dl.google.com":              true,
	"pkg.jenkins.io":             true,
	"repos.influxdata.com":       true,
	"artifacts.elastic.co":       true,
	"packages.grafana.com":       true,
	"rpm.releases.hashicorp.com": true,
	"codecs.fedoraproject.org":   true,
	"ciscobinary.openh264.org":   true,
	"download.opensuse.org":      true,
	"packages.gitlab.com":        true,
	"repo.zabbix.com":            true,
	"nginx.org":                  true,
	"mariadb.org":                true,
	"mirrors.mariadb.org":        true,
}

func isThirdPartyDnfHost(host string) bool {
	if thirdPartyDnfHosts[host] {
		return true
	}
	for suffix := range thirdPartyDnfHosts {
		if strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func stripMirrorRootPrefixes(path string) string {
	for _, pfx := range []string{"/pub/", "/mirrors/", "/mirror/"} {
		if len(path) >= len(pfx) && strings.EqualFold(path[:len(pfx)], pfx) {
			return path[len(pfx)-1:] // keep leading '/'
		}
	}
	return path
}

func extractSubpathAfterPrefix(rawPath string, prefixes ...string) (string, bool) {
	p := rawPath
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	candidates := []string{p}
	if stripped := stripMirrorRootPrefixes(p); stripped != p {
		candidates = append(candidates, stripped)
	}
	for _, cand := range candidates {
		low := strings.ToLower(cand)
		for _, pfx := range prefixes {
			if strings.HasPrefix(low, pfx) {
				sub := strings.TrimLeft(cand[len(pfx):], "/")
				return sub, true
			}
		}
	}
	return "", false
}

func classifyDnfURL(rawURL string) (dnfRepoClass, string) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return dnfRepoOther, ""
	}
	sanitized := dnfVarPattern.ReplaceAllString(trimmed, "DNFVAR")
	u, err := url.Parse(sanitized)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return dnfRepoOther, ""
	}
	host := strings.ToLower(u.Hostname())
	if isThirdPartyDnfHost(host) {
		return dnfRepoOther, ""
	}

	// Recover original path & query from rawURL after scheme://host[:port].
	origPath, origQuery := splitRawPathAndQuery(trimmed)
	lowPath := strings.ToLower(origPath)
	lowQuery := strings.ToLower(origQuery)

	//nolint:staticcheck // QF1002: case 含 || 复合条件，tagged switch 需重复分支体，保持可读性
	switch {
	case host == "dl.rockylinux.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/rocky/", "/rocky/", "/$contentdir/"); ok && sub != "" {
			return dnfRepoRocky, sub
		}
		return dnfRepoRocky, strings.TrimLeft(origPath, "/")
	case host == "mirrors.rockylinux.org":
		return dnfRepoRocky, ""

	case host == "repo.almalinux.org" || host == "vault.almalinux.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/almalinux/"); ok && sub != "" {
			return dnfRepoAlma, sub
		}
		return dnfRepoAlma, strings.TrimLeft(origPath, "/")
	case host == "mirrors.almalinux.org":
		return dnfRepoAlma, ""

	case host == "mirror.stream.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-stream/"); ok && sub != "" {
			return dnfRepoCentOSStream, sub
		}
		return dnfRepoCentOSStream, strings.TrimLeft(origPath, "/")

	case host == "mirror.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos/"); ok && sub != "" {
			return dnfRepoCentOS, sub
		}
		return dnfRepoCentOS, strings.TrimLeft(origPath, "/")

	case host == "vault.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-vault/", "/centos/"); ok && sub != "" {
			return dnfRepoCentOSVault, sub
		}
		return dnfRepoCentOSVault, strings.TrimLeft(origPath, "/")

	case host == "mirrorlist.centos.org":
		return dnfRepoCentOS, ""

	case host == "mirrors.centos.org":
		if strings.Contains(lowQuery, "stream") || strings.Contains(lowPath, "centos-stream") {
			return dnfRepoCentOSStream, ""
		}
		return dnfRepoCentOS, ""

	case host == "download.fedoraproject.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/epel/", "/epel/"); ok {
			return dnfRepoEPEL, sub
		}
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/fedora/linux/", "/pub/fedora/", "/fedora/linux/", "/fedora/"); ok {
			return dnfRepoFedora, sub
		}
		return dnfRepoOther, ""

	case host == "mirrors.fedoraproject.org":
		if strings.Contains(lowQuery, "repo=epel") || strings.Contains(lowPath, "epel") {
			return dnfRepoEPEL, ""
		}
		return dnfRepoFedora, ""

	case host == "repo.openeuler.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/openeuler/"); ok && sub != "" {
			return dnfRepoOpenEuler, sub
		}
		return dnfRepoOpenEuler, strings.TrimLeft(origPath, "/")

	case host == "mirrors.openanolis.cn":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/anolis/"); ok && sub != "" {
			return dnfRepoAnolis, sub
		}
		return dnfRepoAnolis, strings.TrimLeft(origPath, "/")
	}

	// Match mirror-hosted or custom-hosted distro paths (only at top-level or under /pub/, /mirrors/, /mirror/).
	if sub, ok := extractSubpathAfterPrefix(origPath, "/rocky/"); ok {
		return dnfRepoRocky, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/almalinux/"); ok {
		return dnfRepoAlma, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-stream/"); ok {
		return dnfRepoCentOSStream, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-vault/"); ok {
		return dnfRepoCentOSVault, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos/"); ok {
		return dnfRepoCentOS, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/epel/"); ok {
		return dnfRepoEPEL, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/fedora/linux/", "/fedora/"); ok {
		return dnfRepoFedora, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/openeuler/"); ok {
		return dnfRepoOpenEuler, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/anolis/"); ok {
		return dnfRepoAnolis, sub
	}

	return dnfRepoOther, ""
}

func splitRawPathAndQuery(rawURL string) (string, string) {
	idx := strings.Index(rawURL, "://")
	if idx < 0 {
		return rawURL, ""
	}
	rest := rawURL[idx+3:]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			return "/", rest[q+1:]
		}
		return "/", ""
	}
	pq := rest[slash:]
	if q := strings.IndexByte(pq, '?'); q >= 0 {
		return pq[:q], pq[q+1:]
	}
	return pq, ""
}

func targetDnfURL(cls dnfRepoClass, subpath, mirrorRoot string, isOfficial bool, proto string) (string, bool) {
	sub := strings.TrimLeft(subpath, "/")
	if sub == "" {
		return "", false
	}
	if isOfficial {
		switch cls {
		case dnfRepoRocky:
			return fmt.Sprintf("%s://dl.rockylinux.org/pub/rocky/%s", proto, sub), true
		case dnfRepoAlma:
			return fmt.Sprintf("%s://repo.almalinux.org/almalinux/%s", proto, sub), true
		case dnfRepoCentOSStream:
			return fmt.Sprintf("%s://mirror.stream.centos.org/%s", proto, sub), true
		case dnfRepoCentOS:
			return fmt.Sprintf("%s://mirror.centos.org/centos/%s", proto, sub), true
		case dnfRepoCentOSVault:
			return fmt.Sprintf("%s://vault.centos.org/%s", proto, sub), true
		case dnfRepoFedora:
			return fmt.Sprintf("%s://download.fedoraproject.org/pub/fedora/linux/%s", proto, sub), true
		case dnfRepoEPEL:
			return fmt.Sprintf("%s://download.fedoraproject.org/pub/epel/%s", proto, sub), true
		case dnfRepoOpenEuler:
			return fmt.Sprintf("%s://repo.openeuler.org/%s", proto, sub), true
		case dnfRepoAnolis:
			return fmt.Sprintf("%s://mirrors.openanolis.cn/anolis/%s", proto, sub), true
		}
		return "", false
	}

	switch cls {
	case dnfRepoRocky:
		return mirrorRoot + "/rocky/" + sub, true
	case dnfRepoAlma:
		return mirrorRoot + "/almalinux/" + sub, true
	case dnfRepoCentOSStream:
		return mirrorRoot + "/centos-stream/" + sub, true
	case dnfRepoCentOS:
		return mirrorRoot + "/centos/" + sub, true
	case dnfRepoCentOSVault:
		return mirrorRoot + "/centos-vault/" + sub, true
	case dnfRepoFedora:
		return mirrorRoot + "/fedora/" + sub, true
	case dnfRepoEPEL:
		return mirrorRoot + "/epel/" + sub, true
	case dnfRepoOpenEuler:
		return mirrorRoot + "/openeuler/" + sub, true
	case dnfRepoAnolis:
		return mirrorRoot + "/anolis/" + sub, true
	}
	return "", false
}

func inferSubpathFromMirrorlist(cls dnfRepoClass, rawURL, sectionName string) string {
	_, q := splitRawPathAndQuery(rawURL)
	p, _ := splitRawPathAndQuery(rawURL)
	params, _ := url.ParseQuery(dnfVarPattern.ReplaceAllString(q, "DNFVAR"))
	repoParam := ""
	if origRepo := extractRawQueryParam(q, "repo"); origRepo != "" {
		repoParam = origRepo
	} else {
		repoParam = params.Get("repo")
	}
	lowRepo := strings.ToLower(repoParam)
	lowSec := strings.ToLower(sectionName)
	return dnfMirrorSubpath(cls, lowRepo, lowSec, p)
}

// dnfMirrorSubpath maps normalized repo/section hints (plus the raw URL path, used by
// the AlmaLinux last-segment fallback) to a $-variable subpath for the given distro
// class. Branch precedence within each case is load-bearing: probe order determines
// which subpath wins when several hints match, and must be preserved exactly.
func dnfMirrorSubpath(cls dnfRepoClass, lowRepo, lowSec, origPath string) string {
	switch cls {
	case dnfRepoRocky:
		comp := rockyComponentFromName(lowRepo)
		if comp == "" {
			comp = rockyComponentFromName(lowSec)
		}
		if comp == "" {
			return ""
		}
		if strings.Contains(lowRepo, "-source") || strings.Contains(lowSec, "-source") {
			return fmt.Sprintf("$releasever/%s/source/tree/", comp)
		}
		if strings.Contains(lowRepo, "-debug") || strings.Contains(lowSec, "-debug") {
			return fmt.Sprintf("$releasever/%s/$basearch/debug/tree/", comp)
		}
		return fmt.Sprintf("$releasever/%s/$basearch/os/", comp)

	case dnfRepoAlma:
		lastSeg := ""
		if parts := strings.Split(strings.TrimRight(origPath, "/"), "/"); len(parts) > 0 {
			lastSeg = strings.ToLower(parts[len(parts)-1])
		}
		comp := rockyComponentFromName(lastSeg)
		if comp == "" {
			comp = rockyComponentFromName(lowSec)
		}
		if comp == "" {
			return ""
		}
		if strings.Contains(lastSeg, "-source") || strings.Contains(lowSec, "-source") {
			return fmt.Sprintf("$releasever/%s/Source/Packages/", comp)
		}
		if strings.Contains(lastSeg, "-debuginfo") || strings.Contains(lowSec, "-debuginfo") {
			return fmt.Sprintf("$releasever/%s/debug/$basearch/", comp)
		}
		return fmt.Sprintf("$releasever/%s/$basearch/os/", comp)

	case dnfRepoCentOSStream:
		switch {
		case strings.Contains(lowRepo, "extras") || strings.Contains(lowSec, "extras"):
			return "SIGs/$stream/extras/$basearch/extras-common/"
		case strings.Contains(lowRepo, "baseos") || lowSec == "baseos":
			return "$stream/BaseOS/$basearch/os/"
		case strings.Contains(lowRepo, "appstream") || lowSec == "appstream":
			return "$stream/AppStream/$basearch/os/"
		case strings.Contains(lowRepo, "crb") || lowSec == "crb":
			return "$stream/CRB/$basearch/os/"
		case strings.Contains(lowRepo, "highavailability") || lowSec == "highavailability":
			return "$stream/HighAvailability/$basearch/os/"
		case strings.Contains(lowRepo, "resilientstorage") || lowSec == "resilientstorage":
			return "$stream/ResilientStorage/$basearch/os/"
		case strings.Contains(lowRepo, "nfv") || lowSec == "nfv":
			return "$stream/NFV/$basearch/os/"
		case strings.Contains(lowRepo, "rt") || lowSec == "rt":
			return "$stream/RT/$basearch/os/"
		}
		return ""

	case dnfRepoCentOS:
		switch {
		case lowRepo == "os" || lowSec == "base":
			return "$releasever/os/$basearch/"
		case lowRepo == "updates" || lowSec == "updates":
			return "$releasever/updates/$basearch/"
		case lowRepo == "extras" || lowSec == "extras":
			return "$releasever/extras/$basearch/"
		case lowRepo == "centosplus" || lowSec == "centosplus":
			return "$releasever/centosplus/$basearch/"
		case lowRepo == "baseos" || lowSec == "baseos":
			return "$releasever/BaseOS/$basearch/os/"
		case lowRepo == "appstream" || lowSec == "appstream":
			return "$releasever/AppStream/$basearch/os/"
		case lowRepo == "powertools" || lowSec == "powertools":
			return "$releasever/PowerTools/$basearch/os/"
		case lowRepo == "crb" || lowSec == "crb":
			return "$releasever/CRB/$basearch/os/"
		}
		return ""

	case dnfRepoEPEL:
		switch {
		case lowRepo == "epel-7" || strings.Contains(lowSec, "epel-7"):
			return "7/$basearch/"
		case strings.Contains(lowRepo, "epel-next-testing") || strings.Contains(lowSec, "epel-next-testing"):
			return "next/testing/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "epel-next") || strings.Contains(lowSec, "epel-next"):
			return "next/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "epel-testing") || strings.Contains(lowSec, "epel-testing"):
			return "testing/$releasever/Everything/$basearch/"
		default:
			return "$releasever/Everything/$basearch/"
		}

	case dnfRepoFedora:
		switch {
		case strings.Contains(lowRepo, "rawhide") || strings.Contains(lowSec, "rawhide"):
			return "development/rawhide/Everything/$basearch/os/"
		case strings.Contains(lowRepo, "updates-testing-modular"):
			return "updates/testing/$releasever/Modular/$basearch/"
		case strings.Contains(lowRepo, "updates-released-modular"):
			return "updates/$releasever/Modular/$basearch/"
		case strings.Contains(lowRepo, "fedora-modular"):
			return "releases/$releasever/Modular/$basearch/os/"
		case strings.Contains(lowRepo, "updates-testing") || strings.Contains(lowSec, "updates-testing"):
			return "updates/testing/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "updates-released") || lowSec == "updates":
			return "updates/$releasever/Everything/$basearch/"
		default:
			return "releases/$releasever/Everything/$basearch/os/"
		}
	}
	return ""
}

func extractRawQueryParam(rawQuery, key string) string {
	for _, part := range strings.Split(rawQuery, "&") {
		k, v, ok := strings.Cut(part, "=")
		if ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func rockyComponentFromName(name string) string {
	candidates := []struct {
		substr string
		comp   string
	}{
		{"highavailability", "HighAvailability"},
		{"resilientstorage", "ResilientStorage"},
		{"powertools", "PowerTools"},
		{"appstream", "AppStream"},
		{"baseos", "BaseOS"},
		{"extras", "extras"},
		{"saphana", "SAPHANA"},
		{"devel", "devel"},
		{"plus", "plus"},
		{"crb", "CRB"},
		{"nfv", "NFV"},
		{"sap", "SAP"},
		{"rt", "RT"},
	}
	for _, c := range candidates {
		if strings.Contains(name, c.substr) {
			return c.comp
		}
	}
	return ""
}

// classifyDnfDirective maps a parsed .repo line to its rewrite-relevant directive kind
// ("baseurl", "mirror", or "") plus its list-split URL values. A directive counts as
// commented when the whole line is commented out, and as active when it carries a live
// (uncommented) value; both flags are false for lines with no rewrite-relevant value.
func classifyDnfDirective(it dnfSecLine) (kind string, commented, active bool, urls []string) {
	switch it.key {
	case "baseurl":
		kind = "baseurl"
	case "mirrorlist", "metalink":
		kind = "mirror"
	default:
		return "", false, false, nil
	}
	urls = splitDnfListValues(it.val)
	if it.commented {
		commented = true
	} else if it.hasActive {
		active = true
	}
	return kind, commented, active, urls
}

// dnfSectionRewritePlan captures everything rewriteDnfSection needs to decide how (or
// whether) to emit a rewritten [repo] section: the directive URL buckets, the resolved
// distro class/subpath, and the pre-built target baseurl.
type dnfSectionRewritePlan struct {
	activeBaseurls        []string
	commentedBaseurls     []string
	activeMirrorURLs      []string
	commentedMirrorURLs   []string
	cls                   dnfRepoClass
	subpath               string
	hasAnyMirrorDirective bool
	hasBaseurlLine        bool
	newBaseURL            string
	canBuildBaseURL       bool
	skip                  bool
}

// planDnfSectionRewrite classifies a section's directives and computes the rewrite
// target. Invariants preserved from the original inline logic:
//   - only baseurl/mirrorlist/metalink directives participate; enabled/gpgcheck/name
//     and all other keys are never collected and therefore never rewritten;
//   - distro class falls back through active baseurls, commented baseurls, active
//     mirror URLs, then commented mirror URLs, first non-other class wins;
//   - the download.example placeholder only contributes a subpath for Fedora/EPEL;
//   - a section is skipped (left byte-identical) when no distro class matches, or when
//     switching to a non-official mirror for which no target baseurl can be built.
func planDnfSectionRewrite(sec dnfSection, items []dnfSecLine, mirrorRoot string, isOfficial bool, proto string) dnfSectionRewritePlan {
	var plan dnfSectionRewritePlan

	for _, it := range items {
		kind, commented, active, urls := classifyDnfDirective(it)
		switch kind {
		case "baseurl":
			if commented {
				plan.commentedBaseurls = append(plan.commentedBaseurls, urls...)
			} else if active {
				plan.activeBaseurls = append(plan.activeBaseurls, urls...)
			}
		case "mirror":
			if commented {
				plan.commentedMirrorURLs = append(plan.commentedMirrorURLs, urls...)
			} else if active {
				plan.activeMirrorURLs = append(plan.activeMirrorURLs, urls...)
			}
		}
	}

	// Determine distro class & subpath from active or commented URLs.
	for _, list := range [][]string{plan.activeBaseurls, plan.commentedBaseurls, plan.activeMirrorURLs, plan.commentedMirrorURLs} {
		for _, u := range list {
			c, sub := classifyDnfURL(u)
			if c != dnfRepoOther {
				if plan.cls == dnfRepoOther {
					plan.cls = c
				}
				if plan.subpath == "" && sub != "" && !strings.Contains(strings.ToLower(u), "download.example") {
					plan.subpath = sub
				} else if plan.subpath == "" && sub != "" {
					plan.subpath = sub
				}
			}
		}
	}
	// Handle Fedora/EPEL download.example placeholder when paired with mirrors.fedoraproject.org.
	if plan.cls == dnfRepoFedora || plan.cls == dnfRepoEPEL {
		for _, list := range [][]string{plan.activeBaseurls, plan.commentedBaseurls} {
			for _, u := range list {
				if strings.Contains(strings.ToLower(u), "download.example") {
					origPath, _ := splitRawPathAndQuery(u)
					if plan.cls == dnfRepoEPEL {
						if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/epel/", "/epel/"); ok && sub != "" {
							plan.subpath = sub
						}
					} else {
						if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/fedora/linux/", "/pub/fedora/", "/fedora/linux/", "/fedora/"); ok && sub != "" {
							plan.subpath = sub
						}
					}
				}
			}
		}
	}

	plan.hasBaseurlLine = len(plan.activeBaseurls) > 0 || len(plan.commentedBaseurls) > 0

	if plan.cls == dnfRepoOther {
		plan.skip = true
		return plan
	}

	if plan.subpath == "" {
		for _, list := range [][]string{plan.activeMirrorURLs, plan.commentedMirrorURLs} {
			for _, u := range list {
				if inf := inferSubpathFromMirrorlist(plan.cls, u, sec.Name); inf != "" {
					plan.subpath = inf
					break
				}
			}
			if plan.subpath != "" {
				break
			}
		}
	}

	plan.hasAnyMirrorDirective = len(plan.activeMirrorURLs) > 0 || len(plan.commentedMirrorURLs) > 0
	plan.newBaseURL, plan.canBuildBaseURL = targetDnfURL(plan.cls, plan.subpath, mirrorRoot, isOfficial, proto)

	if !isOfficial && !plan.canBuildBaseURL {
		// Cannot determine target baseurl for this section; leave untouched.
		plan.skip = true
	}
	return plan
}
