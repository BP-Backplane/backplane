package master

func aiHistScaleFrac(v, frac float64) float64 {
	return max0f(v * frac)
}

func aiHistScaleFracI(v int, frac float64) int {
	return max0i(int(float64(v)*frac + 0.5))
}

// aiHistCoverageSpan computes the kept sample count and deterministic slot
// interval [sLo, sHi) for the portion of bucket eff falling outside [fLo, fHi)
// and inside [from, to). Returns early=true when uncovered durations degenerate
// and eff should be returned as-is.
func aiHistCoverageSpan(eff aiHistBucket, bT, dur, fLo, fHi, from, to int64) (kept int, sLo, sHi int64, early bool) {
	bEnd := bT + dur
	if eff.FirstTS != 0 && eff.LastTS != 0 && eff.FirstTS <= eff.LastTS {
		cum := func(x int64) int64 {
			if eff.LastTS == eff.FirstTS {
				if x <= eff.FirstTS {
					return 0
				}
				return int64(eff.N)
			}
			if x <= eff.FirstTS {
				return 0
			}
			if x > eff.LastTS {
				return int64(eff.N)
			}
			span := eff.LastTS - eff.FirstTS
			return int64((int64(eff.N-1)*(x-eff.FirstTS) + span - 1) / span)
		}
		cumFrom, cumTo := cum(from), cum(to)
		sLo, sHi = cumFrom, cumTo
		in := cumTo - cumFrom
		if in < 0 {
			in = 0
		}
		if in > int64(eff.N) {
			in = int64(eff.N)
		}
		return int(in), sLo, sHi, false
	}

	if bT < from {
		if from < bEnd && eff.N > 0 {
			if eff.N == 1 {
				if to <= bEnd {
					kept = 1
				}
			} else {
				cum2 := func(x int64) int64 {
					if x <= bT {
						return 0
					}
					if x > bEnd {
						return int64(eff.N)
					}
					return int64((int64(eff.N-1)*(x-bT) + dur - 1) / dur)
				}
				in := cum2(to) - cum2(from)
				if in < 0 {
					in = 0
				}
				if in > int64(eff.N) {
					in = int64(eff.N)
				}
				kept = int(in)
			}
		}
	} else {
		var uncDur, inUncDur int64
		addFrag := func(lo, hi int64) {
			if hi <= lo {
				return
			}
			uncDur += hi - lo
			oLo, oHi := max64(lo, from), min64(hi, to)
			if oLo < oHi {
				inUncDur += oHi - oLo
			}
		}
		addFrag(bT, fLo)
		addFrag(fHi, bEnd)
		if uncDur <= 0 || inUncDur <= 0 {
			return 0, 0, 0, true
		}
		frac := float64(inUncDur) / float64(uncDur)
		kept = max0i(int(float64(eff.N)*frac + 0.5))
		if kept > eff.N {
			kept = eff.N
		}
	}
	if bT < from {
		sLo, sHi = int64(eff.N-kept), int64(eff.N)
	} else {
		sLo, sHi = 0, int64(kept)
	}
	return kept, sLo, sHi, false
}

// aiHistBucketProportionalOutside scales bucket eff to the uncovered portion
// outside [fLo, fHi) within [from, to) while conserving left+right == eff.N
// across any boundary split (R22-P1-02 / R23-P1-01).
func aiHistBucketProportionalOutside(eff aiHistBucket, bT, dur, fLo, fHi, from, to int64) aiHistBucket {
	kept, sLo, sHi, early := aiHistCoverageSpan(eff, bT, dur, fLo, fHi, from, to)
	if early {
		return eff
	}
	return aiHistBucketScale(eff, kept, sLo, sHi)
}

type aiHistSlotPartition struct {
	kept, total int
	sa, sb      int64
	frac        float64
}

func newAIHistSlotPartition(kept, total int, sLo, sHi int64) aiHistSlotPartition {
	clampSlot := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		if v > int64(total) {
			return int64(total)
		}
		return v
	}
	return aiHistSlotPartition{
		kept:  kept,
		total: total,
		sa:    clampSlot(sLo),
		sb:    clampSlot(sHi),
		frac:  float64(kept) / float64(total),
	}
}

func (p aiHistSlotPartition) cumCount(m int) int {
	if m <= 0 || p.total <= 0 {
		return 0
	}
	return int((int64(p.kept)*int64(m) + int64(p.total)/2) / int64(p.total))
}

func (p aiHistSlotPartition) slotCount(cnt int) int {
	if cnt <= 0 {
		return 0
	}
	if cnt > p.total {
		cnt = p.total
	}
	lo := int64(p.total) - int64(cnt)
	if p.sa > lo {
		lo = p.sa
	}
	v := p.sb - lo
	if v < 0 {
		return 0
	}
	if v > int64(cnt) {
		return cnt
	}
	return int(v)
}

func (p aiHistSlotPartition) scaleMetric(cnt int, sum float64) (int, float64) {
	n := p.slotCount(cnt)
	if cnt > 0 {
		return n, sum * float64(n) / float64(cnt)
	}
	return n, sum * p.frac
}

func aiHistBucketScale(eff aiHistBucket, kept int, sLo, sHi int64) aiHistBucket {
	var out aiHistBucket
	if eff.N <= 0 || kept <= 0 {
		out.T = eff.T
		return out
	}
	p := newAIHistSlotPartition(kept, eff.N, sLo, sHi)
	out.T = eff.T
	out.N = kept
	out.ObsVer = eff.ObsVer

	keptValid := p.cumCount(eff.Valid)
	if keptValid > kept {
		keptValid = kept
	}
	keptNonValid := p.cumCount(eff.N - eff.Valid)
	keptGaps := keptNonValid - (eff.Valid - keptValid)
	if keptGaps < 0 {
		keptGaps = 0
	}
	if keptGaps > eff.Gaps {
		keptGaps = eff.Gaps
	}
	if keptGaps > kept-keptValid {
		keptGaps = kept - keptValid
	}
	out.Valid = keptValid
	out.Gaps = keptGaps
	out.MaxTTFT = eff.MaxTTFT
	out.MaxGen = eff.MaxGen

	ttftN, ttftSum := p.scaleMetric(eff.TTFTCount, eff.SumTTFT)
	tpotN, tpotSum := p.scaleMetric(eff.TPOTCount, eff.SumTPOT)
	genN, genSum := p.scaleMetric(eff.GenCount, eff.SumGen)
	preN, preSum := p.scaleMetric(eff.PreemptCount, eff.SumPre)
	out.SumGen = max0f(genSum)
	out.SumPrompt = aiHistScaleFrac(eff.SumPrompt, p.frac)
	out.SumTTFT = max0f(ttftSum)
	out.SumTPOT = max0f(tpotSum)
	out.SumE2E = aiHistScaleFrac(eff.SumE2E, p.frac)
	out.SumQTime = aiHistScaleFrac(eff.SumQTime, p.frac)
	out.SumPre = max0f(preSum)
	out.SumPrefill = aiHistScaleFrac(eff.SumPrefill, p.frac)
	out.SumKV = aiHistScaleFrac(eff.SumKV, p.frac)
	out.SumPrefix = aiHistScaleFrac(eff.SumPrefix, p.frac)
	out.RunSum = aiHistScaleFracI(eff.RunSum, p.frac)
	if eff.ObsVer > 0 {
		qN, qSum := p.scaleMetric(eff.QueueCount, float64(eff.WaitSum))
		out.QueueCount = qN
		out.WaitSum = max0i(int(qSum + 0.5))
	} else {
		out.WaitSum = aiHistScaleFracI(eff.WaitSum, p.frac)
		out.QueueCount = p.slotCount(eff.QueueCount)
	}
	out.TTFTCount = ttftN
	out.TPOTCount = tpotN
	out.GenCount = genN
	out.PreemptCount = preN

	keptGwValid := p.cumCount(eff.GwValid)
	if keptGwValid > kept {
		keptGwValid = kept
	}
	out.GwValid = keptGwValid
	out.SumGwReq = aiHistScaleFrac(eff.SumGwReq, p.frac)
	out.SumGwErr = aiHistScaleFrac(eff.SumGwErr, p.frac)
	return out
}

func aiHistStepBounds(from, to, step int64) [][2]int64 {
	nb := int((to-from)/step) + 1
	if nb > aiHistoryMaxPoints {
		nb = aiHistoryMaxPoints
	}
	bounds := make([][2]int64, nb)
	for i := 0; i < nb; i++ {
		lo := from + int64(i)*step
		bounds[i] = [2]int64{lo, lo + step}
	}
	return bounds
}

func aiHistFoldBucket(a *aiHistAgg, b aiHistBucket) {
	a.n += b.N
	a.valid += b.Valid
	a.gaps += b.Gaps
	a.genSum += b.SumGen
	a.promptSum += b.SumPrompt
	a.ttftSum += b.SumTTFT
	a.tpotSum += b.SumTPOT
	a.e2eSum += b.SumE2E
	a.qtimeSum += b.SumQTime
	a.prefillSum += b.SumPrefill
	a.kvSum += b.SumKV
	a.prefixSum += b.SumPrefix
	a.preemptSum += b.SumPre
	a.runSum += b.RunSum
	a.waitSum += b.WaitSum
	a.gwValid += b.GwValid
	a.gwReq += b.SumGwReq
	a.gwErr += b.SumGwErr
	if b.MaxTTFT > a.maxTTFT {
		a.maxTTFT = b.MaxTTFT
	}
	a.seen = true
}

func aiHistFoldSample(a *aiHistAgg, samp aiHistSample) {
	a.n++
	a.seen = true
	if samp.Gap {
		a.gaps++
		return
	}
	if samp.Valid {
		a.valid++
	}
	a.genSum += samp.Gen
	a.promptSum += samp.Prompt
	a.ttftSum += samp.TTFT
	a.tpotSum += samp.TPOT
	a.e2eSum += samp.E2E
	a.qtimeSum += samp.QTime
	a.prefillSum += samp.Prefill
	a.kvSum += samp.KV
	a.prefixSum += samp.Prefix
	a.preemptSum += samp.Preempt
	a.runSum += samp.Run
	a.waitSum += samp.Wait
	if samp.GatewayValid {
		a.gwValid++
		a.gwReq += samp.GatewayRequests
		a.gwErr += samp.GatewayErrors
	}
	if samp.TTFT > a.maxTTFT {
		a.maxTTFT = samp.TTFT
	}
}

func aiHistPointFromAgg(ts int64, a aiHistAgg) aiHistoryPoint {
	pt := aiHistoryPoint{TimestampUnix: ts}
	if !a.seen || a.n == 0 {
		pt.Gap = true
		return pt
	}
	pt.SampleCount = a.n
	pt.ValidSamples = a.valid
	pt.CoveragePct = round1(float64(a.valid) * 100 / float64(a.n))
	den := float64(a.n)
	if a.valid > 0 {
		vd := float64(a.valid)
		pt.AvgTTFTMs = round1(a.ttftSum / vd)
		pt.MaxTTFTMs = round1(a.maxTTFT)
		pt.AvgTPOTMs = round1(a.tpotSum / vd)
		pt.AvgE2EMs = round1(a.e2eSum / vd)
		pt.AvgPrefillMs = round1(a.prefillSum / vd)
		pt.AvgQueueMs = round1(a.qtimeSum / vd)
		pt.KVCachePct = round1(a.kvSum / vd)
		pt.PrefixHitPct = round1(a.prefixSum / vd)
	}
	pt.GenToksPerSec = round1(a.genSum / den)
	pt.PromptToksSec = round1(a.promptSum / den)
	pt.RunAvg = round1(float64(a.runSum) / den)
	pt.WaitAvg = round1(float64(a.waitSum) / den)
	pt.PreemptTotal = round1(a.preemptSum)
	pt.GatewayValidSamples = a.gwValid
	pt.RequestsDelta = a.gwReq
	pt.RequestErrorsDelta = a.gwErr
	if a.gwReq > 0 {
		rate := round1(a.gwErr * 100 / a.gwReq)
		pt.ErrorRatePct = &rate
	}
	if a.gaps > 0 && a.valid == 0 {
		pt.Gap = true
	}
	return pt
}
