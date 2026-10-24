package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
)

const sweepAge = 24 * time.Hour

// sweepFn is the sweep run by the command; tests replace it.
var sweepFn = catalog.SweepTestSchemas

// sweepOutput drops leftover test schemas older than sweepAge. It returns the
// dropped names followed by the count, even when the sweep failed part way,
// and writes a "skipped <name>" line to stderr for each undeterminable one.
func sweepOutput(ctx context.Context, pool *pgxpool.Pool, stderr io.Writer,
	sweep func(context.Context, *pgxpool.Pool, time.Duration) ([]string, []string, error)) (string, error) {
	dropped, skipped, err := sweep(ctx, pool, sweepAge)
	for _, n := range skipped {
		fmt.Fprintf(stderr, "skipped %s\n", n)
	}
	if len(dropped) == 0 && err != nil {
		return "", err
	}
	var b strings.Builder
	for _, n := range dropped {
		b.WriteString(n + "\n")
	}
	fmt.Fprintf(&b, "swept %d\n", len(dropped))
	return b.String(), err
}
