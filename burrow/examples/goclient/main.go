// Command goclient is a worked example of the Burrow Go client: look a contract up, report where the function
// would come from, and on a miss ask Burrow to generate it and wait for the result.
//
//	goclient [-body] [-no-generate] <contract.json> [<vectors.json>]
//
// BURROW_URL (default http://127.0.0.1:8085) and BURROW_TOKEN_FILE (default /etc/burrow-token/token) name the
// service and the mode-600 file that holds the bearer token; the token is never printed. Exit codes: 0 done,
// 1 error or a failed job, 2 usage, 3 the job ended unconfirmed (a model-proposed suite waits for a human, as with
// `burrow generate`). The example never confirms a suite on its own.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, out, errw io.Writer, opts ...client.Option) int {
	fs := flag.NewFlagSet("goclient", flag.ContinueOnError)
	fs.SetOutput(errw)
	body := fs.Bool("body", false, "print the served body")
	noGen := fs.Bool("no-generate", false, "stop after the lookup, even on a miss")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fmt.Fprintln(errw, "usage: goclient [-body] [-no-generate] <contract.json> [<vectors.json>]")
		return 2
	}
	if err := walk(fs.Args(), *body, *noGen, getenv, out, opts); err != nil {
		var ue *unconfirmed
		if errors.As(err, &ue) {
			return 3
		}
		fmt.Fprintln(errw, "goclient:", err)
		return 1
	}
	return 0
}

// unconfirmed ends the run with exit 3 after the suite digest has been printed.
type unconfirmed struct{}

func (*unconfirmed) Error() string { return "unconfirmed" }

func envOr(getenv func(string) string, name, def string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return def
}

func walk(files []string, showBody, noGen bool, getenv func(string) string, out io.Writer, opts []client.Option) error {
	ctx := context.Background()
	ct, err := loadContract(files[0])
	if err != nil {
		return err
	}
	var suite vector.Suite
	if len(files) == 2 {
		if suite, err = loadSuite(files[1]); err != nil {
			return err
		}
	}
	cl, err := client.NewFromTokenFile(envOr(getenv, "BURROW_URL", "http://127.0.0.1:8085"),
		envOr(getenv, "BURROW_TOKEN_FILE", "/etc/burrow-token/token"), opts...)
	if err != nil {
		return err
	}

	res, err := cl.Lookup(ctx, ct, "go")
	if err != nil {
		return err
	}
	key := ""
	if res.Key != nil {
		key = *res.Key
	}
	fmt.Fprintf(out, "origin %s key %s\n", res.Origin(), key)
	switch res.Origin() {
	case client.OriginReused:
		// Call the rendering with the STORED contract's input order, which can differ from the one asked with.
		names := make([]string, len(res.Contract.Inputs))
		for i, p := range res.Contract.Inputs {
			names[i] = p.Name
		}
		fmt.Fprintf(out, "inputs %s\n", strings.Join(names, " "))
		fmt.Fprintf(out, "version %d behavior %s\n", res.Rendering.Version, res.Rendering.BehaviorHash)
		if showBody {
			fmt.Fprintln(out, res.Rendering.Body)
		}
		return nil
	case client.OriginNotEligible:
		fmt.Fprintln(out, "not eligible: the contract has effects")
		return nil
	}
	if noGen {
		return nil
	}

	start, err := cl.Generate(ctx, client.GenerateRequest{Contract: ct, Lang: "go", Vectors: suite})
	if err != nil {
		return err
	}
	if start.ID == nil {
		// No job: Generate answered at once (verified, or unconfirmed with a suite waiting).
		return report(ctx, cl, out, start.Status, start.Key, start.Rendering, 0, "")
	}
	fmt.Fprintf(out, "job %s\n", *start.ID)
	st, err := cl.Wait(ctx, *start.ID)
	if err != nil {
		// ErrWaitCapped means the outcome is unknown, not failed.
		return err
	}
	class := ""
	if st.Error != nil {
		class = st.Error.Class
	}
	return report(ctx, cl, out, st.Status, st.Key, st.Rendering, st.Attempts, class)
}

// report prints the end of a generate and returns the error that picks the exit code. A verified status can carry
// no rendering when the served body was replaced since, so the rendering is never assumed.
func report(ctx context.Context, cl *client.Client, out io.Writer, status, key string, r *client.Rendering, attempts int, class string) error {
	switch status {
	case "verified":
		if r == nil {
			fmt.Fprintln(out, "verified, rendering replaced")
		} else {
			fmt.Fprintf(out, "verified v%d\n", r.Version)
		}
		return nil
	case "unconfirmed":
		vr, err := cl.Vectors(ctx, key)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "unconfirmed suite %s\n", vr.SuiteSHA256)
		fmt.Fprintln(out, "review the suite, then confirm with ConfirmVectors")
		return &unconfirmed{}
	}
	fmt.Fprintf(out, "failed %s after %d attempts\n", class, attempts)
	return errors.New("generate failed")
}

func loadContract(path string) (contract.Contract, error) {
	f, err := os.Open(path)
	if err != nil {
		return contract.Contract{}, err
	}
	defer f.Close()
	return contract.Load(f)
}

func loadSuite(path string) (vector.Suite, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return vector.Load(f)
}
