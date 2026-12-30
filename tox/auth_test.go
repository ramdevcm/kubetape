package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func testGate(t *testing.T) *authGate {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte("s3cret"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	return &authGate{users: map[string]string{"alice": string(h)}}
}

func TestAuthCheck(t *testing.T) {
	g := testGate(t)
	if !g.check("alice", "s3cret") {
		t.Error("correct creds rejected")
	}
	if g.check("alice", "wrong") {
		t.Error("wrong password accepted")
	}
	if g.check("bob", "s3cret") {
		t.Error("unknown user accepted")
	}
	if g.check("", "") {
		t.Error("empty creds accepted")
	}
}

func TestAuthWrapHealthzExempt(t *testing.T) {
	g := testGate(t)
	handler := g.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// /healthz passes with no credentials
	req := httptest.NewRequest("GET", "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("healthz without auth: got %d, want 200", rec.Code)
	}

	// a protected path without creds -> 401 + challenge
	req = httptest.NewRequest("GET", "/api/entries", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("protected without auth: got %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Error("missing WWW-Authenticate challenge")
	}

	// protected path with correct creds -> 200
	req = httptest.NewRequest("GET", "/api/entries", nil)
	req.SetBasicAuth("alice", "s3cret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("protected with auth: got %d, want 200", rec.Code)
	}

	// protected path with wrong creds -> 401
	req = httptest.NewRequest("GET", "/api/entries", nil)
	req.SetBasicAuth("alice", "nope")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("protected wrong creds: got %d, want 401", rec.Code)
	}
}

func TestAuthWrapNilDisabled(t *testing.T) {
	var g *authGate // disabled
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	h := g.wrap(next)
	req := httptest.NewRequest("GET", "/api/entries", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Error("nil gate should pass through unguarded")
	}
}

func TestNewAuthGateParsing(t *testing.T) {
	t.Setenv("KUBETAPE_AUTH_USERS", "")
	if newAuthGate() != nil {
		t.Error("empty env should disable auth")
	}
	t.Setenv("KUBETAPE_AUTH_USERS", "alice:$2a$10$abc,malformed,:nouser,bob:$2a$10$xyz")
	g := newAuthGate()
	if g == nil {
		t.Fatal("expected gate")
	}
	if _, ok := g.users["alice"]; !ok {
		t.Error("alice not parsed")
	}
	if _, ok := g.users["bob"]; !ok {
		t.Error("bob not parsed")
	}
	if len(g.users) != 2 {
		t.Errorf("users = %d (%v), want 2", len(g.users), g.users)
	}
}
