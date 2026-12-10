package master

// compactMetricsArchive retains minute samples for the most recent day and
// averages older measurements into 15-minute buckets. Only completed buckets
// are compacted so a stored rollup never shares its bucket with minute samples.
func compactMetricsArchive(samples []HostMetricSample, now, retention int64) []HostMetricSample {
	oldest := now - retention
	oldest = (oldest + metricRollupSec - 1) / metricRollupSec * metricRollupSec
	boundary := now - metricFineRetentionSec
	boundary -= boundary % metricRollupSec
	var result []HostMetricSample
	var bucket metricAccumulator
	for _, sample := range samples {
		if sample.TS < oldest {
			continue
		}
		if sample.TS >= boundary {
			if bucket.count > 0 {
				result = append(result, bucket.sample())
				bucket = metricAccumulator{}
			}
			result = append(result, sample)
			continue
		}
		ts := sample.TS - sample.TS%metricRollupSec
		if bucket.count > 0 && bucket.bucketTS != ts {
			result = append(result, bucket.sample())
			bucket = metricAccumulator{}
		}
		bucket.bucketTS = ts
		bucket.add(sample)
	}
	if bucket.count > 0 {
		result = append(result, bucket.sample())
	}
	return result
}

func (acc *metricAccumulator) add(sample HostMetricSample) {
	acc.count++
	acc.cpuSum += sample.CPUPct
	acc.memPctSum += sample.MemUsedPct
	acc.memUsedLast = sample.MemUsedBytes
	acc.memTotalLast = sample.MemTotalBytes
	acc.netRxSum += sample.NetRxBps
	acc.netTxSum += sample.NetTxBps
	acc.diskReadSum += sample.DiskReadBps
	acc.diskWriteSum += sample.DiskWriteBps
	acc.diskIOPSSum += sample.DiskIOPS
}

func (acc *metricAccumulator) sample() HostMetricSample {
	return HostMetricSample{
		TS:            acc.bucketTS,
		CPUPct:        float64(int((acc.cpuSum/float64(acc.count))*10+0.5)) / 10,
		MemUsedPct:    float64(int((acc.memPctSum/float64(acc.count))*10+0.5)) / 10,
		MemUsedBytes:  acc.memUsedLast,
		MemTotalBytes: acc.memTotalLast,
		NetRxBps:      acc.netRxSum / acc.count,
		NetTxBps:      acc.netTxSum / acc.count,
		DiskReadBps:   acc.diskReadSum / acc.count,
		DiskWriteBps:  acc.diskWriteSum / acc.count,
		DiskIOPS:      float64(int((acc.diskIOPSSum/float64(acc.count))*10+0.5)) / 10,
	}
}
