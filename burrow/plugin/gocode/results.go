package gocode

import "github.com/TeamGopher/burrow/plugin"

// Result is one vector outcome reported by the harness.
type Result = plugin.Result

// ParseResults checks harness stdout and returns its results; see plugin.ParseResults.
func ParseResults(stdout []byte, nonce string) ([]Result, error) {
	return plugin.ParseResults(stdout, nonce)
}
