// Command burrow derives intent keys from language-neutral function contracts.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/TeamGopher/burrow/contract"
)

const usage = "usage: burrow key <contract.json>"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command line in args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "key" {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	out, err := keyOutput(args[1])
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, out)
	return 0
}

func keyOutput(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	c, err := contract.Load(f)
	if err != nil {
		return "", err
	}
	key, err := c.Key()
	if err != nil {
		return "", err
	}
	canon, err := c.Canonical()
	if err != nil {
		return "", err
	}
	return key.String() + "\n\n" + canon + "\n", nil
}
