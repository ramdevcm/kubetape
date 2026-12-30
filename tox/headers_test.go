package main

import (
	"reflect"
	"testing"
)

func TestHeadersRoundTrip(t *testing.T) {
	in := map[string]string{"Host": "svc", "Content-Type": "application/json"}
	s := headersJSON(in)
	out := parseHeaders(s)
	if !reflect.DeepEqual(in, out) {
		t.Errorf("round-trip mismatch: in=%v out=%v (json=%q)", in, out, s)
	}
}

func TestHeadersJSONEmpty(t *testing.T) {
	if got := headersJSON(nil); got != "{}" {
		t.Errorf("nil -> %q, want {}", got)
	}
	if got := headersJSON(map[string]string{}); got != "{}" {
		t.Errorf("empty -> %q, want {}", got)
	}
}

func TestParseHeadersEmptyOrInvalid(t *testing.T) {
	if parseHeaders("") != nil {
		t.Error(`parseHeaders("") should be nil`)
	}
	if parseHeaders("{}") != nil {
		t.Error(`parseHeaders("{}") should be nil`)
	}
	if parseHeaders("not json") != nil {
		t.Error("invalid JSON should parse to nil")
	}
}
