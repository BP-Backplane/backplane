package graph

import "testing"

func TestTopologyGraphValidate(t *testing.T) {
	valid := &TopologyGraph{
		Nodes: []Node{
			{ID: "host-1", Kind: KindHypervisor, Name: "host1", Status: StatusOnline},
			{ID: "gpu-0", Kind: KindGPU, Name: "V100", Status: StatusOnline},
		},
		Edges: []Edge{
			{ID: "e1", From: "gpu-0", To: "host-1", Relation: RelMountedOn},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid graph, got error: %v", err)
	}

	cases := []struct {
		name string
		g    *TopologyGraph
	}{
		{name: "nil graph", g: nil},
		{
			name: "duplicate node",
			g: &TopologyGraph{
				Nodes: []Node{
					{ID: "n1", Kind: KindHost},
					{ID: "n1", Kind: KindHost},
				},
			},
		},
		{
			name: "dangling edge",
			g: &TopologyGraph{
				Nodes: []Node{{ID: "n1", Kind: KindHost}},
				Edges: []Edge{{ID: "e1", From: "n1", To: "missing", Relation: RelConnectsTo}},
			},
		},
		{
			name: "missing edge relation",
			g: &TopologyGraph{
				Nodes: []Node{{ID: "n1", Kind: KindHost}, {ID: "n2", Kind: KindHost}},
				Edges: []Edge{{ID: "e1", From: "n1", To: "n2"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.g.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestNormalizeBDF(t *testing.T) {
	cases := map[string]string{
		"00000000:1C:00.0": "0000:1c:00.0",
		"10000:00:01.0":    "10000:00:01.0",
		"0000:81:00.0":     "0000:81:00.0",
		"34:00.0":          "0000:34:00.0",
		"  ":               "",
	}
	for in, want := range cases {
		if got := NormalizeBDF(in); got != want {
			t.Fatalf("NormalizeBDF(%q) = %q, want %q", in, got, want)
		}
	}
}
