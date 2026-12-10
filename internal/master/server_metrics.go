package master

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/graph"
)

func (s *Server) handlePrometheusMetrics(w http.ResponseWriter, r *http.Request) {
	if s.cfg.MetricsToken == "" {
		http.NotFound(w, r)
		return
	}
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	expected, supplied := sha256.Sum256([]byte(s.cfg.MetricsToken)), sha256.Sum256([]byte(token))
	if !ok || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(expected[:], supplied[:]) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Backplane metrics"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	nodes := s.store.ListNodes()
	now := time.Now()
	metrics := []struct {
		name, help string
		live       bool
		value      func(NodeRecord) float64
	}{
		{"up", "Whether the Backplane agent is online.", false, func(n NodeRecord) float64 {
			if n.Status == graph.StatusOnline {
				return 1
			}
			return 0
		}},
		{"last_seen_timestamp_seconds", "Unix timestamp of the latest contact with the agent.", false, func(n NodeRecord) float64 {
			if n.LastSeen.IsZero() {
				return 0
			}
			return float64(n.LastSeen.Unix())
		}},
		{"cpu_usage_ratio", "CPU utilization as a fraction of one.", true, func(n NodeRecord) float64 { return n.LastHeartbeat.CPUUsagePct / 100 }},
		{"memory_used_bytes", "Used host memory in bytes.", true, func(n NodeRecord) float64 { return float64(n.LastHeartbeat.MemUsedBytes) }},
		{"memory_total_bytes", "Total host memory in bytes.", true, func(n NodeRecord) float64 { return float64(n.Host.MemTotalBytes) }},
		{"network_receive_bytes_per_second", "Host network receive rate in bytes per second.", true, func(n NodeRecord) float64 { return n.LastHeartbeat.NetRxBps }},
		{"network_transmit_bytes_per_second", "Host network transmit rate in bytes per second.", true, func(n NodeRecord) float64 { return n.LastHeartbeat.NetTxBps }},
		{"disk_read_bytes_per_second", "Host disk read rate in bytes per second.", true, func(n NodeRecord) float64 { return float64(n.LastHeartbeat.DiskReadBps) }},
		{"disk_write_bytes_per_second", "Host disk write rate in bytes per second.", true, func(n NodeRecord) float64 { return float64(n.LastHeartbeat.DiskWriteBps) }},
		{"disk_operations_per_second", "Host disk I/O operations per second.", true, func(n NodeRecord) float64 { return n.LastHeartbeat.DiskIOPS }},
	}
	for _, metric := range metrics {
		name := "backplane_node_" + metric.name
		_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", name, metric.help, name)
		for _, n := range nodes {
			if metric.live && (n.Status != graph.StatusOnline || n.LastHeartbeat.TimestampUnix <= 0 || now.Sub(n.LastSeen) > s.cfg.HeartbeatTimeout && s.cfg.HeartbeatTimeout > 0) {
				continue
			}
			_, _ = fmt.Fprintf(w, "%s{node_id=\"%s\"} %g\n", name, prometheusLabel.Replace(n.ID), metric.value(n))
		}
	}
}

var prometheusLabel = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
