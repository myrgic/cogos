//go:build !unix

package runner

import (
	"fmt"
	"os"
)

// dropLoginToken refuses to run the tests when the environment holds the
// login token's variable: off unix the binary is not started again without
// it, so the run stops with a message instead.
func dropLoginToken() {
	if _, ok := os.LookupEnv(ClaudeOAuthEnv); ok {
		fmt.Fprintf(os.Stderr, "%s is set: unset it and run the tests again (the suite uses fake values only)\n", ClaudeOAuthEnv)
		os.Exit(2)
	}
}
