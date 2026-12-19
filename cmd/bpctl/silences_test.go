package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestSilenceList(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"silences":[{"id":"s1","name":"m","state":"active"}]}`))
	})
	code, out, _ := runBpctl(t, srv, "--json alerts silence list")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/alerts/silences" {
		t.Fatalf("requests = %+v", reqs)
	}
	var doc struct {
		Silences []map[string]any `json:"silences"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Silences) != 1 {
		t.Fatalf("doc=%q err=%v", out, err)
	}
}

func TestSilencePreviewThenCreate(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path, Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/alerts/silences/preview" {
			_, _ = w.Write([]byte(`{"ok":true,"nodes":[{"node_id":"n1"}],"rule_types":["ai_regression"],"events":[],"counts":{"nodes":1,"events":0}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"silence":{"id":"s2"}}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence preview --name m --reason r --groups inference --starts-at 1760000000 --ends-at 1760003600")
	if code != 0 {
		t.Fatalf("preview exit=%d", code)
	}
	code, _, _ = runBpctl(t, srv, "--json alerts silence create --name m --reason r --groups inference --starts-at 1760000000 --ends-at 1760003600")
	if code != 0 {
		t.Fatalf("create exit=%d", code)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v", reqs)
	}
	if reqs[0].Path != "/api/v1/alerts/silences/preview" || reqs[1].Path != "/api/v1/alerts/silences" {
		t.Errorf("paths = %q %q", reqs[0].Path, reqs[1].Path)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[1].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["starts_at_unix"].(float64) != 1760000000 || body["ends_at_unix"].(float64) != 1760003600 {
		t.Errorf("body = %+v", body)
	}
}

func TestSilenceWeeklyExplicitZeroHourPreserved(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"silence":{"id":"s3"}}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence create --name weekly-maint --reason 例行 --groups inference --recur weekly --recur-weekday mon --recur-hour 0 --recur-minute 0 --recur-timezone Asia/Shanghai --starts-at 1760000000 --ends-at 1760003600")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["recur"] != "weekly" || body["recur_weekday"] != "mon" {
		t.Errorf("recur fields = %+v", body)
	}
	// 显式 0 必须原样保留为 0（不得因缺省/真值判断丢失）。
	hour, okHour := body["recur_hour"].(float64)
	minute, okMinute := body["recur_minute"].(float64)
	if !okHour || hour != 0 {
		t.Errorf("recur_hour = %#v (want explicit 0)", body["recur_hour"])
	}
	if !okMinute || minute != 0 {
		t.Errorf("recur_minute = %#v (want explicit 0)", body["recur_minute"])
	}
	if body["recur_timezone"] != "Asia/Shanghai" {
		t.Errorf("recur_timezone = %v", body["recur_timezone"])
	}
}

func TestSilenceWeeklyOmitsMinuteWhenUnset(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence create --name w --reason r --rule-types ai_regression --recur weekly --recur-weekday sun --recur-hour 5 --recur-timezone Local --starts-at 1760000000 --ends-at 1760003600")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if _, has := body["recur_minute"]; has {
		t.Errorf("unset recur_minute must be omitted: %+v", body)
	}
}

func TestSilenceRfc3339TimesConverted(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Body: readBody(t, r)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence create --name m --reason r --node-ids n1 --starts-at 2025-10-09T00:00:00Z --ends-at 2025-10-09T01:00:00Z")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["starts_at_unix"].(float64) != 1759968000 || body["ends_at_unix"].(float64) != 1759971600 {
		t.Errorf("times = %+v", body)
	}
}

// 非法请求必须在客户端拦截（退出 2），服务器零请求。
func TestSilenceInvalidRequestsNeverHitServer(t *testing.T) {
	cases := []struct {
		name string
		args string
	}{
		{"missing name", "--json alerts silence create --reason r --groups g --starts-at 100 --ends-at 200"},
		{"missing reason", "--json alerts silence create --name m --groups g --starts-at 100 --ends-at 200"},
		{"no dimension", "--json alerts silence create --name m --reason r --starts-at 100 --ends-at 200"},
		{"start zero", "--json alerts silence create --name m --reason r --groups g --starts-at 0 --ends-at 200"},
		{"end before start", "--json alerts silence create --name m --reason r --groups g --starts-at 200 --ends-at 100"},
		{"bad weekday", "--json alerts silence create --name m --reason r --groups g --recur weekly --recur-weekday mondays --recur-hour 1 --recur-timezone Local --starts-at 100 --ends-at 200"},
		{"weekly missing hour", "--json alerts silence create --name m --reason r --groups g --recur weekly --recur-weekday mon --recur-timezone Local --starts-at 100 --ends-at 200"},
		{"hour out of range", "--json alerts silence create --name m --reason r --groups g --recur weekly --recur-weekday mon --recur-hour 24 --recur-timezone Local --starts-at 100 --ends-at 200"},
		{"bad timezone", "--json alerts silence create --name m --reason r --groups g --recur weekly --recur-weekday mon --recur-hour 1 --recur-timezone Mars/Olympus --starts-at 100 --ends-at 200"},
		{"bad recur type", "--json alerts silence create --name m --reason r --groups g --recur daily --starts-at 100 --ends-at 200"},
		{"unparseable time", "--json alerts silence create --name m --reason r --groups g --starts-at soon --ends-at later"},
		{"preview missing name", "--json alerts silence preview --reason r --groups g --starts-at 100 --ends-at 200"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				t.Fatalf("server must not be hit for %s", tc.name)
			})
			code, _, errOut := runBpctl(t, srv, tc.args)
			if code != 2 {
				t.Fatalf("exit=%d err=%q", code, errOut)
			}
		})
	}
}

func TestSilenceDelete(t *testing.T) {
	var reqs []recordedReq
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, recordedReq{Method: r.Method, Path: r.URL.Path})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence delete s7")
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if len(reqs) != 1 || reqs[0].Method != http.MethodDelete || reqs[0].Path != "/api/v1/alerts/silences/s7" {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestSilenceDelete404(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence delete nope")
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
}

func TestSilenceMissingSubcommand(t *testing.T) {
	_, srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server must not be hit")
	})
	code, _, _ := runBpctl(t, srv, "--json alerts silence")
	if code != 2 {
		t.Fatalf("exit=%d", code)
	}
}
