package topology

import (
	"context"
	"net"
	"strings"
	"testing"
)

// buildGetResponse assembles a minimal SNMPv2c GetResponse packet with the given varbinds.
func buildGetResponse(t *testing.T, reqID int32, errStatus byte, varbinds []struct {
	oid []int
	tag byte
	val []byte
}) []byte {
	t.Helper()
	var vbList []byte
	for _, vb := range varbinds {
		body := append(encodeTLV(0x06, encodeOID(vb.oid)), encodeTLV(vb.tag, vb.val)...)
		vbList = append(vbList, encodeTLV(0x30, body)...)
	}
	vbList = encodeTLV(0x30, vbList)
	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(int64(reqID)))...)
	pduBody = append(pduBody, 0x02, 0x01, errStatus, 0x02, 0x01, 0x00)
	pduBody = append(pduBody, vbList...)
	pdu := encodeTLV(0xA2, pduBody)
	var msgBody []byte
	msgBody = append(msgBody, 0x02, 0x01, 0x01)
	msgBody = append(msgBody, encodeTLV(0x04, []byte("public"))...)
	msgBody = append(msgBody, pdu...)
	return encodeTLV(0x30, msgBody)
}

func TestSNMPRequestEncodingShape(t *testing.T) {
	// Request encoders must produce parseable 0x30 SEQUENCE wrappers with the right PDU tags.
	req := encodeSNMPRequest(7, 0xA0, "public", []int{1, 3, 6, 1, 2, 1, 1, 1, 0})
	tag, body, rest, err := readTLV(req)
	if err != nil || tag != 0x30 || len(rest) != 0 {
		t.Fatalf("unexpected request envelope: err=%v tag=%#x", err, tag)
	}
	_, _, body, err = readTLV(body) // version
	if err != nil {
		t.Fatal(err)
	}
	_, _, body, err = readTLV(body) // community
	if err != nil {
		t.Fatal(err)
	}
	pduTag, _, _, err := readTLV(body)
	if err != nil || pduTag != 0xA0 {
		t.Fatalf("expected GetRequest PDU 0xA0, got %#x (err %v)", pduTag, err)
	}

	bulk := encodeSNMPBulkRequest(9, "public", []int{1, 3, 6, 1, 2, 1, 2, 2, 1}, 10)
	_, body, _, err = readTLV(bulk)
	if err != nil {
		t.Fatal(err)
	}
	_, _, body, _ = readTLV(body)
	_, _, body, _ = readTLV(body)
	pduTag, _, _, err = readTLV(body)
	if err != nil || pduTag != 0xA5 {
		t.Fatalf("expected GetBulk PDU 0xA5, got %#x (err %v)", pduTag, err)
	}
}

func TestParseSNMPResponseAllErrors(t *testing.T) {
	if _, err := ParseSNMPResponseAll([]byte{0x31, 0x01, 0x00}); err == nil {
		t.Fatalf("expected error for non-SEQUENCE top-level")
	}
	// GetResponse with error-status != 0 must fail.
	errPkt := buildGetResponse(t, 1, 2, nil)
	if _, err := ParseSNMPResponseAll(errPkt); err == nil {
		t.Fatalf("expected error-status failure")
	}
	// Empty varbind list -> noSuchObject from ParseSNMPResponse.
	emptyPkt := buildGetResponse(t, 1, 0, nil)
	if _, err := ParseSNMPResponse(emptyPkt); err == nil {
		t.Fatalf("expected noSuchObject error")
	}
	// noSuchInstance / endOfMibView sentinels terminate decoding gracefully.
	vb := encodeTLV(0x30, append(encodeTLV(0x06, encodeOID([]int{1, 3, 6, 1, 2, 1, 1, 1, 0})), 0x80, 0x00))
	vbList := encodeTLV(0x30, vb)
	var pduBody []byte
	pduBody = append(pduBody, encodeTLV(0x02, encodeInt(1))...)
	pduBody = append(pduBody, 0x02, 0x01, 0x00, 0x02, 0x01, 0x00)
	pduBody = append(pduBody, vbList...)
	pkt := encodeTLV(0x30, append(append([]byte{0x02, 0x01, 0x01}, encodeTLV(0x04, []byte("public"))...), encodeTLV(0xA2, pduBody)...))
	vals, err := ParseSNMPResponseAll(pkt)
	if err != nil || len(vals) != 0 {
		t.Fatalf("expected graceful empty decode, got %+v err=%v", vals, err)
	}
}

func TestParseSNMPResponseAllCounters(t *testing.T) {
	pkt := buildGetResponse(t, 5, 0, []struct {
		oid []int
		tag byte
		val []byte
	}{
		{oid: []int{1, 3, 6, 1, 2, 1, 1, 3, 0}, tag: 0x04, val: []byte(" Linux host \n")},
		{oid: []int{1, 3, 6, 1, 2, 1, 2, 2, 1, 1}, tag: 0x02, val: encodeInt(22)},
		{oid: []int{1, 3, 6, 1, 2, 1, 31, 1, 1, 1, 1}, tag: 0x41, val: encodeInt(1234567)},
	})
	vals, err := ParseSNMPResponseAll(pkt)
	if err != nil || len(vals) != 3 {
		t.Fatalf("expected 3 varbinds, got %+v err=%v", vals, err)
	}
	if vals[0].strVal != "Linux host" {
		t.Fatalf("expected trimmed octet string, got %q", vals[0].strVal)
	}
	if vals[1].intVal != 22 || vals[1].strVal != "22" {
		t.Fatalf("unexpected integer varbind: %+v", vals[1])
	}
	if vals[2].intVal != 1234567 {
		t.Fatalf("unexpected Counter32 varbind: %+v", vals[2])
	}
}

func TestSNMPExchangeOverPipe(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	resp := buildGetResponse(t, 0, 0, []struct {
		oid []int
		tag byte
		val []byte
	}{
		{oid: []int{1, 3, 6, 1, 2, 1, 1, 5, 0}, tag: 0x04, val: []byte("sw-01")},
	})
	go func() {
		buf := make([]byte, 4096)
		if n, err := server.Read(buf); err == nil && n > 0 {
			_, _ = server.Write(resp)
		}
		_ = server.Close()
	}()

	val, err := snmpExchange(client, context.Background(), 0xA0, "public", []int{1, 3, 6, 1, 2, 1, 1, 5, 0})
	if err != nil {
		t.Fatalf("snmpExchange error: %v", err)
	}
	if val.strVal != "sw-01" || !oidEqual(val.oid, []int{1, 3, 6, 1, 2, 1, 1, 5, 0}) {
		t.Fatalf("unexpected value: %+v", val)
	}

	// Single-shot Get helper reuses the same exchange path.
	client2, server2 := net.Pipe()
	defer func() { _ = client2.Close() }()
	defer func() { _ = server2.Close() }()
	go func() {
		buf := make([]byte, 4096)
		if n, err := server2.Read(buf); err == nil && n > 0 {
			_, _ = server2.Write(resp)
		}
		_ = server2.Close()
	}()
	val2, err := snmpGetSingle(client2, context.Background(), "public", []int{1, 3, 6, 1, 2, 1, 1, 5, 0})
	if err != nil || val2.strVal != "sw-01" {
		t.Fatalf("snmpGetSingle unexpected: %+v err=%v", val2, err)
	}
}

func TestSNMPWalkSubtreeOverPipe(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()

	base := []int{1, 3, 6, 1, 2, 1, 2, 2, 1}
	mkResp := func(oids ...[]int) []byte {
		var vbs []struct {
			oid []int
			tag byte
			val []byte
		}
		for _, o := range oids {
			vbs = append(vbs, struct {
				oid []int
				tag byte
				val []byte
			}{oid: o, tag: 0x02, val: encodeInt(1)})
		}
		return buildGetResponse(t, 0, 0, vbs)
	}
	first := mkResp(
		append(append([]int(nil), base...), 1),
		append(append([]int(nil), base...), 2),
	)
	// After serving the first bulk response the server goes silent-closed, forcing the
	// GetNext fallback path and eventual loop exit.
	go func() {
		buf := make([]byte, 8192)
		if n, err := server.Read(buf); err == nil && n > 0 {
			_, _ = server.Write(first)
		}
		_ = server.Close()
	}()

	got := snmpWalkSubtree(client, context.Background(), "public", base, 10)
	if len(got) != 2 {
		t.Fatalf("expected 2 walked rows, got %+v", got)
	}
	if _, ok := got[1]; !ok {
		t.Fatalf("expected row keyed by last sub-oid 1: %+v", got)
	}
	if _, ok := got[2]; !ok {
		t.Fatalf("expected row keyed by last sub-oid 2: %+v", got)
	}
}

func TestProbeSNMPv2cRejectsEmptyTarget(t *testing.T) {
	if _, err := ProbeSNMPv2c(context.Background(), "  ", ""); err == nil {
		t.Fatalf("expected error for empty target")
	} else if !strings.Contains(err.Error(), "IP") {
		t.Fatalf("unexpected error: %v", err)
	}
}
