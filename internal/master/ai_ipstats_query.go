package master

import (
	"sort"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func (f aiIPQueryFilter) matches(k aiIPSeriesKey) bool {
	if f.Source != "" && k.Source != f.Source {
		return false
	}
	if f.NodeID != "" && k.NodeID != f.NodeID {
		return false
	}
	if f.ServiceID != "" && k.ServiceID != f.ServiceID {
		return false
	}
	if f.IP != "" && k.IP != f.IP {
		return false
	}
	return true
}

func (se *aiIPSeries) windowCounts(from, winSec int64) (c aiIPBucketCounts, partial bool) {
	if winSec <= 0 {
		return aiIPBucketCounts{
			Requests: se.Requests, Errors: se.Errors,
			PromptTokens: se.PromptTokens, CompletionTokens: se.CompletionTokens,
		}, false
	}
	buckets := se.Hour
	if winSec <= 86400 {
		buckets = se.Minute
	}
	for ts, b := range buckets {
		if ts >= from {
			c.Requests += b.Requests
			c.Errors += b.Errors
			c.PromptTokens += b.PromptTokens
			c.CompletionTokens += b.CompletionTokens
		}
	}
	partial = se.Legacy || se.Approximate || (se.Requests > 0 && len(se.Minute) == 0 && len(se.Hour) == 0)
	return c, partial
}

type aiIPQueryAgg struct {
	ip, source             string
	mixedSource            bool
	requests, errs, pt, ct uint64
	lastSeen               int64
	approximate            bool
}

func (a *aiIPQueryAgg) add(c aiIPBucketCounts, se *aiIPSeries, source string, trackMixed bool) {
	a.requests += c.Requests
	a.errs += c.Errors
	a.pt += c.PromptTokens
	a.ct += c.CompletionTokens
	if se.LastSeen > a.lastSeen {
		a.lastSeen = se.LastSeen
	}
	a.approximate = a.approximate || se.Approximate
	if trackMixed && !a.mixedSource {
		if a.source == "" {
			a.source = source
		} else if a.source != source {
			a.mixedSource = true
			a.source = ""
		}
	}
}

func (s *aiIPStatsStore) query(keep func(aiIPSeriesKey) bool, f aiIPQueryFilter, limit int) aiIPQueryResult {
	if s == nil {
		return aiIPQueryResult{}
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	byIP := make(map[string]*aiIPQueryAgg)
	type ipSourceKey struct{ ip, source string }
	byIPSource := make(map[ipSourceKey]*aiIPQueryAgg)
	partial := (f.Window != "" && f.Window != "all" && s.legacyLoad) || s.loadFailed

	winSec := aiIPWindowSeconds(f.Window)
	from := now.Unix() - winSec

	for k, se := range s.data {
		if keep != nil && !keep(k) {
			continue
		}
		if !f.matches(k) {
			continue
		}
		c, seriesPartial := se.windowCounts(from, winSec)
		if seriesPartial {
			partial = true
		}
		if c.Requests == 0 {
			continue
		}
		if f.GroupBy == "ip_source" {
			ak := ipSourceKey{ip: k.IP, source: k.Source}
			a, ok := byIPSource[ak]
			if !ok {
				a = &aiIPQueryAgg{ip: k.IP, source: k.Source}
				byIPSource[ak] = a
			}
			a.add(c, se, k.Source, false)
		} else {
			a, ok := byIP[k.IP]
			if !ok {
				a = &aiIPQueryAgg{ip: k.IP}
				byIP[k.IP] = a
			}
			a.add(c, se, k.Source, true)
		}
	}

	var out []aiIPQueryRow
	var total uint64
	ips := make(map[string]struct{})
	appendAgg := func(ip, source string, a *aiIPQueryAgg) {
		total += a.requests
		ips[ip] = struct{}{}
		out = append(out, aiIPQueryRow{
			AIIPStat: protocol.AIIPStat{
				IP: ip, Requests: a.requests, LastSeenUnix: a.lastSeen,
				Source: source, Errors: a.errs,
				PromptTokens: a.pt, CompletionTokens: a.ct, Approximate: a.approximate,
			},
		})
	}
	if f.GroupBy == "ip_source" {
		for ak, a := range byIPSource {
			appendAgg(a.ip, ak.source, a)
		}
	} else {
		for ip, a := range byIP {
			appendAgg(ip, a.source, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].IP != out[j].IP {
			return out[i].IP < out[j].IP
		}
		return out[i].Source < out[j].Source
	})
	res := aiIPQueryResult{
		Rows: out, TotalRows: len(out), TotalIPs: len(ips), TotalReqs: total, Partial: partial,
	}
	if limit > 0 && len(out) > limit {
		res.Rows = out[:limit]
		res.Truncated = true
	}
	return res
}
