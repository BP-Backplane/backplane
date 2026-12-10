package topology

import (
	"encoding/binary"
	"testing"
)

func TestClassifyStatusHelpers(t *testing.T) {
	for _, tc := range []struct {
		raw      int64
		critAt   int64
		normFail bool
		want     string
	}{
		{0, 10, false, "healthy"},
		{5, 10, false, "warn"},
		{10, 10, false, "critical"},
		{100, 10, false, "critical"},
		{0, 10, true, "critical"},
	} {
		if got := classifyZeroCounter(tc.raw, tc.critAt, tc.normFail); got != tc.want {
			t.Fatalf("classifyZeroCounter(%d,%d,%v) = %q, want %q", tc.raw, tc.critAt, tc.normFail, got, tc.want)
		}
	}

	for _, tc := range []struct {
		temp, warn, crit int
		want             string
	}{
		{0, 55, 65, "info"},
		{-5, 55, 65, "info"},
		{54, 55, 65, "healthy"},
		{55, 55, 65, "warn"},
		{64, 55, 65, "warn"},
		{65, 55, 65, "critical"},
		{99, 55, 65, "critical"},
	} {
		if got := classifyTempStatus(tc.temp, tc.warn, tc.crit); got != tc.want {
			t.Fatalf("classifyTempStatus(%d) = %q, want %q", tc.temp, got, tc.want)
		}
	}

	if boolText(true, "a", "b") != "a" || boolText(false, "a", "b") != "b" {
		t.Fatalf("unexpected boolText result")
	}
	if v := intPtr(42); v == nil || *v != 42 {
		t.Fatalf("unexpected intPtr result")
	}
}

func TestTranslateATASMARTAttribute(t *testing.T) {
	cases := []struct {
		id        int
		name      string
		val       int
		worst     int
		thresh    int
		whenFail  string
		raw       int64
		rawStr    string
		isSSD     bool
		wantKeep  bool
		wantLabel string
		wantStat  string
	}{
		{id: 3, name: "Spin_Up_Time", val: 90, raw: 1250, wantKeep: true, wantLabel: "主轴起转耗时", wantStat: "info"},
		{id: 4, name: "Start_Stop_Count", val: 100, raw: 512, wantKeep: true, wantLabel: "主轴启停次数", wantStat: "info"},
		{id: 5, name: "Reallocated_Sector_Ct", val: 100, raw: 0, wantKeep: true, wantLabel: "重映射扇区数", wantStat: "healthy"},
		{id: 5, name: "Reallocated_Sector_Ct", val: 100, raw: 20, wantKeep: true, wantLabel: "重映射扇区数", wantStat: "critical"},
		{id: 5, name: "Reallocated_Sector_Ct", val: 100, raw: 1, wantKeep: true, wantLabel: "重映射扇区数", wantStat: "warn"},
		{id: 9, name: "Power_On_Hours", val: 99, raw: 86400, wantKeep: true, wantLabel: "累计通电时间", wantStat: "info"},
		{id: 10, name: "Spin_Retry_Count", val: 100, raw: 4, wantKeep: true, wantLabel: "主轴起转重试次数", wantStat: "critical"},
		{id: 12, name: "Power_Cycle_Count", val: 100, raw: 90, wantKeep: true, wantLabel: "通电周期计数", wantStat: "info"},
		{id: 193, name: "Load_Cycle_Count", val: 100, raw: 900, wantKeep: true, wantLabel: "磁头加载/卸载次数", wantStat: "info"},
		{id: 187, name: "Reported_Uncorrect", val: 100, raw: 0, whenFail: "OLD-DOWNGRADED", wantKeep: true, wantLabel: "不可纠正硬件错误", wantStat: "critical"},
		{id: 188, name: "Command_Timeout", val: 100, raw: 11, wantKeep: true, wantLabel: "命令执行超时次数", wantStat: "critical"},
		{id: 194, name: "Temperature_Celsius", val: 60, raw: 35, rawStr: "35 (Min/Max 20/48)", wantKeep: true, wantLabel: "盘体工作温度", wantStat: "healthy"},
		{id: 194, name: "Temperature_Celsius", val: 60, raw: 58, rawStr: "58 (Min/Max 20/48)", wantKeep: true, wantLabel: "盘体工作温度", wantStat: "warn"},
		{id: 194, name: "Temperature_Celsius", val: 60, raw: 70, rawStr: "70 (Min/Max 20/48)", isSSD: true, wantKeep: true, wantLabel: "盘体工作温度", wantStat: "warn"},
		{id: 194, name: "Temperature_Celsius", val: 60, raw: 80, rawStr: "80 (Min/Max 20/48)", isSSD: true, wantKeep: true, wantLabel: "盘体工作温度", wantStat: "critical"},
		{id: 190, name: "Airflow_Temperature", val: 60, raw: 30, wantKeep: true, wantLabel: "进风口温度", wantStat: "healthy"},
		{id: 196, name: "Reallocated_Event_Count", val: 100, raw: 3, wantKeep: true, wantLabel: "扇区重映射事件次数", wantStat: "warn"},
		{id: 197, name: "Current_Pending_Sector", val: 100, raw: 1, wantKeep: true, wantLabel: "当前待重映射扇区", wantStat: "critical"},
		{id: 198, name: "Offline_Uncorrectable", val: 100, raw: 2, wantKeep: true, wantLabel: "脱机不可纠正扇区", wantStat: "critical"},
		{id: 199, name: "UDMA_CRC_Error_Count", val: 100, raw: 0, wantKeep: true, wantLabel: "SATA/UDMA CRC 校验错误", wantStat: "healthy"},
		{id: 177, name: "Wear_Leveling_Count", val: 90, raw: 10, wantKeep: true, wantLabel: "SSD 磨损均衡计数", wantStat: "healthy"},
		{id: 177, name: "Wear_Leveling_Count", val: 5, raw: 10, wantKeep: true, wantLabel: "SSD 磨损均衡计数", wantStat: "critical"},
		{id: 231, name: "SSD_Life_Left", val: 15, raw: 10, wantKeep: true, wantLabel: "SSD 剩余耐久度", wantStat: "warn"},
		{id: 233, name: "Media_Wearout_Indicator", val: 100, raw: 10, wantKeep: true, wantLabel: "SSD 剩余耐久度", wantStat: "healthy"},
		{id: 22, name: "Unknown_Attr", val: 100, raw: 1, wantKeep: false},
		{id: 0, name: "", val: 0, wantKeep: false},
	}
	for _, tc := range cases {
		attr, keep := translateATASMARTAttribute(tc.id, tc.name, tc.val, tc.worst, tc.thresh, tc.whenFail, tc.raw, tc.rawStr, tc.isSSD)
		if keep != tc.wantKeep {
			t.Fatalf("id %d: keep = %v, want %v", tc.id, keep, tc.wantKeep)
		}
		if !keep {
			continue
		}
		if attr.Label != tc.wantLabel {
			t.Fatalf("id %d: label = %q, want %q", tc.id, attr.Label, tc.wantLabel)
		}
		if attr.Status != tc.wantStat {
			t.Fatalf("id %d (%s): status = %q, want %q", tc.id, tc.name, attr.Status, tc.wantStat)
		}
	}
}

func TestParseSmartctlJSONNVMeAndSCSIWarnPaths(t *testing.T) {
	nvmeRaw := []byte(`{
		"device":{"name":"/dev/nvme0","protocol":"NVMe"},
		"model_name":"Samsung SSD 970 EVO Plus 1TB",
		"serial_number":"S4ENM90T123456",
		"nvme_smart_health_information_log":{
			"critical_warning":4,
			"temperature":85,
			"available_spare":10,
			"available_spare_threshold":10,
			"percentage_used":100,
			"data_units_read":1000,
			"data_units_written":2000,
			"power_on_hours":12345,
			"media_errors":17
		}
	}`)
	d, ok := ParseSmartctlJSON(nvmeRaw, "")
	if !ok {
		t.Fatalf("expected NVMe parse to succeed")
	}
	if d.Protocol != "NVMe SSD" || d.HealthStatus != "Unknown" || d.TempC != 85 || d.PowerOnHours != 12345 {
		t.Fatalf("unexpected NVMe disk detail: %+v", d)
	}
	statuses := map[string]string{}
	for _, a := range d.Attributes {
		statuses[a.ID] = a.Status
	}
	if statuses["nvme_critical_warning"] != "critical" || statuses["nvme_temperature"] != "critical" ||
		statuses["nvme_spare"] != "critical" || statuses["nvme_used"] != "critical" || statuses["nvme_media_errors"] != "critical" {
		t.Fatalf("unexpected NVMe attribute statuses: %+v", statuses)
	}

	// SCSI: grown defects critical, uncorrected errors critical, SAS PHY warn, warn-level cycles.
	scsiRaw := []byte(`{
		"device":{"name":"/dev/sdb","protocol":"SCSI"},
		"scsi_model_name":"HUS726T4TAL",
		"rotation_rate":1,
		"smart_status":{"passed":false},
		"temperature":{"current":70,"drive_trip":60},
		"power_on_time":{"hours":100},
		"scsi_grown_defect_list":100,
		"scsi_error_counter_log":{"read":{"total_uncorrected_errors":3,"errors_corrected_by_rereads_rewrites":60,"errors_corrected_by_eccdelayed":80}},
		"scsi_sas_port_0":{"phy_0":{"negotiated_logical_link_rate":"phy enabled; 12 Gbps","invalid_dword_count":900,"running_disparity_error_count":200}},
		"scsi_start_stop_cycle_counter":{"specified_cycle_count_over_device_lifetime":10000,"accumulated_start_stop_cycles":8500,"specified_load_unload_count_over_device_lifetime":0,"accumulated_load_unload_cycles":0}
	}`)
	d2, ok := ParseSmartctlJSON(scsiRaw, "SAS")
	if !ok || d2.HealthStatus != "FAILED" {
		t.Fatalf("unexpected SCSI parse: %+v ok=%v", d2, ok)
	}
	if d2.Protocol != "SAS SSD" {
		t.Fatalf("expected SAS SSD protocol, got %q", d2.Protocol)
	}
	st2 := map[string]string{}
	for _, a := range d2.Attributes {
		st2[a.ID] = a.Status
	}
	for _, id := range []string{"scsi_grown_defects", "scsi_uncorr_read", "scsi_temp"} {
		if st2[id] != "critical" {
			t.Fatalf("expected %s critical, got %q", id, st2[id])
		}
	}
	if st2["scsi_rereads_rewrites"] != "warn" || st2["scsi_sas_phy"] != "warn" || st2["scsi_cycles"] != "warn" {
		t.Fatalf("unexpected warn statuses: %+v", st2)
	}

	// Empty / irrelevant JSON should report !ok.
	if _, ok := ParseSmartctlJSON([]byte(`{}`), ""); ok {
		t.Fatalf("expected !ok for empty smartctl json")
	}
	if _, ok := ParseSmartctlJSON([]byte(`{invalid`), ""); ok {
		t.Fatalf("expected !ok for invalid json")
	}
}

func TestParseNVMeHealthLogEdgeCases(t *testing.T) {
	if _, ok := ParseNVMeHealthLog(make([]byte, 100)); ok {
		t.Fatalf("expected !ok for short buffer")
	}
	buf := make([]byte, 512)
	binary.LittleEndian.PutUint16(buf[1:3], 100) // Kelvin out of plausible range
	nv, ok := ParseNVMeHealthLog(buf)
	if !ok || nv.TempC != 0 {
		t.Fatalf("expected zero temp for implausible Kelvin, got %+v ok=%v", nv, ok)
	}
}
