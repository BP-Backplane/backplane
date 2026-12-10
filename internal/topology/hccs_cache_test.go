package topology

import (
	"testing"
	"time"
)

func TestNPUTopoCacheRoundTrip(t *testing.T) {
	links, aff, ok := getCachedNPUTopo()
	if ok || links != nil || aff != nil {
		t.Fatalf("expected cold cache miss, got %+v %+v %v", links, aff, ok)
	}

	setCachedNPUTopo(
		[]GPUTopoLink{{Vendor: "huawei", FromIndex: 0, ToIndex: 1, LinkType: "HCCS"}},
		map[int]string{0: "144-167"},
	)
	links, aff, ok = getCachedNPUTopo()
	if !ok || len(links) != 1 || links[0].LinkType != "HCCS" || aff[0] != "144-167" {
		t.Fatalf("expected cache hit, got %+v %+v %v", links, aff, ok)
	}
	// Mutating the returned copy must not corrupt the cache.
	links[0].LinkType = "mutated"
	links2, _, _ := getCachedNPUTopo()
	if links2[0].LinkType != "HCCS" {
		t.Fatalf("cache leaked through returned slice")
	}

	// Expired entries must miss.
	npuTopoCacheMu.Lock()
	npuTopoCacheAt = time.Now().Add(-npuTopoCacheTTL - time.Second)
	npuTopoCacheMu.Unlock()
	if _, _, ok := getCachedNPUTopo(); ok {
		t.Fatalf("expected cache miss after TTL expiry")
	}
}
