package topology

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RedfishTelemetry captures read-only BMC hardware inventory, power, and thermal metrics.
type RedfishTelemetry struct {
	TargetIP     string            `json:"target_ip"`
	Manufacturer string            `json:"manufacturer,omitempty"`
	Model        string            `json:"model,omitempty"`
	SerialNumber string            `json:"serial_number,omitempty"`
	BiosVersion  string            `json:"bios_version,omitempty"`
	PowerState   string            `json:"power_state,omitempty"`
	Health       string            `json:"health,omitempty"`
	CPUCount     int               `json:"cpu_count,omitempty"`
	MemoryGiB    float64           `json:"memory_gib,omitempty"`
	PowerWatts   float64           `json:"power_watts,omitempty"`
	Temperatures []SensorMetric    `json:"temperatures,omitempty"`
	Fans         []SensorMetric    `json:"fans,omitempty"`
	RawSummary   map[string]string `json:"raw_summary,omitempty"`
	CollectedAt  int64             `json:"collected_at_unix"`
}

// SensorMetric represents a temperature (°C) or fan (RPM) metric from Redfish Thermal.
type SensorMetric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// SNMPIface describes one interface read from MIB-II ifTable.
type SNMPIface struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	OperUp   bool   `json:"oper_up"`
	SpeedMbp int64  `json:"speed_mbps"`
}

// SNMPTelemetry captures read-only MIB-II system and interface state from a switch or router.
type SNMPTelemetry struct {
	TargetIP    string      `json:"target_ip"`
	SysName     string      `json:"sys_name,omitempty"`
	SysDescr    string      `json:"sys_descr,omitempty"`
	UptimeSec   int64       `json:"uptime_sec,omitempty"`
	PortsTotal  int         `json:"ports_total"`
	PortsUp     int         `json:"ports_up"`
	PortsDown   int         `json:"ports_down"`
	Interfaces  []SNMPIface `json:"interfaces,omitempty"`
	CollectedAt int64       `json:"collected_at_unix"`
}

// ProbeRedfish fetches read-only Redfish Systems and Chassis/Thermal/Power telemetry from a BMC IP.
// It tries Redfish Session Auth (X-Auth-Token, required by many Huawei iBMC & Inspur ISBMC firmwares)
// and falls back to HTTP Basic Auth, cleaning up created Redfish sessions on return.
func ProbeRedfish(ctx context.Context, targetIP, username, password string) (*RedfishTelemetry, error) {
	if strings.TrimSpace(targetIP) == "" {
		return nil, errors.New("target_ip is required")
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			// Disable HTTP/2 ALPN to prevent stalls on embedded BMC web servers, keeping HTTP/1.1 Keep-Alive.
			TLSNextProto: make(map[string]func(string, *tls.Conn) http.RoundTripper),
		},
	}

	scheme := "https"
	schemeLocked := false
	var sessionToken, sessionLoc string

	doReq := func(reqCtx context.Context, method, path string, bodyPayload []byte, useToken bool) (*http.Response, error) {
		var bodyReader io.Reader
		if bodyPayload != nil {
			bodyReader = bytes.NewReader(bodyPayload)
		}
		url := fmt.Sprintf("%s://%s%s", scheme, targetIP, path)
		req, err := http.NewRequestWithContext(reqCtx, method, url, bodyReader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if bodyPayload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if useToken && sessionToken != "" {
			req.Header.Set("X-Auth-Token", sessionToken)
		} else if username != "" {
			req.SetBasicAuth(username, password)
		}
		return client.Do(req)
	}

	getJSONWithTimeout := func(path string, timeout time.Duration) (map[string]any, int, error) {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		resp, err := doReq(reqCtx, http.MethodGet, path, nil, true)
		if err != nil && scheme == "https" && !schemeLocked {
			scheme = "http"
			reqCtx2, cancel2 := context.WithTimeout(ctx, timeout)
			defer cancel2()
			resp, err = doReq(reqCtx2, http.MethodGet, path, nil, true)
		}
		if err != nil {
			return nil, 0, err
		}
		schemeLocked = true
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		var out map[string]any
		_ = json.Unmarshal(body, &out)
		return out, resp.StatusCode, nil
	}
	getJSON := func(path string) (map[string]any, int, error) {
		return getJSONWithTimeout(path, 15*time.Second)
	}

	rootDoc, code, err := getJSON("/redfish/v1")
	if err != nil {
		return nil, fmt.Errorf("redfish connect failed: %w", err)
	}
	if code >= 400 {
		return nil, fmt.Errorf("redfish /redfish/v1 returned HTTP %d", code)
	}

	// Attempt Redfish Session Login when credentials are provided (required by Inspur/Huawei/Enginetech when BasicAuth is disabled)
	sessionAuthCode := 0
	if username != "" && password != "" {
		loginBody, _ := json.Marshal(map[string]string{
			"UserName": username,
			"Password": password,
		})
		loginCtx, cancelLogin := context.WithTimeout(ctx, 12*time.Second)
		resp, err := doReq(loginCtx, http.MethodPost, "/redfish/v1/SessionService/Sessions", loginBody, false)
		cancelLogin()
		if err == nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				sessionToken = resp.Header.Get("X-Auth-Token")
				sessionLoc = resp.Header.Get("Location")
				if sessionLoc == "" {
					var sdoc map[string]any
					b, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
					if json.Unmarshal(b, &sdoc) == nil {
						sessionLoc, _ = sdoc["@odata.id"].(string)
					}
				}
			} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				sessionAuthCode = resp.StatusCode
			}
			_ = resp.Body.Close()
		}
		if sessionToken != "" && sessionLoc != "" {
			defer func() {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if delReq, err := http.NewRequestWithContext(cleanCtx, http.MethodDelete, fmt.Sprintf("%s://%s%s", scheme, targetIP, sessionLoc), nil); err == nil {
					delReq.Header.Set("X-Auth-Token", sessionToken)
					if dr, err := client.Do(delReq); err == nil {
						_ = dr.Body.Close()
					}
				}
			}()
		}
	}

	res := &RedfishTelemetry{
		TargetIP:    targetIP,
		CollectedAt: time.Now().UTC().Unix(),
		RawSummary:  map[string]string{},
	}
	if ver, ok := rootDoc["RedfishVersion"].(string); ok {
		res.RawSummary["redfish_version"] = ver
	}
	if name, ok := rootDoc["Name"].(string); ok && name != "" {
		res.RawSummary["service_name"] = name
	}

	// Read first System member
	sysCol, sc, err := getJSON("/redfish/v1/Systems")
	if err == nil && (sc == 401 || sc == 403) {
		return nil, fmt.Errorf("Redfish 认证失败 (HTTP %d)：请检查 BMC 用户名/密码", sc)
	}
	if err == nil && sc >= 500 && sessionAuthCode != 0 {
		return nil, fmt.Errorf("Redfish 认证失败 (HTTP %d)：请检查 BMC 用户名/密码", sessionAuthCode)
	}
	if err == nil && sc == 200 {
		if sysLink := firstMemberODataID(sysCol); sysLink != "" {
			sysDoc, sc2, err2 := getJSON(sysLink)
			if err2 == nil && (sc2 == 401 || sc2 == 403) {
				return nil, fmt.Errorf("Redfish 读取系统详情被拒绝 (HTTP %d)：请检查 BMC 凭证", sc2)
			}
			if err2 == nil && sc2 == 200 {
				res.Manufacturer, _ = sysDoc["Manufacturer"].(string)
				res.Model, _ = sysDoc["Model"].(string)
				if res.Model == "" {
					res.Model, _ = sysDoc["SKU"].(string)
				}
				res.SerialNumber, _ = sysDoc["SerialNumber"].(string)
				res.BiosVersion, _ = sysDoc["BiosVersion"].(string)
				res.PowerState, _ = sysDoc["PowerState"].(string)
				if st, ok := sysDoc["Status"].(map[string]any); ok {
					res.Health, _ = st["Health"].(string)
				}
				if ps, ok := sysDoc["ProcessorSummary"].(map[string]any); ok {
					if cnt, ok := ps["Count"].(float64); ok {
						res.CPUCount = int(cnt)
					}
				}
				if ms, ok := sysDoc["MemorySummary"].(map[string]any); ok {
					if gib, ok := ms["TotalSystemMemoryGiB"].(float64); ok {
						res.MemoryGiB = gib
					}
				}
			}
		}
	}

	// Read first Chassis Thermal & Power metrics
	if chCol, cc, err := getJSON("/redfish/v1/Chassis"); err == nil && cc == 200 {
		if chLink := firstMemberODataID(chCol); chLink != "" {
			// Skip redundant Chassis/1 GET when Systems/1 already returned full server identity.
			if res.Manufacturer == "" || res.Model == "" || res.SerialNumber == "" || res.PowerState == "" {
				if chDoc, cc2, err := getJSON(chLink); err == nil && cc2 == 200 {
					if res.Manufacturer == "" {
						res.Manufacturer, _ = chDoc["Manufacturer"].(string)
					}
					if res.Model == "" {
						res.Model, _ = chDoc["Model"].(string)
					}
					if res.SerialNumber == "" {
						res.SerialNumber, _ = chDoc["SerialNumber"].(string)
					}
					if res.PowerState == "" {
						res.PowerState, _ = chDoc["PowerState"].(string)
					}
				}
			}
			if thDoc, tc, err := getJSONWithTimeout(strings.TrimRight(chLink, "/")+"/Thermal", 12*time.Second); err == nil && tc == 200 {
				if temps, ok := thDoc["Temperatures"].([]any); ok {
					for _, rawT := range temps {
						if len(res.Temperatures) >= 12 {
							break
						}
						tm, ok := rawT.(map[string]any)
						if !ok {
							continue
						}
						if val, ok := tm["ReadingCelsius"].(float64); ok && val > 0 {
							name, _ := tm["Name"].(string)
							res.Temperatures = append(res.Temperatures, SensorMetric{Name: name, Value: val, Unit: "°C"})
						}
					}
				}
				if fans, ok := thDoc["Fans"].([]any); ok {
					for _, rawF := range fans {
						if len(res.Fans) >= 12 {
							break
						}
						fm, ok := rawF.(map[string]any)
						if !ok {
							continue
						}
						if val, ok := fm["Reading"].(float64); ok && val > 0 {
							name, _ := fm["Name"].(string)
							unit, _ := fm["ReadingUnits"].(string)
							if unit == "" {
								unit = "RPM"
							}
							res.Fans = append(res.Fans, SensorMetric{Name: name, Value: val, Unit: unit})
						}
					}
				}
			}
			if pwrDoc, pc, err := getJSONWithTimeout(strings.TrimRight(chLink, "/")+"/Power", 10*time.Second); err == nil && pc == 200 {
				if pcList, ok := pwrDoc["PowerControl"].([]any); ok && len(pcList) > 0 {
					if pcm, ok := pcList[0].(map[string]any); ok {
						if w, ok := pcm["PowerConsumedWatts"].(float64); ok && w > 0 {
							res.PowerWatts = w
						} else if pm, ok := pcm["PowerMetrics"].(map[string]any); ok {
							if avg, ok := pm["AverageConsumedWatts"].(float64); ok {
								res.PowerWatts = avg
							}
						}
					}
				}
			}
		}
	}

	if res.Model == "" && res.SerialNumber == "" && res.PowerState == "" && res.BiosVersion == "" {
		if sessionAuthCode != 0 {
			return nil, fmt.Errorf("Redfish 会话认证失败 (HTTP %d)：请检查 BMC 用户名/密码", sessionAuthCode)
		}
		return nil, errors.New("Redfish 未返回整机资产或电源数据，请检查该 BMC 账号密码及只读权限")
	}
	return res, nil
}

func firstMemberODataID(col map[string]any) string {
	members, ok := col["Members"].([]any)
	if !ok || len(members) == 0 {
		return ""
	}
	first, ok := members[0].(map[string]any)
	if !ok {
		return ""
	}
	id, _ := first["@odata.id"].(string)
	return id
}

// ProbeSNMPv2c performs pure-Go read-only SNMPv2c queries (MIB-II system + ifTable) against a switch/router.
func ProbeSNMPv2c(ctx context.Context, targetIP, community string) (*SNMPTelemetry, error) {
	if strings.TrimSpace(targetIP) == "" {
		return nil, errors.New("target_ip is required")
	}
	if community == "" {
		community = "public"
	}

	conn, err := net.DialTimeout("udp", net.JoinHostPort(targetIP, "161"), 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("snmp udp dial: %w", err)
	}
	defer conn.Close()

	res := &SNMPTelemetry{
		TargetIP:    targetIP,
		CollectedAt: time.Now().UTC().Unix(),
	}

	// 1. Get sysDescr, sysUpTime, sysName
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 1, 0}); err == nil {
		res.SysDescr = v.strVal
	} else {
		return nil, fmt.Errorf("snmp timeout or rejected (check community %q): %w", community, err)
	}
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 3, 0}); err == nil {
		res.UptimeSec = v.intVal / 100
	}
	if v, err := snmpGetSingle(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 1, 5, 0}); err == nil {
		res.SysName = v.strVal
	}

	// 2. Walk ifDescr (1.3.6.1.2.1.2.2.1.2), ifSpeed (.5), ifOperStatus (.8) up to 48 ports
	descrMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 2}, 48)
	speedMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 5}, 48)
	statusMap := snmpWalkSubtree(conn, ctx, community, []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 8}, 48)

	for idx, name := range descrMap {
		ifName := name.strVal
		low := strings.ToLower(ifName)
		if strings.HasPrefix(low, "null") || strings.HasPrefix(low, "lo") {
			continue
		}
		up := statusMap[idx].intVal == 1
		if up {
			res.PortsUp++
		} else {
			res.PortsDown++
		}
		res.PortsTotal++
		res.Interfaces = append(res.Interfaces, SNMPIface{
			Index:    idx,
			Name:     ifName,
			OperUp:   up,
			SpeedMbp: speedMap[idx].intVal / 1000000,
		})
	}
	return res, nil
}

type snmpVal struct {
	oid    []int
	strVal string
	intVal int64
}

func snmpGetSingle(conn net.Conn, ctx context.Context, community string, oid []int) (snmpVal, error) {
	return snmpExchange(conn, ctx, 0xA0, community, oid)
}

func snmpWalkSubtree(conn net.Conn, ctx context.Context, community string, base []int, maxRows int) map[int]snmpVal {
	out := make(map[int]snmpVal)
	curOID := append([]int(nil), base...)
	for i := 0; i < maxRows; i++ {
		val, err := snmpExchange(conn, ctx, 0xA1, community, curOID)
		if err != nil || !oidHasPrefix(val.oid, base) {
			break
		}
		if len(val.oid) > len(base) {
			ifIdx := val.oid[len(val.oid)-1]
			out[ifIdx] = val
		}
		if oidEqual(curOID, val.oid) {
			break
		}
		curOID = val.oid
	}
	return out
}

func snmpExchange(conn net.Conn, ctx context.Context, pduTag byte, community string, oid []int) (snmpVal, error) {
	reqID := rand.Int31() & 0x7fffffff
	pkt := encodeSNMPRequest(reqID, pduTag, community, oid)

	deadline := time.Now().Add(1500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	if _, err := conn.Write(pkt); err != nil {
		return snmpVal{}, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return snmpVal{}, err
	}
	return ParseSNMPResponse(buf[:n])
}

func encodeSNMPRequest(reqID int32, pduTag byte, community string, oid []int) []byte {
	oidBytes := encodeOID(oid)
	varbind := encodeTLV(0x30, append(encodeTLV(0x06, oidBytes), 0x05, 0x00))
	vbList := encodeTLV(0x30, varbind)

	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(int64(reqID)))...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-status: 0
	pduBody = append(pduBody, 0x02, 0x01, 0x00) // error-index: 0
	pduBody = append(pduBody, vbList...)
	pdu := encodeTLV(pduTag, pduBody)

	var msgBody []byte
	msgBody = append(msgBody, 0x02, 0x01, 0x01) // SNMPv2c = 1
	msgBody = append(msgBody, encodeTLV(0x04, []byte(community))...)
	msgBody = append(msgBody, pdu...)
	return encodeTLV(0x30, msgBody)
}

// ParseSNMPResponse decodes a single-varbind SNMPv2c GetResponse BER packet.
func ParseSNMPResponse(pkt []byte) (snmpVal, error) {
	tag, body, _, err := readTLV(pkt)
	if err != nil || tag != 0x30 {
		return snmpVal{}, errors.New("invalid snmp sequence")
	}
	// skip version + community
	_, _, rest, err := readTLV(body)
	if err != nil {
		return snmpVal{}, err
	}
	_, _, rest, err = readTLV(rest)
	if err != nil {
		return snmpVal{}, err
	}
	pduTag, pduBody, _, err := readTLV(rest)
	if err != nil || pduTag != 0xA2 {
		return snmpVal{}, errors.New("expected GetResponse PDU")
	}
	// reqID, errStatus, errIndex, varbindList
	_, _, rest, err = readTLV(pduBody)
	if err != nil {
		return snmpVal{}, err
	}
	_, errStatBytes, rest, err := readTLV(rest)
	if err != nil {
		return snmpVal{}, err
	}
	if decodeInt(errStatBytes) != 0 {
		return snmpVal{}, fmt.Errorf("snmp agent error status %d", decodeInt(errStatBytes))
	}
	_, _, rest, err = readTLV(rest)
	if err != nil {
		return snmpVal{}, err
	}
	_, vbList, _, err := readTLV(rest)
	if err != nil {
		return snmpVal{}, err
	}
	_, firstVB, _, err := readTLV(vbList)
	if err != nil {
		return snmpVal{}, err
	}
	oidTag, oidRaw, valBytes, err := readTLV(firstVB)
	if err != nil || oidTag != 0x06 {
		return snmpVal{}, errors.New("missing varbind OID")
	}
	valTag, valBody, _, err := readTLV(valBytes)
	if err != nil {
		return snmpVal{}, err
	}
	if valTag == 0x80 || valTag == 0x81 || valTag == 0x82 {
		return snmpVal{}, errors.New("snmp noSuchObject/endOfMibView")
	}

	res := snmpVal{oid: decodeOID(oidRaw)}
	switch valTag {
	case 0x04: // OCTET STRING
		res.strVal = strings.TrimSpace(string(valBody))
	case 0x02, 0x41, 0x42, 0x43: // INTEGER, Counter32, Gauge32, TimeTicks
		res.intVal = decodeInt(valBody)
		res.strVal = strconv.FormatInt(res.intVal, 10)
	}
	return res, nil
}

func encodeTLV(tag byte, val []byte) []byte {
	out := []byte{tag}
	l := len(val)
	if l < 128 {
		out = append(out, byte(l))
	} else {
		var lenBytes []byte
		for v := l; v > 0; v >>= 8 {
			lenBytes = append([]byte{byte(v & 0xff)}, lenBytes...)
		}
		out = append(out, byte(0x80|len(lenBytes)))
		out = append(out, lenBytes...)
	}
	return append(out, val...)
}

func readTLV(b []byte) (byte, []byte, []byte, error) {
	if len(b) < 2 {
		return 0, nil, nil, errors.New("truncated TLV")
	}
	tag := b[0]
	lByte := int(b[1])
	pos := 2
	length := 0
	if lByte < 128 {
		length = lByte
	} else {
		numOctets := lByte & 0x7f
		if numOctets == 0 || pos+numOctets > len(b) {
			return 0, nil, nil, errors.New("invalid BER length")
		}
		for i := 0; i < numOctets; i++ {
			length = (length << 8) | int(b[pos+i])
		}
		pos += numOctets
	}
	if pos+length > len(b) {
		return 0, nil, nil, errors.New("TLV exceeds packet")
	}
	return tag, b[pos : pos+length], b[pos+length:], nil
}

func encodeInt(v int64) []byte {
	var buf [8]byte
	i := 8
	for {
		i--
		buf[i] = byte(v & 0xff)
		v >>= 8
		if v == 0 && (buf[i]&0x80) == 0 {
			break
		}
	}
	return buf[i:]
}

func decodeInt(b []byte) int64 {
	var v int64
	for _, x := range b {
		v = (v << 8) | int64(x)
	}
	return v
}

func encodeOID(oid []int) []byte {
	if len(oid) < 2 {
		return nil
	}
	out := []byte{byte(oid[0]*40 + oid[1])}
	for _, sub := range oid[2:] {
		if sub < 128 {
			out = append(out, byte(sub))
			continue
		}
		var enc []byte
		for v := sub; v > 0; v >>= 7 {
			enc = append([]byte{byte(v & 0x7f)}, enc...)
		}
		for i := 0; i < len(enc)-1; i++ {
			enc[i] |= 0x80
		}
		out = append(out, enc...)
	}
	return out
}

func decodeOID(b []byte) []int {
	if len(b) == 0 {
		return nil
	}
	out := []int{int(b[0] / 40), int(b[0] % 40)}
	cur := 0
	for _, x := range b[1:] {
		cur = (cur << 7) | int(x&0x7f)
		if (x & 0x80) == 0 {
			out = append(out, cur)
			cur = 0
		}
	}
	return out
}

func oidHasPrefix(oid, prefix []int) bool {
	if len(oid) < len(prefix) {
		return false
	}
	for i := range prefix {
		if oid[i] != prefix[i] {
			return false
		}
	}
	return true
}

func oidEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
