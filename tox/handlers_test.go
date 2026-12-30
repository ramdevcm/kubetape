package main

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseTimeParamRelative(t *testing.T) {
	cases := []struct {
		in  string
		dur time.Duration
	}{
		{"15m", 15 * time.Minute},
		{"1h", time.Hour},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"30s", 30 * time.Second},
		{"-1h", time.Hour}, // leading minus tolerated
	}
	for _, c := range cases {
		before := time.Now().Add(-c.dur)
		got, ok := parseTimeParam(c.in)
		after := time.Now().Add(-c.dur)
		if !ok {
			t.Errorf("%s: ok=false", c.in)
			continue
		}
		if got.Before(before.Add(-time.Second)) || got.After(after.Add(time.Second)) {
			t.Errorf("%s: got %v, expected ~now-%v", c.in, got, c.dur)
		}
	}
}

func TestParseTimeParamAbsolute(t *testing.T) {
	in := "2026-07-15T12:00:00Z"
	got, ok := parseTimeParam(in)
	if !ok {
		t.Fatalf("ok=false for %s", in)
	}
	want, _ := time.Parse(time.RFC3339, in)
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseTimeParamInvalid(t *testing.T) {
	for _, in := range []string{"", "x", "10", "5y", "abc", "h", "-"} {
		if _, ok := parseTimeParam(in); ok {
			t.Errorf("%q: expected ok=false", in)
		}
	}
}

func TestParseEventQueryNoParams(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/entries", nil)
	q, has := parseEventQuery(r)
	if has {
		t.Errorf("expected hasQuery=false, got query %+v", q)
	}
}

func TestParseEventQueryStringFilters(t *testing.T) {
	r := httptest.NewRequest("GET",
		"/api/entries?method=get&path=/x&ns=shop&src=a&dst=b&limit=42", nil)
	q, has := parseEventQuery(r)
	if !has {
		t.Fatal("expected hasQuery=true")
	}
	if q.Method != "get" || q.Path != "/x" || q.Namespace != "shop" ||
		q.Src != "a" || q.Dst != "b" || q.Limit != 42 {
		t.Errorf("bad parse: %+v", q)
	}
}

func TestParseEventQueryStatusSetsHas(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/entries?status=500", nil)
	q, has := parseEventQuery(r)
	if !has || q.Status != 500 {
		t.Errorf("status parse: has=%v status=%d", has, q.Status)
	}
}

func TestParseEventQueryLimitAloneNotHasQuery(t *testing.T) {
	// limit does not by itself flip hasQuery (no filter constraint).
	r := httptest.NewRequest("GET", "/api/entries?limit=10", nil)
	q, has := parseEventQuery(r)
	if has {
		t.Errorf("limit alone should not set hasQuery, got %+v", q)
	}
	if q.Limit != 10 {
		t.Errorf("limit = %d, want 10", q.Limit)
	}
}

func TestParseEventQuerySinceUntil(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/entries?since=1h&until=2026-07-15T00:00:00Z", nil)
	q, has := parseEventQuery(r)
	if !has {
		t.Fatal("expected hasQuery=true")
	}
	if q.Since.IsZero() || q.Until.IsZero() {
		t.Errorf("since/until not set: %+v", q)
	}
}

func TestParseEventQueryInvalidSinceIgnored(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/entries?since=garbage", nil)
	q, has := parseEventQuery(r)
	if has || !q.Since.IsZero() {
		t.Errorf("invalid since should be ignored: has=%v since=%v", has, q.Since)
	}
}
