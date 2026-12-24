//go:build !unix

package runner

import "errors"

// cliExec is how a command given the login token is run (see exec_unix.go).
type cliExec struct {
	path    string
	envPath string
}

// planCLIExec always refuses off unix: who can write the program and the
// PATH entries cannot be checked here, and every review given the login
// token is refused there anyway.
func planCLIExec(string) (cliExec, error) {
	return cliExec{}, errors.New("who can write the program and its PATH cannot be checked off unix")
}

// checkCLIFixedFiles always refuses off unix, where every review given the
// login token is refused anyway (see exec_unix.go).
func checkCLIFixedFiles() error {
	return errors.New("who can write the files the Claude Code CLI reads at fixed paths cannot be checked off unix")
}
