package main

import (
	"fmt"
	"testing"
)

func TestStoreEntriesNewestFirstUnderCapacity(t *testing.T) {
	st := NewStore()
	for i := 0; i < 5; i++ {
		st.Add(&Event{ID: fmt.Sprintf("id-%d", i), Node: "n"})
	}
	got := st.Entries(0) // 0 => no cap other than count
	if len(got) != 5 {
		t.Fatalf("len = %d, want 5", len(got))
	}
	if got[0].ID != "id-4" || got[4].ID != "id-0" {
		t.Errorf("order wrong: %s ... %s", got[0].ID, got[4].ID)
	}
}

func TestStoreEntriesMaxCap(t *testing.T) {
	st := NewStore()
	for i := 0; i < 10; i++ {
		st.Add(&Event{ID: fmt.Sprintf("id-%d", i), Node: "n"})
	}
	got := st.Entries(3)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[0].ID != "id-9" {
		t.Errorf("newest = %s, want id-9", got[0].ID)
	}
}

func TestStoreGet(t *testing.T) {
	st := NewStore()
	e := &Event{ID: "abc", Node: "n"}
	st.Add(e)
	if st.Get("abc") != e {
		t.Error("Get returned wrong event")
	}
	if st.Get("missing") != nil {
		t.Error("Get(missing) should be nil")
	}
}

func TestStoreStatsCountAndNodes(t *testing.T) {
	st := NewStore()
	st.Add(&Event{ID: "1", Node: "nodeA"})
	st.Add(&Event{ID: "2", Node: "nodeB"})
	st.Add(&Event{ID: "3", Node: "nodeA"})
	count, nodes, rps := st.Stats()
	if count != 3 {
		t.Errorf("count = %d, want 3", count)
	}
	if nodes != 2 {
		t.Errorf("nodes = %d, want 2 distinct", nodes)
	}
	// 3 ingests within the 10s window => rps = 0.3
	if rps <= 0 {
		t.Errorf("rps = %v, want > 0", rps)
	}
}

func TestStoreStatsRPSWindow(t *testing.T) {
	st := NewStore()
	for i := 0; i < 20; i++ {
		st.Add(&Event{ID: fmt.Sprintf("id-%d", i), Node: "n"})
	}
	_, _, rps := st.Stats()
	// 20 events in the window / 10s = 2.0 rps
	if rps < 1.99 || rps > 2.01 {
		t.Errorf("rps = %v, want ~2.0", rps)
	}
}
