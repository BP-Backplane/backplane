package topology

import (
	"encoding/binary"
	"testing"
)

func TestParseNVMeHealthLogAndSmartctlJSON(t *testing.T) {
	// 1. Raw NVMe LID 0x02 512-byte SMART log decoding
	buf := make([]byte, 512)
	buf[0] = 0x00                                     // critical_warning
	binary.LittleEndian.PutUint16(buf[1:3], 273+42)   // 42 C in Kelvin
	buf[3] = 100                                      // available spare
	buf[4] = 10                                       // spare threshold
	buf[5] = 3                                        // percentage used
	binary.LittleEndian.PutUint64(buf[128:136], 1234) // power_on_hours
	binary.LittleEndian.PutUint64(buf[160:168], 2)    // media_errors

	nv, ok := ParseNVMeHealthLog(buf)
	if !ok || nv.TempC != 42 || nv.AvailableSpare != 100 || nv.PowerOnHours != 1234 || nv.MediaErrors != 2 {
		t.Fatalf("unexpected ParseNVMeHealthLog: %+v ok=%v", nv, ok)
	}
	attrs := BuildNVMeSMARTAttributes(nv)
	if len(attrs) < 5 {
		t.Fatalf("expected NVMe SMART attributes, got %d", len(attrs))
	}
	foundMediaErr := false
	for _, a := range attrs {
		if a.ID == "nvme_media_errors" {
			foundMediaErr = true
			if a.Status != "critical" {
				t.Fatalf("expected media_errors > 0 status critical, got %+v", a)
			}
		}
	}
	if !foundMediaErr {
		t.Fatalf("missing nvme_media_errors attribute")
	}

	// 2. smartctl -j for ATA/SATA
	ataRaw := []byte(`{
		"device":{"name":"/dev/sda","protocol":"ATA"},
		"model_name":"TOSHIBA MG04ACA400NY",
		"serial_number":"SN123",
		"firmware_version":"FK5D",
		"rotation_rate":7200,
		"user_capacity":{"bytes":4000787030016},
		"smart_status":{"passed":true},
		"temperature":{"current":35},
		"power_on_time":{"hours":55705},
		"ata_smart_attributes":{"table":[
			{"id":5,"name":"Reallocated_Sector_Ct","value":100,"worst":100,"thresh":10,"when_failed":"","raw":{"value":0,"string":"0"}},
			{"id":197,"name":"Current_Pending_Sector","value":100,"worst":100,"thresh":0,"when_failed":"","raw":{"value":2,"string":"2"}},
			{"id":194,"name":"Temperature_Celsius","value":65,"worst":50,"thresh":0,"when_failed":"","raw":{"value":35,"string":"35 (Min/Max 20/48)"}}
		]}
	}`)
	dATA, ok := ParseSmartctlJSON(ataRaw, "")
	if !ok || dATA.HealthStatus != "PASSED" || dATA.TempC != 35 || dATA.PowerOnHours != 55705 || len(dATA.Attributes) != 3 {
		t.Fatalf("unexpected ATA ParseSmartctlJSON: %+v ok=%v", dATA, ok)
	}
	if dATA.Attributes[1].Status != "critical" || dATA.Attributes[0].Status != "healthy" {
		t.Fatalf("unexpected ATA attribute status classification: %+v", dATA.Attributes)
	}

	// 3. smartctl -x -j for MegaRAID SAS
	sasRaw := []byte(`{
		"device":{"name":"/dev/sda","protocol":"SCSI"},
		"scsi_model_name":"SEAGATE ST600MM0208",
		"serial_number":"W0M032060000E7458SKB",
		"scsi_revision":"N001",
		"rotation_rate":10500,
		"user_capacity":{"bytes":600127266816},
		"smart_status":{"passed":true},
		"temperature":{"current":22,"drive_trip":60},
		"power_on_time":{"hours":73888},
		"scsi_grown_defect_list":0,
		"scsi_start_stop_cycle_counter":{
			"specified_cycle_count_over_device_lifetime":10000,
			"accumulated_start_stop_cycles":99,
			"specified_load_unload_count_over_device_lifetime":300000,
			"accumulated_load_unload_cycles":2906
		},
		"scsi_error_counter_log":{
			"read":{"total_errors_corrected":100,"gigabytes_processed":"49.626","total_uncorrected_errors":0},
			"write":{"total_errors_corrected":0,"gigabytes_processed":"18.338","total_uncorrected_errors":0},
			"verify":{"total_errors_corrected":200,"gigabytes_processed":"600.149","total_uncorrected_errors":0}
		},
		"scsi_sas_port_0":{"phy_0":{"negotiated_logical_link_rate":"phy enabled; 12 Gbps","invalid_dword_count":0,"running_disparity_error_count":0}}
	}`)
	dSAS, ok := ParseSmartctlJSON(sasRaw, "")
	if !ok || dSAS.Protocol != "SAS HDD · 10500 RPM" || dSAS.TempC != 22 || dSAS.PowerOnHours != 73888 || len(dSAS.Attributes) < 10 {
		t.Fatalf("unexpected SAS ParseSmartctlJSON: %+v ok=%v", dSAS, ok)
	}
}
