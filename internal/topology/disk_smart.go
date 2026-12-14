package topology

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// DiskPartitionDetail describes a mounted partition along with its resolved physical disk/RAID backing and temperature.
type DiskPartitionDetail struct {
	Device         string   `json:"device"`
	MountPoint     string   `json:"mount_point"`
	FSType         string   `json:"fs_type"`
	TotalBytes     uint64   `json:"total_bytes"`
	UsedBytes      uint64   `json:"used_bytes"`
	UsedPct        float64  `json:"used_pct"`
	BackingDisks   []string `json:"backing_disks,omitempty"`
	BackingSummary string   `json:"backing_summary,omitempty"`
	MediaType      string   `json:"media_type,omitempty"`
	TempC          int      `json:"temp_c,omitempty"`
	TempRange      string   `json:"temp_range,omitempty"`
}

// SMARTAttribute presents a single S.M.A.R.T. health attribute with explicit healthy/unhealthy criteria.
type SMARTAttribute struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Label          string `json:"label"`
	CurrentDisplay string `json:"current_display"`
	RawValue       int64  `json:"raw_value"`
	NormValue      *int   `json:"norm_value,omitempty"`
	WorstValue     *int   `json:"worst_value,omitempty"`
	ThreshValue    *int   `json:"thresh_value,omitempty"`
	HealthyRange   string `json:"healthy_range"`
	UnhealthyRule  string `json:"unhealthy_rule"`
	Status         string `json:"status"` // "healthy", "warn", "critical", "info"
}

// PhysicalDiskDetail captures unified physical drive identity, temperature, power-on hours, and S.M.A.R.T. metrics.
type PhysicalDiskDetail struct {
	ID             string           `json:"id"`
	Device         string           `json:"device"`
	Slot           string           `json:"slot,omitempty"`
	Model          string           `json:"model,omitempty"`
	Serial         string           `json:"serial,omitempty"`
	Firmware       string           `json:"firmware,omitempty"`
	SizeText       string           `json:"size_text,omitempty"`
	Protocol       string           `json:"protocol,omitempty"`
	RPM            int              `json:"rpm,omitempty"`
	TempC          int              `json:"temp_c,omitempty"`
	PowerOnHours   int              `json:"power_on_hours,omitempty"`
	HealthStatus   string           `json:"health_status"`
	Source         string           `json:"source,omitempty"`
	Controller     string           `json:"controller,omitempty"`
	RaidArray      string           `json:"raid_array,omitempty"`
	SmartSupported bool             `json:"smart_supported"`
	Attributes     []SMARTAttribute `json:"attributes,omitempty"`
	Note           string           `json:"note,omitempty"`
}

// DiskManagementReport combines mounted partition usage/backing and physical drive S.M.A.R.T. telemetry.
type DiskManagementReport struct {
	CollectedAtUnix int64                 `json:"collected_at_unix"`
	HasSmartctl     bool                  `json:"has_smartctl"`
	Partitions      []DiskPartitionDetail `json:"partitions"`
	PhysicalDisks   []PhysicalDiskDetail  `json:"physical_disks"`
}

// NVMeHealthLog holds decoded fields from NVMe Get Log Page (LID 0x02 - SMART / Health Information).
type NVMeHealthLog struct {
	CriticalWarning      uint8
	TempC                int
	AvailableSpare       int
	AvailableSpareThresh int
	PercentageUsed       int
	DataUnitsRead        uint64
	DataUnitsWritten     uint64
	PowerCycles          uint64
	PowerOnHours         uint64
	UnsafeShutdowns      uint64
	MediaErrors          uint64
	NumErrLogEntries     uint64
}

// ParseNVMeHealthLog decodes the standard 512-byte NVMe SMART / Health Information log page (LID 0x02).
func ParseNVMeHealthLog(buf []byte) (NVMeHealthLog, bool) {
	if len(buf) < 192 {
		return NVMeHealthLog{}, false
	}
	kelvin := int(binary.LittleEndian.Uint16(buf[1:3]))
	tempC := 0
	if kelvin > 200 && kelvin < 500 {
		tempC = kelvin - 273
	}
	return NVMeHealthLog{
		CriticalWarning:      buf[0],
		TempC:                tempC,
		AvailableSpare:       int(buf[3]),
		AvailableSpareThresh: int(buf[4]),
		PercentageUsed:       int(buf[5]),
		DataUnitsRead:        binary.LittleEndian.Uint64(buf[32:40]),
		DataUnitsWritten:     binary.LittleEndian.Uint64(buf[48:56]),
		PowerCycles:          binary.LittleEndian.Uint64(buf[112:120]),
		PowerOnHours:         binary.LittleEndian.Uint64(buf[128:136]),
		UnsafeShutdowns:      binary.LittleEndian.Uint64(buf[144:152]),
		MediaErrors:          binary.LittleEndian.Uint64(buf[160:168]),
		NumErrLogEntries:     binary.LittleEndian.Uint64(buf[176:184]),
	}, true
}

// BuildNVMeSMARTAttributes translates NVMe SMART health counters into documented SMARTAttribute rows.
func BuildNVMeSMARTAttributes(l NVMeHealthLog) []SMARTAttribute {
	critWarnStatus := "healthy"
	if l.CriticalWarning != 0 {
		critWarnStatus = "critical"
	}
	tempStatus := classifyTempStatus(l.TempC, 70, 80)

	spareStatus := "healthy"
	if l.AvailableSpareThresh > 0 && l.AvailableSpare <= l.AvailableSpareThresh {
		spareStatus = "critical"
	} else if l.AvailableSpare < 20 {
		spareStatus = "warn"
	}

	usedStatus := "healthy"
	if l.PercentageUsed >= 100 {
		usedStatus = "critical"
	} else if l.PercentageUsed >= 80 {
		usedStatus = "warn"
	}

	mediaStatus := "healthy"
	if l.MediaErrors > 0 {
		mediaStatus = "critical"
	}

	spareThreshDesc := "< 20%"
	if l.AvailableSpareThresh > 0 && l.AvailableSpareThresh < 20 {
		spareThreshDesc = fmt.Sprintf("< 20%% / ≤ %d%%", l.AvailableSpareThresh)
	} else if l.AvailableSpareThresh > 0 {
		spareThreshDesc = fmt.Sprintf("≤ %d%%", l.AvailableSpareThresh)
	}

	// Each NVMe data unit = 1000 * 512 bytes = 512,000 bytes (~488.28 KiB).
	readGiB := float64(l.DataUnitsRead) * 512000 / (1024 * 1024 * 1024)
	writtenGiB := float64(l.DataUnitsWritten) * 512000 / (1024 * 1024 * 1024)

	return []SMARTAttribute{
		{
			ID:             "nvme_critical_warning",
			Name:           "Critical Warning",
			Label:          "严重告警标志",
			CurrentDisplay: fmt.Sprintf("0x%02x (%s)", l.CriticalWarning, boolText(l.CriticalWarning == 0, "无告警", "触发告警")),
			RawValue:       int64(l.CriticalWarning),
			HealthyRange:   "0x00",
			UnhealthyRule:  "≠ 0x00",
			Status:         critWarnStatus,
		},
		{
			ID:             "nvme_temperature",
			Name:           "Composite Temperature",
			Label:          "主控/NAND 温度",
			CurrentDisplay: fmt.Sprintf("%d °C", l.TempC),
			RawValue:       int64(l.TempC),
			HealthyRange:   "< 70 °C",
			UnhealthyRule:  "≥ 70 °C",
			Status:         tempStatus,
		},
		{
			ID:             "nvme_spare",
			Name:           "Available Spare",
			Label:          "可用备用块比例",
			CurrentDisplay: fmt.Sprintf("%d%%", l.AvailableSpare),
			RawValue:       int64(l.AvailableSpare),
			NormValue:      intPtr(l.AvailableSpare),
			ThreshValue:    intPtr(l.AvailableSpareThresh),
			HealthyRange:   "20%–100%",
			UnhealthyRule:  spareThreshDesc,
			Status:         spareStatus,
		},
		{
			ID:             "nvme_used",
			Name:           "Percentage Used",
			Label:          "设计寿命已用",
			CurrentDisplay: fmt.Sprintf("%d%%", l.PercentageUsed),
			RawValue:       int64(l.PercentageUsed),
			HealthyRange:   "0%–79%",
			UnhealthyRule:  "≥ 80%",
			Status:         usedStatus,
		},
		{
			ID:             "nvme_media_errors",
			Name:           "Media and Data Integrity Errors",
			Label:          "媒体与数据完整性错误",
			CurrentDisplay: strconv.FormatUint(l.MediaErrors, 10),
			RawValue:       int64(l.MediaErrors),
			HealthyRange:   "0",
			UnhealthyRule:  "> 0",
			Status:         mediaStatus,
		},
		{
			ID:             "nvme_power_on",
			Name:           "Power On Hours",
			Label:          "累计通电时间",
			CurrentDisplay: fmt.Sprintf("%d 小时", l.PowerOnHours),
			RawValue:       int64(l.PowerOnHours),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		},
		{
			ID:             "nvme_unsafe_shutdowns",
			Name:           "Unsafe Shutdowns",
			Label:          "异常断电次数",
			CurrentDisplay: strconv.FormatUint(l.UnsafeShutdowns, 10),
			RawValue:       int64(l.UnsafeShutdowns),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		},
		{
			ID:             "nvme_data_io",
			Name:           "Host Data Read / Written",
			Label:          "累计读写总量",
			CurrentDisplay: fmt.Sprintf("读 %.1f GiB / 写 %.1f GiB", readGiB, writtenGiB),
			RawValue:       int64(l.DataUnitsWritten),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		},
	}
}

// ParseSmartctlJSON decodes `smartctl -i -H -A -j` output for NVMe, ATA/SATA, and SCSI/SAS drives.
func ParseSmartctlJSON(raw []byte, protoHint string) (PhysicalDiskDetail, bool) {
	var doc struct {
		Device struct {
			Name     string `json:"name"`
			Protocol string `json:"protocol"`
		} `json:"device"`
		ModelName       string `json:"model_name"`
		SCSIModelName   string `json:"scsi_model_name"`
		SerialNumber    string `json:"serial_number"`
		FirmwareVersion string `json:"firmware_version"`
		SCSIRevision    string `json:"scsi_revision"`
		RotationRate    int    `json:"rotation_rate"`
		UserCapacity    *struct {
			Bytes uint64 `json:"bytes"`
		} `json:"user_capacity"`
		SmartSupport *struct {
			Available bool `json:"available"`
			Enabled   bool `json:"enabled"`
		} `json:"smart_support"`
		SmartStatus *struct {
			Passed bool `json:"passed"`
		} `json:"smart_status"`
		Temperature *struct {
			Current   int `json:"current"`
			DriveTrip int `json:"drive_trip"`
		} `json:"temperature"`
		PowerOnTime *struct {
			Hours int `json:"hours"`
		} `json:"power_on_time"`
		NVMeLog *struct {
			CriticalWarning      uint8  `json:"critical_warning"`
			Temperature          int    `json:"temperature"`
			AvailableSpare       int    `json:"available_spare"`
			AvailableSpareThresh int    `json:"available_spare_threshold"`
			PercentageUsed       int    `json:"percentage_used"`
			DataUnitsRead        uint64 `json:"data_units_read"`
			DataUnitsWritten     uint64 `json:"data_units_written"`
			PowerCycles          uint64 `json:"power_cycles"`
			PowerOnHours         uint64 `json:"power_on_hours"`
			UnsafeShutdowns      uint64 `json:"unsafe_shutdowns"`
			MediaErrors          uint64 `json:"media_errors"`
			NumErrLogEntries     uint64 `json:"num_err_log_entries"`
		} `json:"nvme_smart_health_information_log"`
		ATASmart *struct {
			Table []struct {
				ID         int    `json:"id"`
				Name       string `json:"name"`
				Value      int    `json:"value"`
				Worst      int    `json:"worst"`
				Thresh     int    `json:"thresh"`
				WhenFailed string `json:"when_failed"`
				Raw        struct {
					Value  int64  `json:"value"`
					String string `json:"string"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
		SCSIGrownDefectList *int `json:"scsi_grown_defect_list"`
		SCSIErrorCounterLog *struct {
			Read   *scsiErrBlock `json:"read"`
			Write  *scsiErrBlock `json:"write"`
			Verify *scsiErrBlock `json:"verify"`
		} `json:"scsi_error_counter_log"`
		SCSIStartStopCycle *struct {
			SpecifiedCycleCount      int `json:"specified_cycle_count_over_device_lifetime"`
			AccumulatedCycles        int `json:"accumulated_start_stop_cycles"`
			SpecifiedLoadUnloadCount int `json:"specified_load_unload_count_over_device_lifetime"`
			AccumulatedLoadUnload    int `json:"accumulated_load_unload_cycles"`
		} `json:"scsi_start_stop_cycle_counter"`
		SCSISASPort0 *scsiSASPort `json:"scsi_sas_port_0"`
		SCSISASPort1 *scsiSASPort `json:"scsi_sas_port_1"`
	}

	if err := json.Unmarshal(raw, &doc); err != nil {
		return PhysicalDiskDetail{}, false
	}

	model := strings.TrimSpace(doc.ModelName)
	if model == "" {
		model = strings.TrimSpace(doc.SCSIModelName)
	}
	fw := strings.TrimSpace(doc.FirmwareVersion)
	if fw == "" {
		fw = strings.TrimSpace(doc.SCSIRevision)
	}
	if model == "" && doc.SerialNumber == "" && doc.SmartStatus == nil && doc.NVMeLog == nil && doc.ATASmart == nil {
		return PhysicalDiskDetail{}, false
	}

	health := "Unknown"
	if doc.SmartStatus != nil {
		if doc.SmartStatus.Passed {
			health = "PASSED"
		} else {
			health = "FAILED"
		}
	}

	tempC := 0
	if doc.Temperature != nil && doc.Temperature.Current > 0 {
		tempC = doc.Temperature.Current
	}
	poh := 0
	if doc.PowerOnTime != nil && doc.PowerOnTime.Hours > 0 {
		poh = doc.PowerOnTime.Hours
	}

	proto := protoHint
	devProto := strings.ToUpper(doc.Device.Protocol)
	switch devProto {
	case "NVME":
		proto = "NVMe SSD"
	case "ATA":
		if doc.RotationRate > 1 {
			proto = fmt.Sprintf("SATA HDD · %d RPM", doc.RotationRate)
		} else if doc.RotationRate == 1 {
			proto = "SATA SSD"
		} else if proto == "" {
			proto = "SATA"
		}
	case "SCSI":
		if doc.RotationRate > 1 {
			proto = fmt.Sprintf("SAS HDD · %d RPM", doc.RotationRate)
		} else if doc.RotationRate == 1 {
			proto = "SAS SSD"
		} else if proto == "" {
			proto = "SAS"
		}
	}

	sizeText := ""
	if doc.UserCapacity != nil && doc.UserCapacity.Bytes > 0 {
		sizeText = formatHumanBytes(doc.UserCapacity.Bytes)
	}

	var attrs []SMARTAttribute
	if doc.NVMeLog != nil {
		nl := NVMeHealthLog{
			CriticalWarning:      doc.NVMeLog.CriticalWarning,
			TempC:                doc.NVMeLog.Temperature,
			AvailableSpare:       doc.NVMeLog.AvailableSpare,
			AvailableSpareThresh: doc.NVMeLog.AvailableSpareThresh,
			PercentageUsed:       doc.NVMeLog.PercentageUsed,
			DataUnitsRead:        doc.NVMeLog.DataUnitsRead,
			DataUnitsWritten:     doc.NVMeLog.DataUnitsWritten,
			PowerCycles:          doc.NVMeLog.PowerCycles,
			PowerOnHours:         doc.NVMeLog.PowerOnHours,
			UnsafeShutdowns:      doc.NVMeLog.UnsafeShutdowns,
			MediaErrors:          doc.NVMeLog.MediaErrors,
			NumErrLogEntries:     doc.NVMeLog.NumErrLogEntries,
		}
		if tempC == 0 && nl.TempC > 0 {
			tempC = nl.TempC
		}
		if poh == 0 && nl.PowerOnHours > 0 {
			poh = int(nl.PowerOnHours)
		}
		attrs = append(attrs, BuildNVMeSMARTAttributes(nl)...)
	}

	if doc.ATASmart != nil {
		isSSD := doc.RotationRate == 1 || strings.Contains(strings.ToUpper(proto), "SSD")
		for _, row := range doc.ATASmart.Table {
			attr, keep := translateATASMARTAttribute(row.ID, row.Name, row.Value, row.Worst, row.Thresh, row.WhenFailed, row.Raw.Value, row.Raw.String, isSSD)
			if keep {
				attrs = append(attrs, attr)
			}
		}
	}

	if doc.SCSIGrownDefectList != nil || doc.SCSIErrorCounterLog != nil || doc.SCSIStartStopCycle != nil || doc.SCSISASPort0 != nil {
		if doc.SCSIGrownDefectList != nil {
			defects := *doc.SCSIGrownDefectList
			st := "healthy"
			if defects > 50 {
				st = "critical"
			} else if defects > 0 {
				st = "warn"
			}
			attrs = append(attrs, SMARTAttribute{
				ID:             "scsi_grown_defects",
				Name:           "Elements in grown defect list",
				Label:          "增长坏道表 (Grown Defect List)",
				CurrentDisplay: strconv.Itoa(defects),
				RawValue:       int64(defects),
				HealthyRange:   "0",
				UnhealthyRule:  "> 0",
				Status:         st,
			})
		}
		if tempC > 0 {
			trip := 60
			if doc.Temperature != nil && doc.Temperature.DriveTrip > 0 {
				trip = doc.Temperature.DriveTrip
			}
			attrs = append(attrs, SMARTAttribute{
				ID:             "scsi_temp",
				Name:           "Current Drive Temperature",
				Label:          "盘体温度",
				CurrentDisplay: fmt.Sprintf("%d °C", tempC),
				RawValue:       int64(tempC),
				HealthyRange:   fmt.Sprintf("< %d °C", trip-8),
				UnhealthyRule:  fmt.Sprintf("≥ %d °C", trip-8),
				Status:         classifyTempStatus(tempC, trip-8, trip),
			})
		}
		if doc.SCSIErrorCounterLog != nil {
			attrs = append(attrs, buildSCSIErrorAttributes(doc.SCSIErrorCounterLog.Read, doc.SCSIErrorCounterLog.Write, doc.SCSIErrorCounterLog.Verify)...)
		}
		if sasAttr, ok := buildSCSISASLinkAttribute(doc.SCSISASPort0, doc.SCSISASPort1); ok {
			attrs = append(attrs, sasAttr)
		}
		if poh > 0 {
			attrs = append(attrs, SMARTAttribute{
				ID:             "scsi_poh",
				Name:           "Power On Hours",
				Label:          "累计通电时间",
				CurrentDisplay: fmt.Sprintf("%d 小时", poh),
				RawValue:       int64(poh),
				HealthyRange:   "-",
				UnhealthyRule:  "-",
				Status:         "info",
			})
		}
		if doc.SCSIStartStopCycle != nil {
			sc := doc.SCSIStartStopCycle
			cycleHealthy, cycleUnhealthy, cycleStatus := "-", "-", "info"
			if sc.SpecifiedCycleCount > 0 {
				cycleHealthy = fmt.Sprintf("< %d", sc.SpecifiedCycleCount)
				cycleUnhealthy = fmt.Sprintf("≥ %d", sc.SpecifiedCycleCount)
				if sc.AccumulatedCycles >= sc.SpecifiedCycleCount {
					cycleStatus = "critical"
				} else if sc.AccumulatedCycles >= sc.SpecifiedCycleCount*8/10 {
					cycleStatus = "warn"
				} else {
					cycleStatus = "healthy"
				}
			}
			attrs = append(attrs, SMARTAttribute{
				ID:             "scsi_cycles",
				Name:           "Start/Stop Cycle Counter",
				Label:          "启停循环次数",
				CurrentDisplay: strconv.Itoa(sc.AccumulatedCycles),
				RawValue:       int64(sc.AccumulatedCycles),
				HealthyRange:   cycleHealthy,
				UnhealthyRule:  cycleUnhealthy,
				Status:         cycleStatus,
			})
			if sc.AccumulatedLoadUnload > 0 || sc.SpecifiedLoadUnloadCount > 0 {
				luHealthy, luUnhealthy, luStatus := "-", "-", "info"
				if sc.SpecifiedLoadUnloadCount > 0 {
					luHealthy = fmt.Sprintf("< %d", sc.SpecifiedLoadUnloadCount)
					luUnhealthy = fmt.Sprintf("≥ %d", sc.SpecifiedLoadUnloadCount)
					if sc.AccumulatedLoadUnload >= sc.SpecifiedLoadUnloadCount {
						luStatus = "critical"
					} else if sc.AccumulatedLoadUnload >= sc.SpecifiedLoadUnloadCount*8/10 {
						luStatus = "warn"
					} else {
						luStatus = "healthy"
					}
				}
				attrs = append(attrs, SMARTAttribute{
					ID:             "scsi_load_unload",
					Name:           "Load/Unload Cycle Counter",
					Label:          "磁头加载/卸载次数",
					CurrentDisplay: strconv.Itoa(sc.AccumulatedLoadUnload),
					RawValue:       int64(sc.AccumulatedLoadUnload),
					HealthyRange:   luHealthy,
					UnhealthyRule:  luUnhealthy,
					Status:         luStatus,
				})
			}
		}
	}

	supported := doc.SmartStatus != nil || len(attrs) > 0 || (doc.SmartSupport != nil && doc.SmartSupport.Enabled)
	return PhysicalDiskDetail{
		Device:         doc.Device.Name,
		Model:          model,
		Serial:         strings.TrimSpace(doc.SerialNumber),
		Firmware:       fw,
		SizeText:       sizeText,
		Protocol:       proto,
		RPM:            doc.RotationRate,
		TempC:          tempC,
		PowerOnHours:   poh,
		HealthStatus:   health,
		Source:         "smartctl",
		SmartSupported: supported,
		Attributes:     attrs,
	}, true
}

type scsiErrBlock struct {
	ErrorsCorrectedECCFast  int64  `json:"errors_corrected_by_eccfast"`
	ErrorsCorrectedECCDelay int64  `json:"errors_corrected_by_eccdelayed"`
	ErrorsRereadsRewrites   int64  `json:"errors_corrected_by_rereads_rewrites"`
	TotalErrorsCorrected    int64  `json:"total_errors_corrected"`
	GigabytesProcessed      string `json:"gigabytes_processed"`
	TotalUncorrectedErrors  int    `json:"total_uncorrected_errors"`
}

type scsiSASPhy struct {
	NegotiatedLogicalLinkRate     string `json:"negotiated_logical_link_rate"`
	InvalidDwordCount             int64  `json:"invalid_dword_count"`
	RunningDisparityErrorCount    int64  `json:"running_disparity_error_count"`
	LossOfDwordSynchronizationCnt int64  `json:"loss_of_dword_synchronization_count"`
	PhyResetProblemCount          int64  `json:"phy_reset_problem_count"`
}

type scsiSASPort struct {
	Phy0 *scsiSASPhy `json:"phy_0"`
}

func buildSCSIErrorAttributes(readBlk, writeBlk, verifyBlk *scsiErrBlock) []SMARTAttribute {
	var out []SMARTAttribute
	entries := []struct {
		key   string
		name  string
		label string
		blk   *scsiErrBlock
	}{
		{"read", "Read", "读取", readBlk},
		{"write", "Write", "写入", writeBlk},
		{"verify", "Verify", "校验", verifyBlk},
	}

	var rereadsTotal, eccDelayedTotal int64
	var ioSummaryParts []string
	var eccSummaryParts []string
	for _, e := range entries {
		if e.blk == nil {
			continue
		}
		rereadsTotal += e.blk.ErrorsRereadsRewrites
		eccDelayedTotal += e.blk.ErrorsCorrectedECCDelay
		uncorrSt := "healthy"
		if e.blk.TotalUncorrectedErrors > 0 {
			uncorrSt = "critical"
		}
		out = append(out, SMARTAttribute{
			ID:             "scsi_uncorr_" + e.key,
			Name:           fmt.Sprintf("Uncorrected %s Errors", e.name),
			Label:          fmt.Sprintf("不可纠正%s错误", e.label),
			CurrentDisplay: strconv.Itoa(e.blk.TotalUncorrectedErrors),
			RawValue:       int64(e.blk.TotalUncorrectedErrors),
			HealthyRange:   "0",
			UnhealthyRule:  "> 0",
			Status:         uncorrSt,
		})
		if e.blk.GigabytesProcessed != "" {
			ioSummaryParts = append(ioSummaryParts, fmt.Sprintf("%s %s GB", e.label, e.blk.GigabytesProcessed))
		}
		eccSummaryParts = append(eccSummaryParts, fmt.Sprintf("%s %d", e.label, e.blk.TotalErrorsCorrected))
	}

	retrySt := "healthy"
	if rereadsTotal+eccDelayedTotal > 100 {
		retrySt = "warn"
	}
	out = append(out, SMARTAttribute{
		ID:             "scsi_rereads_rewrites",
		Name:           "Rereads/Rewrites & Delayed ECC",
		Label:          "扇区读写重试次数",
		CurrentDisplay: fmt.Sprintf("%d (延迟ECC %d)", rereadsTotal, eccDelayedTotal),
		RawValue:       rereadsTotal + eccDelayedTotal,
		HealthyRange:   "0",
		UnhealthyRule:  "> 100",
		Status:         retrySt,
	})
	if len(eccSummaryParts) > 0 {
		out = append(out, SMARTAttribute{
			ID:             "scsi_ecc_corrected",
			Name:           "Hardware ECC Corrected Errors",
			Label:          "ECC 硬件已纠错次数",
			CurrentDisplay: strings.Join(eccSummaryParts, " / "),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		})
	}
	if len(ioSummaryParts) > 0 {
		out = append(out, SMARTAttribute{
			ID:             "scsi_io_processed",
			Name:           "Gigabytes Processed (R/W/V)",
			Label:          "累计处理数据量",
			CurrentDisplay: strings.Join(ioSummaryParts, " / "),
			HealthyRange:   "-",
			UnhealthyRule:  "-",
			Status:         "info",
		})
	}
	return out
}

func buildSCSISASLinkAttribute(ports ...*scsiSASPort) (SMARTAttribute, bool) {
	var linkRates []string
	var invalidSum, disparitySum int64
	found := false
	for idx, p := range ports {
		if p == nil || p.Phy0 == nil {
			continue
		}
		found = true
		phy := p.Phy0
		rate := strings.TrimSpace(strings.TrimPrefix(phy.NegotiatedLogicalLinkRate, "phy enabled;"))
		if rate != "" && rate != "unknown" {
			linkRates = append(linkRates, fmt.Sprintf("Port%d %s", idx, rate))
		}
		invalidSum += phy.InvalidDwordCount
		disparitySum += phy.RunningDisparityErrorCount
	}
	if !found {
		return SMARTAttribute{}, false
	}
	rateText := "未连接"
	if len(linkRates) > 0 {
		rateText = strings.Join(linkRates, ", ")
	}
	phyErrs := invalidSum + disparitySum
	st := "healthy"
	if phyErrs > 1000 {
		st = "warn"
	}
	return SMARTAttribute{
		ID:             "scsi_sas_phy",
		Name:           "SAS PHY Link & Errors",
		Label:          "SAS 链路与 PHY 误码",
		CurrentDisplay: fmt.Sprintf("%s (误码 %d)", rateText, phyErrs),
		RawValue:       phyErrs,
		HealthyRange:   "0",
		UnhealthyRule:  "> 1000",
		Status:         st,
	}, true
}

// translateATASMARTAttribute filters and explains the key ATA S.M.A.R.T. attributes so operators get
// clear Chinese definitions, healthy ranges, and unhealthy thresholds instead of cryptic raw IDs.
func translateATASMARTAttribute(id int, name string, val, worst, thresh int, whenFailed string, rawVal int64, rawStr string, isSSD bool) (SMARTAttribute, bool) {
	vCopy, wCopy, tCopy := val, worst, thresh
	base := SMARTAttribute{
		ID:             strconv.Itoa(id),
		Name:           name,
		RawValue:       rawVal,
		NormValue:      &vCopy,
		WorstValue:     &wCopy,
		ThreshValue:    &tCopy,
		CurrentDisplay: strconv.FormatInt(rawVal, 10),
	}
	normFailed := whenFailed != "" || (thresh > 0 && val <= thresh)

	switch id {
	case 3: // Spin_Up_Time
		base.Label = "主轴起转耗时"
		ms := rawVal & 0xFFFF
		base.CurrentDisplay = fmt.Sprintf("%d ms", ms)
		base.HealthyRange = "-"
		base.UnhealthyRule = "-"
		base.Status = "info"
		return base, true
	case 4: // Start_Stop_Count
		base.Label = "主轴启停次数"
		base.HealthyRange = "-"
		base.UnhealthyRule = "-"
		base.Status = "info"
		return base, true
	case 5: // Reallocated_Sector_Ct
		base.Label = "重映射扇区数"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 10, normFailed)
		return base, true
	case 9: // Power_On_Hours
		base.Label = "累计通电时间"
		hours := rawVal & 0xFFFFFFFF
		base.CurrentDisplay = fmt.Sprintf("%d 小时", hours)
		base.HealthyRange = "-"
		base.UnhealthyRule = "-"
		base.Status = "info"
		return base, true
	case 10: // Spin_Retry_Count
		base.Label = "主轴起转重试次数"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 3, normFailed)
		return base, true
	case 12: // Power_Cycle_Count
		base.Label = "通电周期计数"
		base.HealthyRange = "-"
		base.UnhealthyRule = "-"
		base.Status = "info"
		return base, true
	case 193: // Load_Cycle_Count
		base.Label = "磁头加载/卸载次数"
		base.HealthyRange = "-"
		base.UnhealthyRule = "-"
		base.Status = "info"
		return base, true
	case 187: // Reported_Uncorrect
		base.Label = "不可纠正硬件错误"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 5, normFailed)
		return base, true
	case 188: // Command_Timeout
		base.Label = "命令执行超时次数"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 10, normFailed)
		return base, true
	case 194, 190: // Temperature_Celsius / Airflow_Temperature
		// Low byte encodes current Celsius on packed raw values (e.g. "35 (Min/Max 20/48)").
		tempC := int(rawVal & 0xFF)
		if f := strings.Fields(rawStr); len(f) > 0 {
			if parsed, err := strconv.Atoi(f[0]); err == nil && parsed > 0 && parsed < 150 {
				tempC = parsed
			}
		}
		base.Label = "盘体工作温度"
		if id == 190 {
			base.Label = "进风口温度"
		}
		base.CurrentDisplay = fmt.Sprintf("%d °C", tempC)
		limitWarn, limitCrit := 55, 65
		if isSSD {
			limitWarn, limitCrit = 65, 75
		}
		base.HealthyRange = fmt.Sprintf("< %d °C", limitWarn)
		base.UnhealthyRule = fmt.Sprintf("≥ %d °C", limitWarn)
		base.Status = classifyTempStatus(tempC, limitWarn, limitCrit)
		if normFailed && base.Status == "healthy" {
			base.Status = "warn"
		}
		return base, true
	case 196: // Reallocated_Event_Count
		base.Label = "扇区重映射事件次数"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 10, normFailed)
		return base, true
	case 197: // Current_Pending_Sector
		base.Label = "当前待重映射扇区"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 1, normFailed)
		return base, true
	case 198: // Offline_Uncorrectable
		base.Label = "脱机不可纠正扇区"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 1, normFailed)
		return base, true
	case 199: // UDMA_CRC_Error_Count
		base.Label = "SATA/UDMA CRC 校验错误"
		base.HealthyRange = "0"
		base.UnhealthyRule = "> 0"
		base.Status = classifyZeroCounter(rawVal, 100, normFailed)
		return base, true
	case 177, 231, 233: // SSD Wear_Leveling_Count / SSD_Life_Left / Media_Wearout_Indicator
		base.Label = "SSD 剩余耐久度"
		if id == 177 {
			base.Label = "SSD 磨损均衡计数"
		}
		base.CurrentDisplay = fmt.Sprintf("健康度 %d (Raw %d)", val, rawVal)
		base.HealthyRange = "21–100"
		base.UnhealthyRule = "≤ 20"
		switch {
		case normFailed || (val > 0 && val <= 10):
			base.Status = "critical"
		case val > 0 && val <= 20:
			base.Status = "warn"
		default:
			base.Status = "healthy"
		}
		return base, true
	}
	return SMARTAttribute{}, false
}

func classifyZeroCounter(raw int64, critAt int64, normFailed bool) string {
	if normFailed || raw >= critAt {
		return "critical"
	}
	if raw > 0 {
		return "warn"
	}
	return "healthy"
}

func classifyTempStatus(tempC, warnAt, critAt int) string {
	if tempC <= 0 {
		return "info"
	}
	if tempC >= critAt {
		return "critical"
	}
	if tempC >= warnAt {
		return "warn"
	}
	return "healthy"
}

func boolText(cond bool, tVal, fVal string) string {
	if cond {
		return tVal
	}
	return fVal
}

func intPtr(v int) *int {
	return &v
}

func summarizeTempSlice(temps []int) (int, string) {
	if len(temps) == 0 {
		return 0, ""
	}
	minT, maxT := temps[0], temps[0]
	for _, t := range temps[1:] {
		if t < minT {
			minT = t
		}
		if t > maxT {
			maxT = t
		}
	}
	if minT == maxT {
		return maxT, fmt.Sprintf("%d°C", maxT)
	}
	return maxT, fmt.Sprintf("%d–%d°C", minT, maxT)
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
