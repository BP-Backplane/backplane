package topology

import (
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestParseDarwinPhysicalDiskList(t *testing.T) {
	raw := `
/dev/disk0 (internal, physical):
   #:                       TYPE NAME                    SIZE       IDENTIFIER
   0:      GUID_partition_scheme                        *251.0 GB   disk0
   1:             Apple_APFS_ISC Container disk1         524.3 MB   disk0s1
   2:                 Apple_APFS Container disk3         245.1 GB   disk0s2

/dev/disk3 (synthesized):
   #:                       TYPE NAME                    SIZE       IDENTIFIER
   0:      APFS Container Scheme -                      +245.1 GB   disk3

/dev/disk4 (external, physical):
   #:                       TYPE NAME                    SIZE       IDENTIFIER
   0:      GUID_partition_scheme                        *2.0 TB     disk4

/dev/disk5 (disk image):
   #:                       TYPE NAME                    SIZE       IDENTIFIER
   0:      GUID_partition_scheme                        *500.0 MB   disk5
`
	got := ParseDarwinPhysicalDiskList(raw)
	if len(got) != 2 || got[0] != "disk0" || got[1] != "disk4" {
		t.Fatalf("unexpected physical disks: %v", got)
	}
}

func TestParseDarwinSystemProfilerDrives(t *testing.T) {
	rawJSON := []byte(`{
  "SPNVMeDataType": [
    {
      "_name": "Apple Embedded NVMe Controller",
      "_items": [
        {
          "_name": "APPLE SSD AP0256Z",
          "bsd_name": "disk0",
          "detachable_drive": "no",
          "device_model": "APPLE SSD AP0256Z",
          "device_revision": "371.140.",
          "device_serial": "0BA012345678",
          "removable_media": "no",
          "size": "251 GB",
          "size_in_bytes": 251000193024,
          "smart_status": "Verified",
          "spnvme_linkspeed": "8.0 GT/s",
          "spnvme_linkwidth": "x4",
          "volumes": [
            {"bsd_name": "disk3s1", "_name": "Macintosh HD"}
          ]
        }
      ]
    }
  ],
  "SPUSBDataType": [
    {
      "_name": "USB31Bus",
      "_items": [
        {
          "_name": "T7 Shield",
          "manufacturer": "Samsung",
          "bcd_device": "1.00",
          "serial_num": "S6STNS0T12345",
          "Media": [
            {
              "_name": "Samsung PSSD T7 Shield Media",
              "bsd_name": "disk4",
              "size": "2 TB",
              "size_in_bytes": 2000398934016,
              "smart_status": "Not Supported",
              "detachable_drive": "yes"
            }
          ]
        }
      ]
    }
  ]
}`)

	drives := ParseDarwinSystemProfilerDrives(rawJSON)
	if len(drives) != 2 {
		t.Fatalf("expected 2 drives, got %d (%+v)", len(drives), drives)
	}
	nvme := drives["disk0"]
	if nvme.Model != "APPLE SSD AP0256Z" || nvme.Serial != "0BA012345678" || nvme.SMARTStatus != "Verified" {
		t.Fatalf("unexpected nvme drive metadata: %+v", nvme)
	}
	if nvme.LinkSpeed != "8.0 GT/s" || nvme.LinkWidth != "x4" {
		t.Fatalf("missing link metadata: %+v", nvme)
	}
	usb := drives["disk4"]
	if usb.Protocol != "USB" || !usb.Detachable || usb.SizeBytes != 2000398934016 {
		t.Fatalf("unexpected usb drive metadata: %+v", usb)
	}
}

func TestBuildDarwinDiskManagementReport(t *testing.T) {
	sp := ParseDarwinSystemProfilerDrives([]byte(`{
  "SPNVMeDataType": [
    {
      "_name": "Apple Embedded NVMe Controller",
      "_items": [
        {
          "bsd_name": "disk0",
          "device_model": "APPLE SSD AP0512Z",
          "device_revision": "420.60.1",
          "device_serial": "SERIAL001",
          "size_in_bytes": 500277790720,
          "smart_status": "Verified",
          "spnvme_linkspeed": "8.0 GT/s",
          "spnvme_linkwidth": "x4"
        }
      ]
    }
  ]
}`))

	infos := map[string]DarwinDiskutilInfo{
		"disk0": ParseDarwinDiskutilInfo(`
   Device Identifier:        disk0
   Device Node:              /dev/disk0
   Whole:                    Yes
   Part of Whole:            disk0
   Device / Media Name:      APPLE SSD AP0512Z
   Protocol:                 Apple Fabric
   SMART Status:             Verified
   Disk Size:                500.3 GB (500277790720 Bytes) (exactly 977105060 512-Byte-Units)
   Device Location:          Internal
   Solid State:              Yes
   Virtual:                  No
`),
		"disk3s1s1": ParseDarwinDiskutilInfo(`
   Device Identifier:        disk3s1s1
   Device Node:              /dev/disk3s1s1
   Part of Whole:            disk3
   APFS Physical Store:      disk0s2
`),
		"disk3": ParseDarwinDiskutilInfo(`
   Device Identifier:        disk3
   Virtual:                  Yes
   APFS Physical Store:      disk0s2
`),
	}

	mounts := []protocol.StoragePartition{
		{
			Device:     "/dev/disk3s1s1",
			MountPoint: "/",
			FSType:     "apfs",
			TotalBytes: 494384795648,
			UsedBytes:  120000000000,
		},
	}

	t.Run("native_fallback_without_smartctl", func(t *testing.T) {
		report := BuildDarwinDiskManagementReport(1796890000, mounts, []string{"disk0"}, sp, infos, nil, false)
		if report.HasSmartctl {
			t.Fatalf("expected HasSmartctl=false when smartctl is absent")
		}
		if len(report.PhysicalDisks) != 1 {
			t.Fatalf("expected 1 physical disk, got %d", len(report.PhysicalDisks))
		}
		d := report.PhysicalDisks[0]
		if d.Device != "/dev/disk0" || d.HealthStatus != "Healthy" || !d.SmartSupported {
			t.Fatalf("unexpected physical disk summary: %+v", d)
		}
		if d.Protocol != "NVMe SSD" || d.Slot != "内置 #1" {
			t.Fatalf("unexpected protocol/slot: proto=%q slot=%q", d.Protocol, d.Slot)
		}
		if len(d.Attributes) != 1 || d.Attributes[0].ID != "darwin_smart_status" || d.Attributes[0].Status != "healthy" {
			t.Fatalf("expected native fallback smart attribute, got %+v", d.Attributes)
		}
		if len(report.Partitions) != 1 || len(report.Partitions[0].BackingDisks) != 1 || report.Partitions[0].BackingDisks[0] != "disk0" {
			t.Fatalf("expected APFS partition / mapped to backing disk0, got %+v", report.Partitions)
		}
		if report.Partitions[0].MediaType != "NVMe SSD" {
			t.Fatalf("expected NVMe SSD media type, got %q", report.Partitions[0].MediaType)
		}
	})

	t.Run("with_smartctl_nvme_json", func(t *testing.T) {
		smartJSON := []byte(`{
  "device": {"name": "/dev/disk0", "protocol": "NVMe"},
  "model_name": "APPLE SSD AP0512Z",
  "serial_number": "SERIAL001",
  "firmware_version": "420.60.1",
  "user_capacity": {"bytes": 500277790720},
  "smart_status": {"passed": true},
  "nvme_smart_health_information_log": {
    "critical_warning": 0,
    "temperature": 39,
    "available_spare": 100,
    "available_spare_threshold": 99,
    "percentage_used": 2,
    "data_units_read": 1200000,
    "data_units_written": 800000,
    "power_cycles": 45,
    "power_on_hours": 320,
    "unsafe_shutdowns": 3,
    "media_errors": 0,
    "num_err_log_entries": 0
  }
}`)
		report := BuildDarwinDiskManagementReport(1796890000, mounts, []string{"disk0"}, sp, infos, map[string][]byte{"disk0": smartJSON}, true)
		if !report.HasSmartctl {
			t.Fatalf("expected HasSmartctl=true when smartctl is available")
		}
		d := report.PhysicalDisks[0]
		if d.TempC != 39 || d.PowerOnHours != 320 || d.HealthStatus != "PASSED" || d.Source != "smartctl + diskutil" {
			t.Fatalf("unexpected merged smartctl disk: %+v", d)
		}
		if len(report.Partitions) != 1 || report.Partitions[0].TempC != 39 || report.Partitions[0].TempRange != "39°C" {
			t.Fatalf("expected partition temp propagated from physical disk0, got %+v", report.Partitions)
		}
	})
}
