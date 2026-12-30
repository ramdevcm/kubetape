package main

import (
	"strings"
	"testing"
	"time"
)

func TestBuildWhereEmpty(t *testing.T) {
	where, args := EventQuery{}.buildWhere()
	if where != "" {
		t.Errorf("empty query: where = %q, want empty", where)
	}
	if args != nil {
		t.Errorf("empty query: args = %v, want nil", args)
	}
}

func TestBuildWhereTimeRange(t *testing.T) {
	since := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	where, args := EventQuery{Since: since, Until: until}.buildWhere()
	if !strings.Contains(where, "ts >= ?") || !strings.Contains(where, "ts <= ?") {
		t.Errorf("where missing time bounds: %q", where)
	}
	if len(args) != 2 {
		t.Fatalf("args = %d, want 2", len(args))
	}
	if args[0] != since || args[1] != until {
		t.Errorf("args = %v, want [%v %v]", args, since, until)
	}
}

func TestBuildWhereMethodUppercased(t *testing.T) {
	where, args := EventQuery{Method: "get"}.buildWhere()
	if !strings.Contains(where, "upper(method) = ?") {
		t.Errorf("where = %q", where)
	}
	if len(args) != 1 || args[0] != "GET" {
		t.Errorf("args = %v, want [GET]", args)
	}
}

func TestBuildWhereStatusExact(t *testing.T) {
	where, args := EventQuery{Status: 503}.buildWhere()
	if !strings.Contains(where, "status = ?") {
		t.Errorf("where = %q", where)
	}
	if len(args) != 1 {
		t.Fatalf("args = %d, want 1", len(args))
	}
	if v, ok := args[0].(uint16); !ok || v != 503 {
		t.Errorf("args[0] = %v (%T), want uint16(503)", args[0], args[0])
	}
}

func TestBuildWhereStatusClass(t *testing.T) {
	// 4xx and 5xx classes render inline (no bind args) to a range.
	w4, a4 := EventQuery{Status: 4}.buildWhere()
	if !strings.Contains(w4, "status >= 400 AND status < 500") {
		t.Errorf("4xx where = %q", w4)
	}
	if len(a4) != 0 {
		t.Errorf("4xx args = %v, want none", a4)
	}
	w5, a5 := EventQuery{Status: 5}.buildWhere()
	if !strings.Contains(w5, "status >= 500 AND status < 600") {
		t.Errorf("5xx where = %q", w5)
	}
	if len(a5) != 0 {
		t.Errorf("5xx args = %v, want none", a5)
	}
}

func TestBuildWherePathSubstring(t *testing.T) {
	where, args := EventQuery{Path: "/pay"}.buildWhere()
	if !strings.Contains(where, "position(path, ?) > 0") {
		t.Errorf("where = %q", where)
	}
	if len(args) != 1 || args[0] != "/pay" {
		t.Errorf("args = %v, want [/pay]", args)
	}
}

func TestBuildWhereNamespaceDoubleBind(t *testing.T) {
	where, args := EventQuery{Namespace: "shop"}.buildWhere()
	if !strings.Contains(where, "(src_ns = ? OR dst_ns = ?)") {
		t.Errorf("where = %q", where)
	}
	if len(args) != 2 || args[0] != "shop" || args[1] != "shop" {
		t.Errorf("args = %v, want [shop shop]", args)
	}
}

func TestBuildWhereSrcDstDoubleBind(t *testing.T) {
	where, args := EventQuery{Src: "a", Dst: "b"}.buildWhere()
	if !strings.Contains(where, "position(src_pod, ?) > 0 OR position(src_ip, ?) > 0") {
		t.Errorf("where missing src: %q", where)
	}
	if !strings.Contains(where, "position(dst_pod, ?) > 0 OR position(dst_ip, ?) > 0") {
		t.Errorf("where missing dst: %q", where)
	}
	if len(args) != 4 {
		t.Fatalf("args = %d, want 4", len(args))
	}
	if args[0] != "a" || args[1] != "a" || args[2] != "b" || args[3] != "b" {
		t.Errorf("args = %v, want [a a b b]", args)
	}
}

func TestBuildWhereCombinedAndOrder(t *testing.T) {
	q := EventQuery{Method: "POST", Status: 200, Path: "/x"}
	where, args := q.buildWhere()
	if !strings.HasPrefix(where, " WHERE ") {
		t.Errorf("where prefix = %q", where)
	}
	if strings.Count(where, " AND ") != 2 {
		t.Errorf("expected 2 AND joins: %q", where)
	}
	// method, status(exact -> 1 arg), path -> 3 args
	if len(args) != 3 {
		t.Errorf("args = %d, want 3", len(args))
	}
}
