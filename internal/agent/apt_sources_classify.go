package agent

import (
	"fmt"
	"net/url"
	"strings"
)

// This file mirrors the distro-URI classification and DEB822 stanza-rewriting logic
// used by the APT mirror-switch pipeline in apt_sources.go. Everything here is pure
// computation over URLs and parsed stanzas; disk I/O, command execution, and snapshot
// collection stay in apt_sources.go.

type repoClass int

const (
	repoOther repoClass = iota
	repoDebianMain
	repoDebianSecurity
	repoUbuntuMain
	repoUbuntuSecurity
	repoPVENoSub
	repoPVEEnterprise
)

func classifyDistroURI(rawURI string, suites []string, filePath string) repoClass {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return repoOther
	}
	host := strings.ToLower(u.Hostname())
	cleanPath := strings.TrimRight(strings.ToLower(u.Path), "/")

	if host == "enterprise.proxmox.com" {
		return repoPVEEnterprise
	}
	if host == "download.proxmox.com" && strings.HasPrefix(cleanPath, "/debian/pve") {
		return repoPVENoSub
	}
	if strings.Contains(cleanPath, "/proxmox/debian/pve") {
		return repoPVENoSub
	}

	isSecuritySuite := false
	for _, s := range suites {
		sl := strings.ToLower(s)
		if strings.HasSuffix(sl, "-security") || strings.HasSuffix(sl, "/updates") {
			isSecuritySuite = true
			break
		}
	}

	if host == "security.debian.org" || (strings.HasSuffix(host, ".debian.org") && strings.Contains(cleanPath, "debian-security")) {
		return repoDebianSecurity
	}
	if host == "deb.debian.org" || (strings.HasPrefix(host, "ftp.") && strings.HasSuffix(host, ".debian.org")) || host == "archive.debian.org" {
		if strings.Contains(cleanPath, "debian-security") || isSecuritySuite {
			return repoDebianSecurity
		}
		return repoDebianMain
	}

	if host == "security.ubuntu.com" {
		return repoUbuntuSecurity
	}
	if host == "archive.ubuntu.com" || strings.HasSuffix(host, ".archive.ubuntu.com") || host == "ports.ubuntu.com" || host == "old-releases.ubuntu.com" {
		if isSecuritySuite {
			return repoUbuntuSecurity
		}
		return repoUbuntuMain
	}

	isMainOrStdFile := strings.HasSuffix(filePath, "/sources.list") ||
		strings.HasSuffix(filePath, "/ubuntu.sources") ||
		strings.HasSuffix(filePath, "/debian.sources") ||
		knownMirrorHosts[host]

	if isMainOrStdFile {
		switch {
		case strings.HasSuffix(cleanPath, "/debian-security"):
			return repoDebianSecurity
		case strings.HasSuffix(cleanPath, "/debian"):
			if isSecuritySuite {
				return repoDebianSecurity
			}
			return repoDebianMain
		case strings.HasSuffix(cleanPath, "/ubuntu-ports") || strings.HasSuffix(cleanPath, "/ubuntu"):
			if isSecuritySuite {
				return repoUbuntuSecurity
			}
			return repoUbuntuMain
		}
	}

	return repoOther
}

func targetURIForClass(cls repoClass, targets mirrorTargets, origURI string) (string, bool) {
	hadSlash := strings.HasSuffix(strings.TrimSpace(origURI), "/")
	formatOut := func(base string) string {
		if hadSlash && !strings.HasSuffix(base, "/") {
			return base + "/"
		}
		return base
	}
	switch cls {
	case repoDebianMain:
		if targets.debianMain != "" {
			return formatOut(targets.debianMain), true
		}
	case repoDebianSecurity:
		if targets.debianSecurity != "" {
			return formatOut(targets.debianSecurity), true
		}
	case repoUbuntuMain:
		if targets.ubuntuMain != "" {
			return formatOut(targets.ubuntuMain), true
		}
	case repoUbuntuSecurity:
		if targets.ubuntuSecurity != "" {
			return formatOut(targets.ubuntuSecurity), true
		}
	case repoPVENoSub:
		if targets.supportsPVE && targets.pveNoSub != "" {
			return formatOut(targets.pveNoSub), true
		}
	}
	return origURI, false
}

// aptStanzaInfo holds the rewrite-relevant values extracted from a DEB822 stanza's
// parsed fields (multi-value Suites matching is preserved via whitespace splitting).
type aptStanzaInfo struct {
	uris    []string
	suites  []string
	types   []string
	enabled bool
}

// aptClassifyLine maps a stanza's parsed Key: Value fields to the subset the mirror
// rewriter acts on: URIs, Suites, Types, and the Enabled flag. All other keys are
// ignored and therefore never rewritten.
func aptClassifyLine(fields []deb822Field) aptStanzaInfo {
	info := aptStanzaInfo{enabled: true}
	for _, f := range fields {
		switch strings.ToLower(f.Key) {
		case "uris":
			info.uris = strings.Fields(f.Value)
		case "suites":
			info.suites = strings.Fields(f.Value)
		case "types":
			info.types = strings.Fields(f.Value)
		case "enabled":
			low := strings.ToLower(strings.TrimSpace(f.Value))
			if low == "no" || low == "false" || low == "0" {
				info.enabled = false
			}
		}
	}
	return info
}

// aptRewriteURIs maps each stanza URI to its mirror target, keeping the original URI
// when classification fails (repoOther) by falling back to the stanza's overall class
// resolved by the caller. changed reports whether any URI actually differs.
func aptRewriteURIs(uris, suites []string, filePath string, cls repoClass, targets mirrorTargets) (newURIs []string, changed bool) {
	for _, u := range uris {
		c := classifyDistroURI(u, suites, filePath)
		if c == repoOther {
			c = cls
		}
		nu, rep := targetURIForClass(c, targets, u)
		if rep && nu != u {
			changed = true
		}
		newURIs = append(newURIs, nu)
	}
	return newURIs, changed
}

func rewriteDeb822File(content, filePath string, targets mirrorTargets, req AptMirrorRequest) (after string, changed bool, matchedDistro int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	stanzas, gaps := splitDeb822Stanzas(normalized)
	if len(stanzas) == 0 {
		return content, false, 0
	}

	var b strings.Builder
	for i, st := range stanzas {
		if i < len(gaps) && len(gaps[i]) > 0 {
			b.WriteString(strings.Join(gaps[i], "\n"))
			b.WriteByte('\n')
		}

		info := aptClassifyLine(st.Fields)

		if len(info.uris) == 0 {
			b.WriteString(strings.Join(st.Lines, "\n"))
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		cls := repoOther
		for _, u := range info.uris {
			if c := classifyDistroURI(u, info.suites, filePath); c != repoOther {
				cls = c
				break
			}
		}

		if cls == repoOther {
			b.WriteString(strings.Join(st.Lines, "\n"))
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		if cls == repoPVEEnterprise {
			if req.DisableEnterprise && info.enabled {
				stLines := setDeb822Field(st.Lines, "Enabled", "no")
				b.WriteString(strings.Join(stLines, "\n"))
				changed = true
			} else {
				b.WriteString(strings.Join(st.Lines, "\n"))
			}
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		if info.enabled && cls != repoPVENoSub {
			matchedDistro++
		}

		stLines := append([]string(nil), st.Lines...)
		newURIs, uriChanged := aptRewriteURIs(info.uris, info.suites, filePath, cls, targets)
		if uriChanged {
			stLines = setDeb822Field(stLines, "URIs", strings.Join(newURIs, " "))
			changed = true
		}

		// Update Types for deb / deb-src only on active OS distro stanzas (not PVE).
		if info.enabled && cls != repoPVENoSub && len(info.types) > 0 {
			wantTypes := "deb"
			if req.IncludeDebSrc {
				wantTypes = "deb deb-src"
			}
			curTypes := strings.Join(info.types, " ")
			if curTypes != wantTypes {
				stLines = setDeb822Field(stLines, "Types", wantTypes)
				changed = true
			}
		}

		b.WriteString(strings.Join(stLines, "\n"))
		if i < len(stanzas)-1 {
			b.WriteByte('\n')
		}
	}

	if len(stanzas) < len(gaps) && len(gaps[len(stanzas)]) > 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Join(gaps[len(stanzas)], "\n"))
	}

	res := b.String()
	if strings.HasSuffix(normalized, "\n") && !strings.HasSuffix(res, "\n") {
		res += "\n"
	}
	return res, changed, matchedDistro
}

func setDeb822Field(lines []string, key, newVal string) []string {
	var out []string
	replaced := false
	skippingContinuation := false
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if skippingContinuation {
			if strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") {
				continue
			}
			skippingContinuation = false
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
			if k, _, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(strings.TrimSpace(k), key) {
				out = append(out, fmt.Sprintf("%s: %s", strings.TrimSpace(k), newVal))
				replaced = true
				skippingContinuation = true
				continue
			}
		}
		out = append(out, raw)
	}
	if !replaced {
		out = append(out, fmt.Sprintf("%s: %s", key, newVal))
	}
	return out
}
