package agent

import (
	"testing"
)

func TestParseLaunchctlList(t *testing.T) {
	out := `PID	Status	Label
-	15	cn.itouc.backplane.bp-agent
3499	0	com.apple.Terminal
-	-	com.apple.Spotlight
-	1	cn.itouc.backplane.bp-helper
-	-
`
	infos := ParseLaunchctlList(out)
	if len(infos) != 3 {
		t.Fatalf("expected 3 jobs (bare dash line skipped), got %d: %+v", len(infos), infos)
	}
	if infos["cn.itouc.backplane.bp-agent"].PID != "-" || infos["cn.itouc.backplane.bp-agent"].Status != "15" {
		t.Fatalf("unexpected bp-agent entry: %+v", infos["cn.itouc.backplane.bp-agent"])
	}
	if infos["com.apple.Terminal"].PID != "3499" || infos["com.apple.Spotlight"].Status != "-" {
		t.Fatalf("unexpected entries: %+v", infos)
	}
}

func TestMergeLaunchctlStatus(t *testing.T) {
	infos := ParseLaunchctlList("-\t15\tcn.itouc.backplane.bp-agent\n")
	printOut := `cfpreferred = <launchd-connection-endpoint>
	path = /Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist
	state = not running
	last exit code = 15
`
	mergeLaunchctlStatus(infos, printOut)
	info := infos["cn.itouc.backplane.bp-agent"]
	if info.Status != "not running" || info.LastExitStatus != "15" {
		t.Fatalf("unexpected merged status: %+v", info)
	}
}

func TestParseLaunchdPlistJSON(t *testing.T) {
	plistJSON := `{
		"Label" : "cn.itouc.backplane.bp-agent",
		"ProgramArguments" : [ "\/usr/local\/bin\/bp-agent", "--config", "\/etc\/bp-agent.conf" ],
		"Disabled" : false,
		"RunAtLoad" : true,
		"KeepAlive" : { "SuccessfulExit" : false },
		"StandardOutPath" : "\/var\/log\/bp-agent.out.log",
		"StandardErrorPath" : "\/var\/log\/bp-agent.err.log"
	}`
	detail, err := ParseLaunchdPlistJSON(plistJSON)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if detail.Label != "cn.itouc.backplane.bp-agent" || len(detail.ProgramArguments) != 3 ||
		detail.ProgramArguments[0] != "/usr/local/bin/bp-agent" || detail.Disabled || !detail.RunAtLoad ||
		!detail.KeepAlive || detail.StandardOutPath != "/var/log/bp-agent.out.log" ||
		detail.StandardErrorPath != "/var/log/bp-agent.err.log" {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// KeepAlive as plain bool + Program string form.
	detail2, err := ParseLaunchdPlistJSON(`{"Label":"com.x.y","Program":"/usr/bin/y","KeepAlive":true}`)
	if err != nil || detail2.Program != "/usr/bin/y" || !detail2.KeepAlive || detail2.ProgramArguments != nil {
		t.Fatalf("unexpected detail2: %+v err=%v", detail2, err)
	}
	detail3, _ := ParseLaunchdPlistJSON(`{"Label":"com.x.z","KeepAlive":false}`)
	if detail3.KeepAlive {
		t.Fatalf("KeepAlive=false must stay false: %+v", detail3)
	}

	if _, err := ParseLaunchdPlistJSON("not json"); err == nil {
		t.Fatalf("expected error for invalid JSON")
	}
}

func TestRenderLaunchdDisabledJSON(t *testing.T) {
	doc := `{"Label":"com.x.y","RunAtLoad":true,"ProgramArguments":["/bin/y"]}`
	enabled, err := RenderLaunchdDisabledJSON(doc, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rendered, _ := ParseLaunchdPlistJSON(enabled)
	if rendered.Disabled || rendered.Label != "com.x.y" || !rendered.RunAtLoad || len(rendered.ProgramArguments) != 1 {
		t.Fatalf("enable render lost fields: %+v", rendered)
	}
	disabled, err := RenderLaunchdDisabledJSON(doc, true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rendered2, _ := ParseLaunchdPlistJSON(disabled)
	if !rendered2.Disabled || rendered2.Label != "com.x.y" || !rendered2.RunAtLoad {
		t.Fatalf("disable render lost fields: %+v", rendered2)
	}
	if _, err := RenderLaunchdDisabledJSON("garbage", true); err == nil {
		t.Fatalf("expected error for invalid JSON")
	}
}

func TestLaunchdPolicyGuards(t *testing.T) {
	for _, label := range []string{"cn.itouc.backplane.bp-agent", "bp-agent"} {
		if !isCoreBackplaneLabel(label) {
			t.Fatalf("expected %q to be core", label)
		}
		for _, op := range []string{"stop", "disable"} {
			if _, errMsg := checkLaunchdControlPolicy(label, op); errMsg == "" {
				t.Fatalf("expected %s %s blocked", label, op)
			}
		}
		if async, errMsg := checkLaunchdControlPolicy(label, "restart"); !async || errMsg != "" {
			t.Fatalf("expected %s restart async+allowed, got async=%v err=%q", label, async, errMsg)
		}
	}
	if isCoreBackplaneLabel("com.apple.Terminal") {
		t.Fatalf("non-core label flagged as core")
	}

	if !isSystemLibraryPath("/System/Library/LaunchDaemons/com.apple.Spotlight.plist") {
		t.Fatalf("expected SIP path detection")
	}
	if isSystemLibraryPath("/Library/LaunchDaemons/cn.itouc.backplane.bp-agent.plist") {
		t.Fatalf("user daemon plist wrongly flagged as SIP")
	}
	if err := checkLaunchdPlistPathPolicy("/System/Library/LaunchDaemons/x.plist"); err == nil {
		t.Fatalf("expected SIP path write rejection")
	}
	if err := checkLaunchdPlistPathPolicy("/Library/LaunchDaemons/x.plist"); err != nil {
		t.Fatalf("unexpected rejection for user plist: %v", err)
	}
	if err := checkLaunchdPlistPathPolicy("relative/x.plist"); err == nil {
		t.Fatalf("expected relative-path rejection")
	}
	if err := checkLaunchdPlistPathPolicy("/Library/Preferences/com.apple.LaunchServices/com.apple.launchservices.secure.plist"); err == nil {
		t.Fatalf("expected LaunchServices database rejection")
	}
}

func TestParseLaunchdLogShowNDJSON(t *testing.T) {
	out := `{"timestamp":"2026-02-14 10:01:02.123456+0800"," messageType":"Default","processID":1234,"sender":"bp-agent","eventMessage":"connection failed"}
{"timestamp":"2026-02-14 10:01:03.000000+0800"," messageType":"Debug","processID":1235,"sender":"kernel","eventMessage":"debug noise"}
{"timestamp":"2026-02-14T10:01:04+08:00"," messageType":"Default","processID":1234,"sender":"bp-agent","eventMessage":"restarted ok"}
not-json-line
`
	entries := ParseLaunchdLogShowNDJSON(out, "bp-agent", 0)
	if len(entries) != 2 {
		t.Fatalf("expected 2 bp-agent entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Level != "err" || entries[0].PID != "1234" || entries[0].Identifier != "bp-agent" ||
		entries[0].Message != "connection failed" || entries[0].Time != "2026-02-14 10:01:02" {
		t.Fatalf("unexpected entry 0: %+v", entries[0])
	}
	if entries[1].Level != "info" || entries[1].Message != "restarted ok" {
		t.Fatalf("unexpected entry 1: %+v", entries[1])
	}
	all := ParseLaunchdLogShowNDJSON(out, "", 2)
	if len(all) != 2 || all[1].Identifier != "bp-agent" {
		t.Fatalf("limit must keep the last 2 entries: %+v", all)
	}
}
