package master

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"git.itouc.cn/Backplane/backplane/internal/topology"
	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

type versionObservation struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	Online   bool   `json:"online"`
	Kind     string `json:"kind"`
	Model    string `json:"model"`
	Device   string `json:"device,omitempty"`
	Version  string `json:"version"`
	Source   string `json:"source,omitempty"`
	Baseline string `json:"baseline"`
	Key      string `json:"key"`
}

func (s *Server) versionInventory() []versionObservation {
	rows := make([]versionObservation, 0)
	for _, n := range s.store.ListNodes() {
		name := n.Meta.Alias
		if name == "" {
			name = n.Host.Hostname
		}
		if name == "" {
			name = n.ID
		}
		dmi := n.Host.DMI
		hardware := dmi.ProductName
		if hardware == "" {
			hardware = dmi.BoardName
		}
		model := strings.TrimSpace(dmi.SysVendor + " " + hardware)
		modelKey := strings.ToLower(model)
		if hardware == "" {
			modelKey = ""
		}
		add := func(kind, model, key, device, version, source string) {
			version = strings.TrimSpace(version)
			switch strings.ToLower(version) {
			case "unknown", "n/a", "[n/a]", "not specified", "none", "default string", "to be filled by o.e.m.":
				version = ""
			}
			if key != "" {
				key = kind + "/" + key
			}
			rows = append(rows, versionObservation{NodeID: n.ID, NodeName: name, Online: n.Status == graph.StatusOnline,
				Kind: kind, Model: model, Device: device, Version: version, Source: source, Key: key})
		}
		rf := s.boundRedfishVersions(n.Host.BMC.IP)
		bios, biosSource := dmi.BIOSVersion, "SMBIOS"
		if bios == "" {
			bios, biosSource = rf.BiosVersion, "Redfish"
		}
		bmc, bmcSource := rf.BMCFirmwareVersion, "Redfish"
		if bmc == "" {
			bmc, bmcSource = n.Host.BMC.FirmwareVersion, "IPMI"
		}
		if modelKey == "" && rf.Model != "" {
			model = strings.TrimSpace(rf.Manufacturer + " " + rf.Model)
			modelKey = strings.ToLower(model)
		}
		add("bios", model, modelKey, "", bios, biosSource)
		add("bmc", model, modelKey, "", bmc, bmcSource)

		report, ok := s.store.GetTopologyReport(n.ID)
		if !ok {
			continue
		}
		for _, dev := range report.Graph.Nodes {
			if dev.Kind != graph.KindGPU {
				continue
			}
			vendor, _ := dev.Metadata["vendor_id"].(string)
			device, _ := dev.Metadata["device_id"].(string)
			bdf, _ := dev.Metadata["bdf"].(string)
			driver, _ := dev.Metadata["driver"].(string)
			version, _ := dev.Metadata["driver_version"].(string)
			key := ""
			if vendor != "" && device != "" {
				key = strings.ToLower(vendor + ":" + device)
			}
			add("gpu_driver", dev.Name, key, bdf, version, driver)
		}
	}
	return rows
}

func (s *Server) boundRedfishVersions(ip string) topology.RedfishTelemetry {
	var rf topology.RedfishTelemetry
	if ip == "" {
		return rf
	}
	cached := s.ApplianceCacheSnapshot(ip)
	switch value := cached["redfish"].(type) {
	case *topology.RedfishTelemetry:
		if value != nil {
			rf = *value
		}
	case map[string]any:
		rf.BiosVersion, _ = value["bios_version"].(string)
		rf.BMCFirmwareVersion, _ = value["bmc_firmware_version"].(string)
		rf.Model, _ = value["model"].(string)
		rf.Manufacturer, _ = value["manufacturer"].(string)
	}
	return rf
}

func (s *Server) readVersionBaselines() (map[string]string, error) {
	values := make(map[string]string)
	if s.cfg.DataDir == "" {
		return values, nil
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "version_baselines.json"))
	if errors.Is(err, os.ErrNotExist) {
		return values, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, err
	}
	if values == nil {
		values = make(map[string]string)
	}
	return values, nil
}

func (s *Server) handleVersionInventory(w http.ResponseWriter, r *http.Request) {
	s.versionBaselineMu.Lock()
	values, err := s.readVersionBaselines()
	s.versionBaselineMu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "读取版本基线失败")
		return
	}
	rows := s.versionInventory()
	// PAT 作用域：受限令牌只看到 node_ids/分组命中的节点观测行。
	if scope := requestPATScope(r); scope.active() {
		kept := make([]versionObservation, 0, len(rows))
		for _, row := range rows {
			if scopeNodeAllowed(s, row.NodeID, scope) {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	for i := range rows {
		rows[i].Baseline = values[rows[i].Key]
	}
	writeJSON(w, http.StatusOK, map[string]any{"observations": rows})
}

func (s *Server) handleSetVersionBaseline(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Key     string `json:"key"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input); err != nil || input.Key == "" {
		writeJSONError(w, http.StatusBadRequest, "无效的版本基线")
		return
	}
	input.Version = strings.TrimSpace(input.Version)
	matched := false
	for _, row := range s.versionInventory() {
		if row.Key == input.Key && (input.Version == "" || row.Version == input.Version && row.Online) {
			matched = true
			break
		}
	}
	if !matched {
		writeJSONError(w, http.StatusBadRequest, "请选择在线节点当前上报的版本")
		return
	}
	if err := s.saveVersionBaseline(input.Key, input.Version); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "保存版本基线失败")
		return
	}
	s.auditRecord(r, AuditCategoryOperations, "version_baseline_set", "", input.Key, AuditStatusSuccess, "更新固件与驱动版本基线", map[string]string{"version": input.Version})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) saveVersionBaseline(key, version string) error {
	s.versionBaselineMu.Lock()
	defer s.versionBaselineMu.Unlock()
	if s.cfg.DataDir == "" {
		return errors.New("data directory required for version baselines")
	}
	values, err := s.readVersionBaselines()
	if err != nil {
		return err
	}
	if version == "" {
		delete(values, key)
	} else {
		values[key] = version
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(s.cfg.DataDir, "version_baselines.json"), data)
}
