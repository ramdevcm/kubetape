//go:build linux

package main

import (
	"regexp"
	"testing"
)

func TestCsvToRegexp(t *testing.T) {
	// plain csv -> anchored alternation
	re := csvToRegexp("shop,payments")
	if re == nil {
		t.Fatal("nil regexp for csv")
	}
	if !re.MatchString("shop") || !re.MatchString("payments") {
		t.Error("csv members should match")
	}
	if re.MatchString("shopping") || re.MatchString("myshop") {
		t.Error("csv match should be anchored (exact)")
	}

	// single plain value -> anchored exact
	re = csvToRegexp("shop")
	if re == nil || !re.MatchString("shop") || re.MatchString("shopper") {
		t.Errorf("single value not anchored: %v", re)
	}

	// regex metachars -> compiled as-is
	re = csvToRegexp("^kube-.*")
	if re == nil || !re.MatchString("kube-system") {
		t.Error("regex passthrough failed")
	}

	// empty -> nil
	if csvToRegexp("") != nil || csvToRegexp("   ") != nil {
		t.Error("empty should be nil")
	}
}

func mkFilter(inc, exc, pod, path string) *captureFilter {
	toRe := func(s string) *regexp.Regexp {
		if s == "" {
			return nil
		}
		return csvToRegexp(s)
	}
	return &captureFilter{
		includeNS:   toRe(inc),
		excludeNS:   toRe(exc),
		podRe:       toRe(pod),
		excludePath: toRe(path),
	}
}

func evt(sNS, sPod, dNS, dPod, path string) *Event {
	return &Event{
		Src:     Endpoint{Namespace: sNS, Pod: sPod},
		Dst:     Endpoint{Namespace: dNS, Pod: dPod},
		Request: &Request{Path: path},
	}
}

func TestKeepExcludePath(t *testing.T) {
	f := mkFilter("", "", "", `^/healthz|^/metrics`)
	if f.keep(evt("shop", "a", "shop", "b", "/healthz")) {
		t.Error("/healthz should be dropped")
	}
	if !f.keep(evt("shop", "a", "shop", "b", "/api/order")) {
		t.Error("/api/order should be kept")
	}
}

func TestKeepExcludeNamespaceWins(t *testing.T) {
	f := mkFilter("", "kube-system", "", "")
	if f.keep(evt("kube-system", "a", "shop", "b", "/x")) {
		t.Error("src in excluded ns should be dropped")
	}
	if f.keep(evt("shop", "a", "kube-system", "b", "/x")) {
		t.Error("dst in excluded ns should be dropped")
	}
	if !f.keep(evt("shop", "a", "payments", "b", "/x")) {
		t.Error("neither endpoint excluded should be kept")
	}
}

func TestKeepIncludeNamespace(t *testing.T) {
	f := mkFilter("shop", "", "", "")
	if !f.keep(evt("shop", "a", "other", "b", "/x")) {
		t.Error("src matching include ns should be kept")
	}
	if !f.keep(evt("other", "a", "shop", "b", "/x")) {
		t.Error("dst matching include ns should be kept")
	}
	if f.keep(evt("other", "a", "another", "b", "/x")) {
		t.Error("neither endpoint in include ns should be dropped")
	}
}

func TestKeepPodRegex(t *testing.T) {
	f := mkFilter("", "", "^frontend", "")
	if !f.keep(evt("shop", "frontend-abc", "shop", "orders", "/x")) {
		t.Error("src pod matching should be kept")
	}
	if f.keep(evt("shop", "orders", "shop", "payments", "/x")) {
		t.Error("no pod matching regex should be dropped")
	}
}

func TestKeepNoFiltersKeepsAll(t *testing.T) {
	f := mkFilter("", "", "", "")
	if !f.keep(evt("any", "a", "any", "b", "/x")) {
		t.Error("no filters should keep everything")
	}
}
