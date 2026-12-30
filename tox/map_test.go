package main

import "testing"

func ev(srcNS, srcPod, dstNS, dstPod, method, path string, status int, ms float64) *Event {
	return &Event{
		Src:        Endpoint{Namespace: srcNS, Pod: srcPod},
		Dst:        Endpoint{Namespace: dstNS, Pod: dstPod},
		Request:    &Request{Method: method, Path: path},
		Response:   &Response{Status: status},
		DurationMs: ms,
	}
}

// frontend -> orders -> payments should yield 2 edges.
func TestBuildMapEdges(t *testing.T) {
	events := []*Event{
		ev("shop", "frontend", "shop", "orders", "POST", "/order", 200, 10),
		ev("shop", "frontend", "shop", "orders", "GET", "/order", 500, 20),
		ev("shop", "orders", "shop", "payments", "POST", "/pay", 200, 30),
	}

	m := buildMap(events)

	if len(m.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(m.Nodes))
	}
	if len(m.Edges) != 2 {
		t.Fatalf("edges = %d, want 2", len(m.Edges))
	}

	byKey := map[string]MapEdge{}
	for _, e := range m.Edges {
		byKey[e.From+"->"+e.To] = e
	}

	fo, ok := byKey["shop/frontend->shop/orders"]
	if !ok {
		t.Fatal("missing frontend->orders edge")
	}
	if fo.Count != 2 {
		t.Errorf("frontend->orders count = %d, want 2", fo.Count)
	}
	if fo.Errors != 1 {
		t.Errorf("frontend->orders errors = %d, want 1", fo.Errors)
	}
	if fo.P95Ms != 20 {
		t.Errorf("frontend->orders p95Ms = %v, want 20", fo.P95Ms)
	}
	if len(fo.Methods) != 2 {
		t.Errorf("frontend->orders methods = %v, want 2 distinct", fo.Methods)
	}
	if len(fo.Paths) != 1 {
		t.Errorf("frontend->orders paths = %v, want 1 distinct", fo.Paths)
	}

	op, ok := byKey["shop/orders->shop/payments"]
	if !ok {
		t.Fatal("missing orders->payments edge")
	}
	if op.Count != 1 {
		t.Errorf("orders->payments count = %d, want 1", op.Count)
	}
}

func TestEndpointIDFallbacks(t *testing.T) {
	id, _, _ := endpointID(Endpoint{Namespace: "shop", Pod: "orders"})
	if id != "shop/orders" {
		t.Errorf("id = %q, want shop/orders", id)
	}
	id, _, _ = endpointID(Endpoint{IP: "10.0.0.1"})
	if id != "external/10.0.0.1" {
		t.Errorf("id = %q, want external/10.0.0.1", id)
	}
	id, _, _ = endpointID(Endpoint{})
	if id != "-/unknown" {
		t.Errorf("id = %q, want -/unknown", id)
	}
}
