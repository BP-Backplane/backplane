package topology

import (
	"testing"
)

func TestStorclipdStateLabel(t *testing.T) {
	cases := map[string]string{
		"Onln":   "Online",
		" onln ": "Online",
		"DHS":    "Hot Spare",
		"ghs":    "Hot Spare",
		"Offln":  "Offline",
		"Failed": "Failed",
		"bad":    "Failed",
		"UBAd":   "Failed",
		"Rbld":   "Rebuild",
		"GCrst":  "GCrst",
		"":       "",
	}
	for in, want := range cases {
		if got := storcliPDStateLabel(in); got != want {
			t.Fatalf("storcliPDStateLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStringValHelpers(t *testing.T) {
	if stringVal(nil) != "" {
		t.Fatalf("expected empty for nil")
	}
	if stringVal("  padded  ") != "padded" {
		t.Fatalf("expected trimmed string")
	}
	if stringVal(42) != "42" {
		t.Fatalf("expected formatted number, got %q", stringVal(42))
	}
}

func TestFormatHumanBytes(t *testing.T) {
	cases := []struct {
		b    uint64
		want string
	}{
		{0, ""},
		{512, "512.00 B"},
		{2048, "2.00 KiB"},
		{5 * 1024 * 1024 * 1024, "5.00 GiB"},
		{3 * 1024 * 1024 * 1024 * 1024, "3.00 TiB"},
	}
	for _, tc := range cases {
		if got := formatHumanBytes(tc.b); got != tc.want {
			t.Fatalf("formatHumanBytes(%d) = %q, want %q", tc.b, got, tc.want)
		}
	}
}

func TestParseMdstatMultiArrayAndSpare(t *testing.T) {
	out := `Personalities :
md0 : active raid5 sdd[1] sde[2] sdg[4] sdf[3](F) sdh[5] sdc[0]
      4687800320 blocks super 1.2 level 5, 512k chunk, algorithm 2 [6/5] [UUUU_U]

md1 : active raid1 sdb1[1](S) sda1[0]
      1048576 blocks super 1.2 [2/2] [UU]
`
	arrays := ParseMdstat(out)
	if len(arrays) != 2 {
		t.Fatalf("expected 2 arrays, got %+v", arrays)
	}
	md0 := arrays[0]
	if md0.Device != "/dev/md0" || md0.TotalDisks != 6 || md0.Members[3].Device != "/dev/sdf" || md0.Members[3].State != "faulty" {
		t.Fatalf("unexpected md0: %+v", md0)
	}
	md1 := arrays[1]
	if md1.Members[0].State != "spare" || md1.TotalDisks != 2 {
		t.Fatalf("unexpected md1 spare handling: %+v", md1)
	}
}

func TestParseMdadmDetailRebuildStatus(t *testing.T) {
	out := `/dev/md0:
        Raid Level : raid5
      Raid Devices : 3
             State : clean, degraded, recovering
     Spare Devices : 1
    Rebuild Status : 42.1% (900/2000)

    Number   Major   Minor   RaidDevice State
       0       8       32        0      active sync   /dev/sdc
`
	arr := ParseMdadmDetail("/dev/md0", out)
	if arr.SyncAction != "rebuild" || arr.SyncProgress != 42.1 {
		t.Fatalf("unexpected rebuild status: %+v", arr)
	}
	if arr.SpareDisks != 1 || arr.TotalDisks != 3 {
		t.Fatalf("unexpected disk counts: %+v", arr)
	}
}

func TestEnrichZpoolStatusSparesAndFailures(t *testing.T) {
	arr := ParseZpoolList("tank\t14.5T\t3.2T\t11.3T\tONLINE\n")[0]
	status := `  pool: tank
 state: ONLINE
config:

	NAME        STATE     READ WRITE CKSUM
	tank        ONLINE       0     0     0
	  raidz1-0  ONLINE       0     0     0
	    sda     ONLINE       0     0     0
	    sdb     DEGRADED     0     0     0
	special
	  mirror-2  ONLINE       0     0     0
	    nvme0   ONLINE       0     0     0
	spares
	  sdc       INUSE
	  sdd       UNAVAIL
`
	EnrichZpoolStatus(&arr, status)
	if arr.Level != "raidz1" {
		t.Fatalf("expected raidz1 level, got %q", arr.Level)
	}
	if arr.TotalDisks != 3 || arr.ActiveDisks != 2 || arr.FailedDisks != 2 {
		t.Fatalf("unexpected counts: %+v", arr)
	}
	if arr.SpareDisks != 1 {
		t.Fatalf("expected 1 spare, got %+v", arr)
	}
}

func TestParseLVSRaidOutputStates(t *testing.T) {
	out := "vg0|lvdeg|raid1|107374182400|rwi-aor-p--|/dev/sdb(0)\n" +
		"vg0|lvinact|raid1|107374182400|rwi--or---|/dev/sdc(0)\n" +
		"vg0|lvplain|linear|107374182400|rwi-aor---|/dev/sdd(0)\n"
	arrays := ParseLVSRaidOutput(out)
	if len(arrays) != 2 {
		t.Fatalf("expected 2 raid LVs, got %+v", arrays)
	}
	if arrays[0].State != "degraded" {
		t.Fatalf("expected degraded state, got %q", arrays[0].State)
	}
	if arrays[1].State != "inactive" {
		t.Fatalf("expected inactive state, got %q", arrays[1].State)
	}
	if arrays[0].SizeText == "" {
		t.Fatalf("expected size text")
	}
}
