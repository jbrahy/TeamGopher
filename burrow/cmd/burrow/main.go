// Command burrow derives intent keys from language-neutral function contracts.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/jackc/pgx/v5/pgxpool"
)

const usage = `usage: burrow <command>
  key <contract.json>
  store <contract.json>
  find <contract.json>
  migrate`

const commandTimeout = 30 * time.Second

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command line in args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if !validArgs(args) {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	var out string
	var err error
	switch args[0] {
	case "key":
		out, err = keyOutput(args[1])
	case "migrate":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			if err := catalog.Migrate(ctx, pool); err != nil {
				return "", err
			}
			return "migrated\n", nil
		})
	case "store":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return storeOutput(ctx, pool, args[1])
		})
	case "find":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return findOutput(ctx, pool, args[1])
		})
	}
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, out)
	return 0
}

func validArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "key", "store", "find":
		return len(args) == 2
	case "migrate":
		return len(args) == 1
	}
	return false
}

// withPool opens a pool from BURROW_DSN, runs fn under a command timeout and
// closes the pool. The DSN is never included in an error.
func withPool(fn func(context.Context, *pgxpool.Pool) (string, error)) (string, error) {
	dsn := os.Getenv("BURROW_DSN")
	if dsn == "" {
		return "", errors.New("BURROW_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return "", errors.New("invalid BURROW_DSN")
	}
	defer pool.Close()
	return fn(ctx, pool)
}

func loadContract(path string) (contract.Contract, error) {
	f, err := os.Open(path)
	if err != nil {
		return contract.Contract{}, err
	}
	defer f.Close()
	return contract.Load(f)
}

func storeOutput(ctx context.Context, pool *pgxpool.Pool, path string) (string, error) {
	c, err := loadContract(path)
	if err != nil {
		return "", err
	}
	key, created, err := catalog.NewStore(pool).Put(ctx, c)
	if err != nil {
		return "", err
	}
	verb := "exists"
	if created {
		verb = "created"
	}
	return verb + " " + key.String() + "\n", nil
}

func findOutput(ctx context.Context, pool *pgxpool.Pool, path string) (string, error) {
	c, err := loadContract(path)
	if err != nil {
		return "", err
	}
	key, err := c.Key()
	if err != nil {
		return "", err
	}
	if _, err := catalog.NewStore(pool).Get(ctx, key.Hash); err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			return "not found\n", nil
		}
		return "", err
	}
	return "found " + key.String() + "\n", nil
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
