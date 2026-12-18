package main

import (
	"flag"
	"fmt"
	"sort"
)

type versionObservationRow struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
	Online   bool   `json:"online"`
	Kind     string `json:"kind"`
	Model    string `json:"model"`
	Device   string `json:"device"`
	Version  string `json:"version"`
	Source   string `json:"source"`
	Baseline string `json:"baseline"`
	Key      string `json:"key"`
}

func (c *cli) cmdVersions(sub string, pos []string) int {
	if sub == "" {
		_, _ = fmt.Fprintf(c.stderr, "error: versions 需要子命令 (inventory/drift)\n")
		return 2
	}
	switch sub {
	case "inventory":
		return c.cmdVersionsInventory(pos)
	case "drift":
		return c.cmdVersionsDrift(pos)
	default:
		_, _ = fmt.Fprintf(c.stderr, "error: 未知 versions 子命令 %q\n", sub)
		return 2
	}
}

func (c *cli) fetchInventory() ([]versionObservationRow, error) {
	var reply struct {
		Observations []versionObservationRow `json:"observations"`
	}
	if c.getJSON("/api/v1/versions/inventory", &reply) != 0 {
		return nil, fmt.Errorf("读取版本清单失败")
	}
	return reply.Observations, nil
}

func (c *cli) cmdVersionsInventory(pos []string) int {
	rows, err := c.fetchInventory()
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}
	if rows == nil {
		rows = []versionObservationRow{}
	}
	return c.emit(map[string]any{"observations": rows, "count": len(rows)})
}

func (c *cli) cmdVersionsDrift(pos []string) int {
	fs := flag.NewFlagSet("versions drift", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	group := fs.String("group", "", "仅统计指定分组的节点")
	_ = fs.Parse(pos)

	rows, err := c.fetchInventory()
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "error: %v\n", err)
		return 1
	}

	groupOf := map[string]string{}
	if *group != "" {
		var nodes struct {
			Nodes []map[string]any `json:"nodes"`
		}
		if c.getJSON("/api/v1/nodes", &nodes) != 0 {
			return 1
		}
		for _, n := range nodes.Nodes {
			id, _ := n["id"].(string)
			g := ""
			if meta, ok := n["meta"].(map[string]any); ok {
				g, _ = meta["group"].(string)
			}
			groupOf[id] = g
		}
	}

	type summary struct {
		Matched      int `json:"matched"`
		Mismatched   int `json:"mismatched"`
		Unknown      int `json:"unknown"`
		Unconfigured int `json:"unconfigured"`
	}
	total := summary{}
	var matched, mismatched, unknown, unconfigured []map[string]any
	for _, r := range rows {
		if *group != "" && groupOf[r.NodeID] != *group {
			continue
		}
		entry := map[string]any{
			"node_id": r.NodeID, "node_name": r.NodeName, "kind": r.Kind,
			"model": r.Model, "device": r.Device, "version": r.Version,
			"baseline": r.Baseline, "key": r.Key, "online": r.Online,
		}
		switch {
		case r.Baseline == "":
			total.Unconfigured++
			unconfigured = append(unconfigured, entry)
		case r.Version == "":
			total.Unknown++
			unknown = append(unknown, entry)
		case r.Version == r.Baseline:
			total.Matched++
			matched = append(matched, entry)
		default:
			total.Mismatched++
			mismatched = append(mismatched, entry)
		}
	}
	sort.Slice(mismatched, func(i, j int) bool {
		ki, _ := mismatched[i]["key"].(string)
		kj, _ := mismatched[j]["key"].(string)
		return ki < kj
	})

	return c.emit(map[string]any{
		"summary":      total,
		"matched":      matched,
		"mismatched":   mismatched,
		"unknown":      unknown,
		"unconfigured": unconfigured,
		"group":        *group,
	})
}
