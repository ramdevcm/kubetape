package main

import "testing"

func TestWorkloadNameCollapse(t *testing.T) {
	cases := []struct{ in, want string }{
		{"accounting-service-b5655dc8d-dhj3q", "accounting-service"}, // Deployment
		{"web-0", "web"},         // StatefulSet ordinal
		{"web-12", "web"},        // multi-digit ordinal
		{"nginx-abc12", "nginx"}, // single ReplicaSet/DaemonSet hash
		{"frontend", "frontend"}, // no suffix
		{"", ""},                 // empty
	}
	for _, c := range cases {
		if got := workloadName(c.in); got != c.want {
			t.Errorf("workloadName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBuildMapPercentileOutlier(t *testing.T) {
	var events []*Event
	// 99 fast calls plus one pathological long-poll outlier.
	for i := 0; i < 99; i++ {
		events = append(events, ev("shop", "frontend", "shop", "orders", "GET", "/x", 200, 10))
	}
	events = append(events, ev("shop", "frontend", "shop", "orders", "GET", "/x", 200, 1609155))

	m := buildMap(events)
	if len(m.Edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(m.Edges))
	}
	e := m.Edges[0]
	if e.P50Ms != 10 {
		t.Errorf("p50 = %v, want 10", e.P50Ms)
	}
	if e.P95Ms >= 1000 {
		t.Errorf("p95 = %v should not be dominated by the outlier", e.P95Ms)
	}
	if e.MaxMs != 1609155 {
		t.Errorf("max = %v, want 1609155 (outlier surfaced separately)", e.MaxMs)
	}
}

func TestBuildMapSkipsSelfLoop(t *testing.T) {
	events := []*Event{
		// same workload on both ends (replica-to-replica): must be skipped
		ev("shop", "orders-b5655dc8d-aaaaa", "shop", "orders-b5655dc8d-bbbbb", "GET", "/x", 200, 5),
		ev("shop", "frontend", "shop", "orders", "GET", "/x", 200, 5),
	}
	m := buildMap(events)
	for _, e := range m.Edges {
		if e.From == e.To {
			t.Errorf("self-loop edge present: %+v", e)
		}
	}
	if len(m.Edges) != 1 {
		t.Errorf("edges = %d, want 1 (self-loop dropped)", len(m.Edges))
	}
}

func TestBuildMapErrorCounting(t *testing.T) {
	events := []*Event{
		ev("shop", "frontend", "shop", "orders", "GET", "/x", 200, 5),
		ev("shop", "frontend", "shop", "orders", "GET", "/x", 404, 5), // 4xx not an error
		ev("shop", "frontend", "shop", "orders", "GET", "/x", 500, 5), // 5xx error
		ev("shop", "frontend", "shop", "orders", "GET", "/x", 503, 5), // 5xx error
	}
	m := buildMap(events)
	if len(m.Edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(m.Edges))
	}
	if m.Edges[0].Errors != 2 {
		t.Errorf("errors = %d, want 2 (only status>=500)", m.Edges[0].Errors)
	}
}

func TestBuildMapSkipsNilEvents(t *testing.T) {
	events := []*Event{nil, ev("shop", "a", "shop", "b", "GET", "/x", 200, 1), nil}
	m := buildMap(events)
	if len(m.Edges) != 1 {
		t.Errorf("edges = %d, want 1", len(m.Edges))
	}
}

func TestBuildMapWorkloadCollapseEdge(t *testing.T) {
	// two distinct pods of the same deployment calling the same dst collapse
	// into a single source node/edge.
	events := []*Event{
		ev("shop", "frontend-b5655dc8d-aaaaa", "shop", "orders", "GET", "/x", 200, 5),
		ev("shop", "frontend-b5655dc8d-bbbbb", "shop", "orders", "GET", "/x", 200, 5),
	}
	m := buildMap(events)
	if len(m.Edges) != 1 || m.Edges[0].Count != 2 {
		t.Fatalf("expected 1 edge count 2, got %+v", m.Edges)
	}
	if m.Edges[0].From != "shop/frontend" {
		t.Errorf("from = %q, want shop/frontend", m.Edges[0].From)
	}
}
