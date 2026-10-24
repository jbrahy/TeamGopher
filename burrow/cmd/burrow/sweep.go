package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
)

const sweepAge = 24 * time.Hour

// sweepOutput drops leftover test schemas older than sweepAge and lists each
// dropped name followed by the count.
func sweepOutput(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	dropped, err := catalog.SweepTestSchemas(ctx, pool, sweepAge)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, n := range dropped {
		b.WriteString(n + "\n")
	}
	fmt.Fprintf(&b, "swept %d\n", len(dropped))
	return b.String(), nil
}
