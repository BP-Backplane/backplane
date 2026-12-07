package topology

import "testing"

func TestParseMdstatAndMdadmDetail(t *testing.T) {
	mdstat := `Personalities : [raid0] [raid1] [raid5] [raid6]
md0 : active raid5 sdd[1] sde[2] sdg[4] sdf[3] sdh[5] sdc[0]
      4687800320 blocks super 1.2 level 5, 512k chunk, algorithm 2 [6/6] [UUUUUU]
      [===>.................]  recovery = 18.4% (172531200/937560064) finish=42.1min speed=302840K/sec

unused devices: <none>`

	base := ParseMdstat(mdstat)
	if len(base) != 1 || base[0].Device != "/dev/md0" || base[0].Level != "raid5" || base[0].SyncAction != "recovery" || base[0].SyncProgress != 18.4 {
		t.Fatalf("unexpected mdstat parse: %+v", base)
	}

	detail := `/dev/md0:
        Raid Level : raid5
        Array Size : 4687800320 (4.37 TiB 4.80 TB)
      Raid Devices : 6
     Total Devices : 6
             State : clean, degraded, recovering
    Active Devices : 5
   Working Devices : 6
    Failed Devices : 0
     Spare Devices : 1
            Layout : left-symmetric
        Chunk Size : 512K
              Name : host3:ssd-raid5  (local to host host3)
              UUID : d89d39ab:81bfaad7:963f401f:ab6c5740

    Number   Major   Minor   RaidDevice State
       0       8       32        0      active sync   /dev/sdc
       1       8       48        1      spare rebuilding   /dev/sdd`

	arr := ParseMdadmDetail("/dev/md0", detail)
	if arr.Name != "host3:ssd-raid5" || arr.SizeText != "4.37 TiB" || arr.ChunkSize != "512K" || arr.TotalDisks != 6 || len(arr.Members) != 2 {
		t.Fatalf("unexpected mdadm detail: %+v", arr)
	}
}

func TestParseZpoolAndStorCLI(t *testing.T) {
	pools := ParseZpoolList("tank\t14.5T\t3.2T\t11.3T\tONLINE\n")
	if len(pools) != 1 || pools[0].Name != "tank" || pools[0].State != "ONLINE" {
		t.Fatalf("unexpected zpool list: %+v", pools)
	}
	status := `  pool: tank
 state: ONLINE
config:

	NAME        STATE     READ WRITE CKSUM
	tank        ONLINE       0     0     0
	  raidz1-0  ONLINE       0     0     0
	    sda     ONLINE       0     0     0
	    sdb     ONLINE       0     0     0
	    sdc     ONLINE       0     0     0

errors: No known data errors`
	EnrichZpoolStatus(&pools[0], status)
	if pools[0].Level != "raidz1" || pools[0].TotalDisks != 3 || pools[0].ActiveDisks != 3 {
		t.Fatalf("unexpected zpool status: %+v", pools[0])
	}

	storJSON := []byte(`{"Controllers":[{"Response Data":{"Controller":0,"Product Name":"PERC H740P","VD LIST":[{"DG/VD":"0/0","TYPE":"RAID10","State":"Optl","Size":"3.274 TB","Name":"OS"}]}}]}`)
	hw := ParseStorCLIJSON(storJSON)
	if len(hw) != 1 || hw[0].Level != "RAID10" || hw[0].Name != "OS" {
		t.Fatalf("unexpected storcli parse: %+v", hw)
	}
}
