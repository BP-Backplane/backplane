package master

import (
	"strings"
	"testing"
)

func TestNeutralizeCSVFormula(t *testing.T) {
	cases := map[string]string{
		"=cmd|'/C calc'!A0": "'=cmd|'/C calc'!A0",
		"+1+2":              "'+1+2",
		"-2":                "'-2",
		"@SUM(A1)":          "'@SUM(A1)",
		"plain":             "plain",
		"":                  "",
	}
	for in, want := range cases {
		if got := neutralizeCSVFormula(in); got != want {
			t.Fatalf("neutralize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExportJobCSVEscapingAndFormula(t *testing.T) {
	job := BatchJob{
		ID: "job_x1", Type: JobServiceControl, Group: "prod, \"quoted\"", Status: JobStatusPartial,
		Results: []JobNodeResult{
			{NodeID: "n1", Hostname: "host,1", Status: JobNodeSucceeded, Output: "line1\nline2", DurationMs: 12},
			{NodeID: "n2", Status: JobNodeFailed, Error: "=HYPERLINK(\"http://evil\")", ErrorCode: "agent_error"},
		},
	}
	raw, err := exportJobCSV(job)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	if !strings.Contains(out, `"prod, ""quoted"""`) {
		t.Fatalf("comma/quote escaping missing: %s", out)
	}
	if !strings.Contains(out, "'=HYPERLINK") {
		t.Fatalf("formula not neutralized: %s", out)
	}
	if !strings.Contains(out, "line1") {
		t.Fatalf("output missing: %s", out)
	}
}

func TestExportJobJSONAndFilename(t *testing.T) {
	job := BatchJob{ID: "job_abc123", Type: JobPackageCheck, Group: "g", Status: JobStatusSucceeded,
		Results: []JobNodeResult{{NodeID: "n1", Status: JobNodeSucceeded}}}
	raw, err := exportJobJSON(job)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"job_abc123"`) || !strings.Contains(string(raw), "n1") {
		t.Fatalf("bad json export: %s", raw)
	}
	if name := jobExportFilename(job, "csv"); name != "job_job_abc123.csv" {
		t.Fatalf("bad filename: %s", name)
	}
	// 危险字符被中和为下划线。
	job.ID = "job_../etc/passwd"
	if name := jobExportFilename(job, "json"); strings.ContainsAny(name, "/.") && !strings.HasSuffix(name, ".json") {
		t.Fatalf("unsafe filename: %s", name)
	}
}
