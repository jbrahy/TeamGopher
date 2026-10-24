package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/embed"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Timeouts for "embed --all"; variables so tests can shorten them.
var (
	rowTimeout     = 60 * time.Second
	overallTimeout = 10 * time.Minute
)

const (
	defaultEmbedURL   = "http://10.20.0.2:8084"
	defaultEmbedModel = "nomic-embed-text"
)

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// runEmbed handles "burrow embed <key | --all>" and returns the exit code.
// The embedder configuration is validated before the database is touched.
func runEmbed(arg string, stdout, stderr io.Writer) int {
	e, err := embed.New(envOr("BURROW_EMBED_URL", defaultEmbedURL), envOr("BURROW_EMBED_MODEL", defaultEmbedModel))
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	if arg != "--all" {
		out, err := withPoolTimeout(verifyTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			st := catalog.NewStore(pool)
			key, _, err := resolveKey(ctx, st, arg)
			if err != nil {
				return "", err
			}
			if err := catalog.EmbedFunction(ctx, st, e, key.Hash); err != nil {
				return "", fmt.Errorf("embed %s: %s", key, failureClass(err))
			}
			return "embedded " + key.String() + "\n", nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "burrow: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, out)
		return 0
	}
	var done, failed int
	out, err := withPoolTimeout(overallTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
		st := catalog.NewStore(pool)
		hashes, err := st.NeedsEmbedding(ctx, e.Model())
		if err != nil {
			return "", err
		}
		done, failed = embedRows(ctx, st, e, hashes, stdout, stderr)
		return fmt.Sprintf("embedded %d, failed %d\n", done, failed), nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, out)
	if failed > 0 {
		return 1
	}
	return 0
}

// embedRows embeds each hash in turn, loading each contract once for both its
// label and its embedding, and returns the counts. Rows past ctx's deadline
// count as failed. Each embedded row prints to stdout, each failure to stderr.
func embedRows(ctx context.Context, st *catalog.Store, e catalog.Embedder, hashes []string, stdout, stderr io.Writer) (done, failed int) {
	for i, h := range hashes {
		if ctx.Err() != nil {
			failed += len(hashes) - i
			fmt.Fprintf(stderr, "failed %d remaining: timeout\n", len(hashes)-i)
			break
		}
		label := h[:12]
		rowCtx, cancel := context.WithTimeout(ctx, rowTimeout)
		c, err := st.Get(rowCtx, h)
		if err == nil {
			if k, kerr := c.Key(); kerr == nil {
				k.Hash = h
				label = k.String()
			}
			err = catalog.EmbedContract(rowCtx, st, e, h, c)
		}
		cancel()
		if err != nil {
			failed++
			fmt.Fprintf(stderr, "failed %s: %s\n", label, failureClass(err))
			continue
		}
		done++
		fmt.Fprintf(stdout, "embedded %s\n", label)
	}
	return done, failed
}

// failureClass names the kind of an embed failure without quoting its text.
func failureClass(err error) string {
	switch {
	case errors.Is(err, catalog.ErrEmbedder):
		return "embedder error"
	case errors.Is(err, catalog.ErrEmbedderTimeout):
		return "embedder timeout"
	case errors.Is(err, catalog.ErrNotFound):
		return "not found"
	}
	var pg *pgconn.PgError
	var ne net.Error
	if errors.As(err, &pg) || errors.As(err, &ne) || errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "database error"
	}
	return "internal error"
}
