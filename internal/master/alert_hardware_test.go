package master

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestHardwareAlertRulesMigrationPreservesEdits(t *testing.T) {
	dir := t.TempDir()
	old := alertDefaultRules()[:7]
	old[0].Enabled = false
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alerts_rules.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		store, err := newAlertStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if rules := store.ListRules(); len(rules) != 11 || rules[0].Enabled || rules[7].Enabled {
			t.Fatalf("unexpected migrated rules: %+v", rules)
		}
	}
}

func TestHardwareAlertRulesUseFreshMeasurements(t *testing.T) {
	sample := hardwareAlertSample{
		collected: 100,
		disks: []topology.PhysicalDiskDetail{{Device: "/dev/sda", TempC: 61, Attributes: []topology.SMARTAttribute{
			{ID: "197", RawValue: 3},
		}}},
		logsOK: true,
		logs: []protocol.DmesgEntry{
			{Message: "mce: [Hardware Error]: Machine check events logged"},
			{Message: "pcieport: AER: Corrected error received"},
		},
	}
	for _, rule := range []AlertRule{{Type: AlertTypeSMARTBadSector, Threshold: 2}, {Type: AlertTypeDiskTempHigh, Threshold: 60}, {Type: AlertTypeKernelMCE}, {Type: AlertTypeKernelPCIEAER}} {
		if got := checkHardwareAlert(rule, sample, 101); !got.dataOK || !got.breach || got.detail == "" {
			t.Errorf("%s: %+v", rule.Type, got)
		}
		if got := checkHardwareAlert(rule, sample, 281); got.dataOK {
			t.Errorf("%s accepted stale data", rule.Type)
		}
	}
	if matchesHardwareKernelAlert(AlertTypeKernelPCIEAER, "AER: error reporting enabled") {
		t.Fatal("AER setup must not trigger the alert")
	}
}

func TestWeComAcknowledgementAndEmailMessage(t *testing.T) {
	for _, code := range []int{0, 93000} {
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				Type string                   `json:"msgtype"`
				Text struct{ Content string } `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Type != "text" || payload.Text.Content == "" {
				t.Errorf("invalid WeCom payload: %+v (%v)", payload, err)
			}
			_, _ = fmt.Fprintf(w, `{"errcode":%d}`, code)
		}))
		dispatcher := newWebhookDispatcher(nil)
		dispatcher.allowPrivateForTest = true
		status, _, err := dispatcher.TestWebhook(context.Background(), WebhookTarget{Kind: WebhookKindWeCom, URL: endpoint.URL})
		endpoint.Close()
		if status != http.StatusOK || (err != nil) != (code != 0) {
			t.Fatalf("errcode=%d got HTTP %d, %v", code, status, err)
		}
	}
	message := alertEmailMessage("sender@example.com", "ops@example.com", webhookMessage{Title: "硬件告警", Text: "温度过高"})
	if !strings.Contains(message, "To: ops@example.com\r\n") || !strings.Contains(message, "Subject: =?utf-8?q?") ||
		!strings.Contains(message, "quoted-printable\r\n\r\n") || validAlertMailbox("ops@example.com\r\nBcc: other@example.com") {
		t.Fatalf("invalid MIME message or accepted malformed address: %s", message)
	}
}
