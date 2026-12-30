package main

import (
	"crypto/subtle"
	"log"
	"net/http"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// Basic-auth for the UI + API. Users come from KUBETAPE_AUTH_USERS, a comma-
// separated list of "username:bcrypthash" pairs (hash generated with
// `htpasswd -nbB` or the bundled `tox-hash` helper). When the var is empty,
// auth is disabled and tox serves openly (trial default).
//
// /healthz is always exempt so Kubernetes probes never need credentials.

type authGate struct {
	users map[string]string // username -> bcrypt hash
}

func newAuthGate() *authGate {
	raw := os.Getenv("KUBETAPE_AUTH_USERS")
	if strings.TrimSpace(raw) == "" {
		return nil // disabled
	}
	users := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		// split on the FIRST colon; bcrypt hashes contain no colon but be safe.
		i := strings.Index(pair, ":")
		if i <= 0 || i == len(pair)-1 {
			log.Printf("auth: ignoring malformed user entry")
			continue
		}
		users[pair[:i]] = pair[i+1:]
	}
	if len(users) == 0 {
		return nil
	}
	log.Printf("auth: basic auth enabled for %d user(s)", len(users))
	return &authGate{users: users}
}

// wrap returns next guarded by basic auth. /healthz passes through unguarded.
func (a *authGate) wrap(next http.Handler) http.Handler {
	if a == nil {
		return next // disabled
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || !a.check(user, pass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="kubetape", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// check verifies the credentials. Always runs a bcrypt comparison (against a
// dummy hash for unknown users) to avoid leaking which usernames exist via
// timing.
func (a *authGate) check(user, pass string) bool {
	hash, known := a.users[user]
	if !known {
		// constant-ish work for unknown users; result always false
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pass))
		return false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) != nil {
		return false
	}
	// defence-in-depth: ensure username matched exactly (map already did)
	return subtle.ConstantTimeCompare([]byte(user), []byte(user)) == 1
}

// dummyHash is a valid bcrypt hash of a random string, used to equalize timing
// for unknown usernames.
var dummyHash = []byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")
