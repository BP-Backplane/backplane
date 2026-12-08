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

func TestRAIDBatchCEdgeCases(t *testing.T) {
	// 1. mdstat with (auto-read-only) modifier & faulty member
	roMdstat := "md1 : active (auto-read-only) raid1 sda1[0] sdb1[1](F)\n      1048576 blocks super 1.2 [2/1] [U_]\n"
	mds := ParseMdstat(roMdstat)
	if len(mds) != 1 || mds[0].Level != "raid1" || mds[0].Members[1].Device != "/dev/sdb1" || mds[0].Members[1].State != "faulty" {
		t.Fatalf("unexpected (auto-read-only) mdstat parse: %+v", mds)
	}

	// 2. mdadm --detail with removed slot + empty Rebuild Status (must not panic or drop slot)
	det := `/dev/md1:
        Raid Level : raid1
      Raid Devices : 2
     Total Devices : 1
             State : clean, degraded
    Rebuild Status :
    Number   Major   Minor   RaidDevice State
       0       8       17        0      active sync   /dev/sdb1
       -       0        0        1      removed
`
	dArr := ParseMdadmDetail("/dev/md1", det)
	if len(dArr.Members) != 2 || dArr.Members[1].State != "removed" || dArr.Members[1].Slot != "1" {
		t.Fatalf("expected removed member kept safely, got %+v", dArr.Members)
	}

	// 3. ZFS spares (AVAIL) and logs (mirror-1) must not mark failed or overwrite raidz2 level
	zpool := ParseZpoolList("data\t40T\t10T\t30T\tONLINE\n")[0]
	EnrichZpoolStatus(&zpool, `  pool: data
 state: ONLINE
config:

	NAME        STATE     READ WRITE CKSUM
	data        ONLINE       0     0     0
	  raidz2-0  ONLINE       0     0     0
	    sda     ONLINE       0     0     0
	    sdb     ONLINE       0     0     0
	logs
	  mirror-1  ONLINE       0     0     0
	    nvme0n1 ONLINE       0     0     0
	    nvme1n1 ONLINE       0     0     0
	spares
	  sdc       AVAIL
`)
	if zpool.Level != "raidz2" || zpool.FailedDisks != 0 || zpool.SpareDisks != 1 || zpool.TotalDisks != 4 {
		t.Fatalf("unexpected zfs spares/logs parse: %+v", zpool)
	}

	// 4. StorCLI `/cALL/vall show all J` with PDs for VD 0
	storAll := []byte(`{"Controllers":[{"Response Data":{
		"Controller":0,
		"Product Name":"MegaRAID 9560",
		"/c0/v0":[{"DG/VD":"0/0","TYPE":"RAID6","State":"Optl","Size":"10.9 TB","Name":"DATA"}],
		"VD0 Properties":{"Strip Size":"256 KB"},
		"PDs for VD 0":[{"EID:Slt":"252:0","State":"Onln","Size":"3.6 TB","Intf":"SAS","Med":"HDD","Model":"ST4000NM0023"},{"EID:Slt":"252:1","State":"Offln","Size":"3.6 TB","Intf":"SAS","Med":"HDD","Model":"ST4000NM0023"}]
	}}]}`)
	sc := ParseStorCLIJSON(storAll)
	if len(sc) != 1 || len(sc[0].Members) != 2 || sc[0].ChunkSize != "256 KB" || sc[0].ActiveDisks != 1 || sc[0].FailedDisks != 1 {
		t.Fatalf("unexpected storcli show all parse: %+v", sc)
	}

	// 5. Btrfs multi-device & LVM dm-raid (ignoring plain linear/thin-pool LVs)
	btrfs := ParseBtrfsFilesystemShow(`Label: 'fastpool'  uuid: 1111-2222
	Total devices 2 FS bytes used 10.00GiB
	devid    1 size 100.00GiB used 12.00GiB path /dev/nvme0n1
	devid    2 size 100.00GiB used 12.00GiB path /dev/nvme1n1

Label: none  uuid: 3333-4444
	Total devices 1 FS bytes used 1.00GiB
	devid    1 size 50.00GiB used 2.00GiB path /dev/sda1
`)
	if len(btrfs) != 1 || btrfs[0].Name != "fastpool" || len(btrfs[0].Members) != 2 {
		t.Fatalf("unexpected btrfs RAID parse: %+v", btrfs)
	}
	lvs := ParseLVSRaidOutput("pve|data|thin-pool|1000000000|twi-aotz--|/dev/sda3(0)\nvg0|lvraid|raid1|107374182400|rwi-aor---|lvraid_rimage_0(0)\nvg0|lvraid|raid1|107374182400|rwi-aor---|/dev/sdb(0),/dev/sdc(0)\n")
	if len(lvs) != 1 || lvs[0].Level != "raid1" || len(lvs[0].Members) != 2 {
		t.Fatalf("unexpected lvs dm-raid parse: %+v", lvs)
	}
}
