// tox-hash generates a bcrypt hash for a kubetape basic-auth password.
//
//	go run ./cmd/tox-hash <password>
//
// Output is the "$2a$..." hash; use it in KUBETAPE_AUTH_USERS as user:hash.
package main

import (
	"fmt"
	"os"

	"golang.org/x/crypto/bcrypt"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: tox-hash <password>")
		os.Exit(2)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(os.Args[1]), bcrypt.DefaultCost)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Println(string(h))
}
