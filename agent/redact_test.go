//go:build linux

package main

import (
	"net/http"
	"testing"
)

func TestFlattenHeaderRedaction(t *testing.T) {
	in := map[string][]string{
		"Authorization":  {"Bearer sk-abc123"},
		"X-Access-Token": {"eyJhbGci..."},
		"Cookie":         {"session=xyz"},
		"X-Api-Key":      {"secret-key"},
		"X-Signature":    {"deadbeef"},
		"Content-Type":   {"application/json"},
		"Host":           {"svc"},
		"X-Request-Id":   {"req-1"},
	}
	got := flattenHeader(in)
	redacted := []string{"Authorization", "X-Access-Token", "Cookie", "X-Api-Key", "X-Signature"}
	for _, k := range redacted {
		if got[k] != "••• redacted" {
			t.Errorf("%s = %q, want redacted", k, got[k])
		}
	}
	// non-sensitive must pass through unchanged
	if got["Content-Type"] != "application/json" || got["Host"] != "svc" || got["X-Request-Id"] != "req-1" {
		t.Errorf("non-sensitive header wrongly altered: %v", got)
	}
}

func TestKeepHeadersExemptsRedaction(t *testing.T) {
	old := keepHeaders
	defer func() { keepHeaders = old }()
	keepHeaders = loadKeepHeaders(" Authorization ,x-api-key")
	h := http.Header{"Authorization": {"Bearer live"}, "X-Api-Key": {"k1"}, "Cookie": {"sid=1"}}
	got := flattenHeader(h)
	if got["Authorization"] != "Bearer live" || got["X-Api-Key"] != "k1" {
		t.Fatalf("kept headers must pass verbatim: %v", got)
	}
	if got["Cookie"] != "••• redacted" {
		t.Fatalf("headers not on the keep list stay redacted: %v", got)
	}
}
