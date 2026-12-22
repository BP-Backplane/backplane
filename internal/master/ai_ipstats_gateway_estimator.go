package master

import (
	"sort"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

type aiGatewayLegacyRecentItem struct {
	ip             string
	fp, fpPre, fp1 string
	d              aiIPBucketCounts
	at             int64
}

type aiGatewayLegacyCIPItem struct {
	ip  string
	cur aiIPBucketCounts
}

// dedupGatewayFingerprintLocked checks V2, pre-status V2, and legacy V1
// fingerprint sets under s.mu, refreshing seen timestamps and consuming V1 hits.
func (s *aiIPStatsStore) dedupGatewayFingerprintLocked(fp, fpPreStatus, fpLegacy string, nowUnix int64) (dup bool) {
	if _, ok := s.gatewaySeen[fp]; ok {
		s.gatewaySeen[fp] = nowUnix
		s.dirty = true
		return true
	}
	if fpPreStatus != "" && fpPreStatus != fp {
		if _, ok := s.gatewaySeen[fpPreStatus]; ok {
			s.gatewaySeen[fpPreStatus] = nowUnix
			s.gatewaySeen[fp] = nowUnix
			s.dirty = true
			return true
		}
	}
	if fpLegacy != "" && fpLegacy != fp {
		if _, ok := s.gatewaySeenV1[fpLegacy]; ok {
			delete(s.gatewaySeenV1, fpLegacy)
			s.gatewaySeen[fp] = nowUnix
			return true
		}
	}
	return false
}

// advanceGatewayBaselineLocked advances the aggregate fallback baseline
// (active HW > evicted baseline > fresh seed from series lifetime) when
// precise or recent-only observations are accepted without boundary reconciliation.
func (s *aiIPStatsStore) advanceGatewayBaselineLocked(hwKey string, d aiIPBucketCounts, se *aiIPSeries, nowUnix int64) {
	if hw, ok := s.gwHighWater[hwKey]; ok {
		hw.Counts.Requests += d.Requests
		hw.Counts.Errors += d.Errors
		hw.Counts.PromptTokens += d.PromptTokens
		hw.Counts.CompletionTokens += d.CompletionTokens
		hw.UpdatedAt = nowUnix
		s.gwHighWater[hwKey] = hw
		return
	}
	if bl, ok := s.gwEvictedBaseline[hwKey]; ok {
		bl.Counts.Requests += d.Requests
		bl.Counts.Errors += d.Errors
		bl.Counts.PromptTokens += d.PromptTokens
		bl.Counts.CompletionTokens += d.CompletionTokens
		bl.UpdatedAt = nowUnix
		s.gwEvictedBaseline[hwKey] = bl
		return
	}
	s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
		Counts: aiIPBucketCounts{
			Requests: se.Requests, Errors: se.Errors,
			PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
		},
		UpdatedAt: nowUnix,
	}
	se.GwPreciseLostBaseline = false
}

func (s *aiIPStatsStore) convertLostBaselinesLocked(nodeID, serviceID string, cips []aiGatewayLegacyCIPItem, recents []aiGatewayLegacyRecentItem, nowUnix int64) map[string]bool {
	lostConservative := make(map[string]bool)
	recentsByIP := make(map[string]bool, len(recents))
	prepassIPs := make([]string, 0, len(cips)+len(recents))
	prepassSeen := make(map[string]bool, len(cips)+len(recents))
	for _, c := range cips {
		if !prepassSeen[c.ip] {
			prepassSeen[c.ip] = true
			prepassIPs = append(prepassIPs, c.ip)
		}
	}
	for _, r := range recents {
		recentsByIP[r.ip] = true
		if !prepassSeen[r.ip] {
			prepassSeen[r.ip] = true
			prepassIPs = append(prepassIPs, r.ip)
		}
	}
	for _, ip := range prepassIPs {
		gse := s.data[aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: ip}]
		if gse == nil || (!gse.GwBaselineLost && !gse.GwPreciseLostBaseline) {
			continue
		}
		hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + ip
		_, hasHW := s.gwHighWater[hwKey]
		_, hasBL := s.gwEvictedBaseline[hwKey]
		hadBaselineLost := gse.GwBaselineLost
		gse.GwBaselineLost = false
		gse.GwPreciseLostBaseline = false
		if hasHW || hasBL {
			continue
		}
		lostConservative[hwKey] = true
		if recentsByIP[ip] {
			s.gwEvictedBaseline[hwKey] = aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests: gse.Requests, Errors: gse.Errors,
					PromptTokens: gse.PromptTokens, CompletionTokens: gse.CompletionTokens,
				},
				UpdatedAt: nowUnix,
			}
		}
		if hadBaselineLost && len(s.gwAggBoundary[hwKey]) == 0 && gse.Requests > 0 {
			createdAt := gse.LastSeen
			if createdAt <= 0 {
				createdAt = nowUnix
			}
			s.gwAggBoundary[hwKey] = []aiGatewayAggBoundaryEntry{{
				Count: gse.Requests, CreatedAt: createdAt, LegacyCountOnly: true,
			}}
			gse.GwLegacyAggregate = true
		}
	}
	return lostConservative
}

func (s *aiIPStatsStore) ingestGatewayRecentLocked(nodeID, serviceID string, recents []aiGatewayLegacyRecentItem, cipsByIP map[string]bool, now time.Time, nowUnix int64) (covered map[string]*aiGatewayRecentAcc, acceptedReqs int, changed bool) {
	covered = make(map[string]*aiGatewayRecentAcc)
	for _, r := range recents {
		if s.dedupGatewayFingerprintLocked(r.fp, r.fpPre, r.fp1, nowUnix) {
			continue
		}
		s.gatewaySeen[r.fp] = nowUnix
		key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: r.ip}
		se := s.seriesLocked(key, now)
		hwKey := aiStatsKey(nodeID, serviceID) + "|gw|" + r.ip
		reconciled, obsBucketSuppressed := s.reconcileAggBoundaryLocked(hwKey, se, r.d, r.at)
		if !reconciled {
			se.Requests += r.d.Requests
			se.Errors += r.d.Errors
			se.PromptTokens += r.d.PromptTokens
			se.CompletionTokens += r.d.CompletionTokens
		}
		if r.at > se.LastSeen {
			se.LastSeen = r.at
		}
		se.UpdatedAt = nowUnix
		se.Approximate = true
		if !obsBucketSuppressed {
			addBucket(se.Minute, minuteKey(r.at), r.d)
			addBucket(se.Hour, hourKey(r.at), r.d)
		}
		if !reconciled {
			acc := covered[r.ip]
			if acc == nil {
				acc = &aiGatewayRecentAcc{}
				covered[r.ip] = acc
			}
			acc.reqs += r.d.Requests
			acc.errs += r.d.Errors
			acc.pt += r.d.PromptTokens
			acc.ct += r.d.CompletionTokens
			if !cipsByIP[r.ip] {
				s.advanceGatewayBaselineLocked(hwKey, r.d, se, nowUnix)
			}
		}
		acceptedReqs += int(r.d.Requests)
		changed = true
	}
	return covered, acceptedReqs, changed
}

func (s *aiIPStatsStore) ingestGatewayAggregateLocked(nodeID, serviceID string, cips []aiGatewayLegacyCIPItem, covered map[string]*aiGatewayRecentAcc, lostConservative map[string]bool, now time.Time, nowUnix int64) (acceptedReqs int, changed bool) {
	hwBase := aiStatsKey(nodeID, serviceID) + "|gw"
	for _, c := range cips {
		hwKey := hwBase + "|" + c.ip
		prevEntry, hasHW := s.gwHighWater[hwKey]
		if !hasHW {
			if bl, ok := s.gwEvictedBaseline[hwKey]; ok {
				prevEntry = bl
			} else if lostConservative[hwKey] {
				prevEntry = aiGatewayHWEntry{Counts: c.cur, UpdatedAt: nowUnix}
			}
		}
		prev := prevEntry.Counts
		var d aiIPBucketCounts
		if c.cur.Requests == 0 && c.cur.Errors == 0 && c.cur.PromptTokens == 0 && c.cur.CompletionTokens == 0 {
			s.gwHighWater[hwKey] = aiGatewayHWEntry{UpdatedAt: nowUnix}
			delete(s.gwAggBoundary, hwKey)
			delete(s.gwEvictedBaseline, hwKey)
			changed = true
		} else {
			if c.cur.Requests >= prev.Requests {
				d.Requests = c.cur.Requests - prev.Requests
			}
			if c.cur.Errors >= prev.Errors {
				d.Errors = c.cur.Errors - prev.Errors
			}
			if c.cur.PromptTokens >= prev.PromptTokens {
				d.PromptTokens = c.cur.PromptTokens - prev.PromptTokens
			}
			if c.cur.CompletionTokens >= prev.CompletionTokens {
				d.CompletionTokens = c.cur.CompletionTokens - prev.CompletionTokens
			}
			hwNext := aiGatewayHWEntry{
				Counts: aiIPBucketCounts{
					Requests:         maxU64(prev.Requests, c.cur.Requests),
					Errors:           maxU64(prev.Errors, c.cur.Errors),
					PromptTokens:     maxU64(prev.PromptTokens, c.cur.PromptTokens),
					CompletionTokens: maxU64(prev.CompletionTokens, c.cur.CompletionTokens),
				},
				UpdatedAt: nowUnix,
			}
			if hwNext != s.gwHighWater[hwKey] {
				changed = true
			}
			s.gwHighWater[hwKey] = hwNext
			delete(s.gwEvictedBaseline, hwKey)
			if cov := covered[c.ip]; cov != nil {
				d.Requests -= minU64(d.Requests, cov.reqs)
				d.Errors -= minU64(d.Errors, cov.errs)
				d.PromptTokens -= minU64(d.PromptTokens, cov.pt)
				d.CompletionTokens -= minU64(d.CompletionTokens, cov.ct)
			}
			if d.Requests > 0 || d.Errors > 0 || d.PromptTokens > 0 || d.CompletionTokens > 0 {
				s.appendGatewayAggBoundaryLocked(hwKey, d, nowUnix)
			}
		}
		if d.Requests == 0 && d.Errors == 0 && d.PromptTokens == 0 && d.CompletionTokens == 0 {
			continue
		}
		key := aiIPSeriesKey{NodeID: nodeID, ServiceID: serviceID, Source: protocol.AIIPSourceGateway, IP: c.ip}
		se := s.seriesLocked(key, now)
		se.Requests += d.Requests
		se.Errors += d.Errors
		se.PromptTokens += d.PromptTokens
		se.CompletionTokens += d.CompletionTokens
		if nowUnix > se.LastSeen {
			se.LastSeen = nowUnix
		}
		se.UpdatedAt = nowUnix
		se.Approximate = true
		se.GwLegacyAggregate = true
		addBucket(se.Minute, minuteKey(nowUnix), d)
		addBucket(se.Hour, hourKey(nowUnix), d)
		acceptedReqs += int(d.Requests)
		changed = true
	}
	return acceptedReqs, changed
}

func (s *aiIPStatsStore) appendGatewayAggBoundaryLocked(hwKey string, d aiIPBucketCounts, nowUnix int64) {
	q := s.gwAggBoundary[hwKey]
	mAt, hAt := minuteKey(nowUnix), hourKey(nowUnix)
	coalesced := false
	if n := len(q); n > 0 {
		last := &q[n-1]
		if !last.LegacyCountOnly && last.MinuteAt == mAt && last.HourAt == hAt {
			last.Count += d.Requests
			last.Errors += d.Errors
			last.PromptTokens += d.PromptTokens
			last.CompletionTokens += d.CompletionTokens
			last.CreatedAt = nowUnix
			coalesced = true
		}
	}
	if !coalesced {
		q = append(q, aiGatewayAggBoundaryEntry{
			Count: d.Requests, Errors: d.Errors,
			PromptTokens: d.PromptTokens, CompletionTokens: d.CompletionTokens,
			MinuteAt: mAt, HourAt: hAt, CreatedAt: nowUnix,
		})
	}
	for len(q) > aiGatewayAggBoundaryMaxEntries {
		q = q[1:]
		s.markSeriesApproximateLocked(hwKey)
	}
	s.gwAggBoundary[hwKey] = q
}

// trimOldestLocked deletes the oldest entries (sorted by ts asc, key asc) until
// over() returns false, invoking onEvict for each removed entry if non-nil.
func trimOldestLocked[V any](m map[string]V, ts func(V) int64, over func() bool, onEvict func(string, V)) {
	if !over() {
		return
	}
	type ent struct {
		key string
		t   int64
	}
	ents := make([]ent, 0, len(m))
	for k, v := range m {
		ents = append(ents, ent{k, ts(v)})
	}
	sort.Slice(ents, func(i, j int) bool {
		if ents[i].t != ents[j].t {
			return ents[i].t < ents[j].t
		}
		return ents[i].key < ents[j].key
	})
	for _, e := range ents {
		if !over() {
			break
		}
		v := m[e.key]
		delete(m, e.key)
		if onEvict != nil {
			onEvict(e.key, v)
		}
	}
}
