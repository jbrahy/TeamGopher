package catalog

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// throwawayAdmin returns an admin pool on BURROW_TEST_DSN and the DSN; it skips when the DSN is unset.
func throwawayAdmin(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	admin, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	return admin, dsn
}

func newThrowaway(t *testing.T, admin *pgxpool.Pool) string {
	t.Helper()
	schema, err := CreateThrowaway(context.Background(), admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := DropThrowaway(context.Background(), admin, schema); err != nil {
			t.Errorf("drop throwaway: %v", err)
		}
	})
	return schema
}

func TestOpenIsolatedEveryConnection(t *testing.T) {
	admin, dsn := throwawayAdmin(t)
	ctx := context.Background()
	schema := newThrowaway(t, admin)
	pool, err := OpenIsolated(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Hold two connections at once so the second is a new physical connection.
	c1, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Release()
	c2, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Release()
	if c1.Conn().PgConn().PID() == c2.Conn().PgConn().PID() {
		t.Fatal("the two connections share a backend")
	}
	for i, c := range []*pgxpool.Conn{c1, c2} {
		var got string
		if err := c.QueryRow(ctx, "SELECT current_schema()").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != schema {
			t.Fatalf("connection %d: current_schema %q, want %q", i+1, got, schema)
		}
	}
}

// TestOpenIsolatedChecksEveryNewConnection: once the schema is gone, a new pooled connection would resolve to public;
// it must be refused, not handed out.
func TestOpenIsolatedChecksEveryNewConnection(t *testing.T) {
	admin, dsn := throwawayAdmin(t)
	ctx := context.Background()
	schema := newThrowaway(t, admin)
	pool, err := OpenIsolated(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c1, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Release()
	if err := DropThrowaway(ctx, admin, schema); err != nil {
		t.Fatal(err)
	}
	c2, err := pool.Acquire(ctx)
	if err == nil {
		c2.Release()
		t.Fatal("second connection handed out after the schema was dropped")
	}
	if !errors.Is(err, ErrNotIsolated) {
		t.Fatalf("err %v, want ErrNotIsolated", err)
	}
}

func TestOpenIsolatedRefusesMissingSchema(t *testing.T) {
	_, dsn := throwawayAdmin(t)
	_, err := OpenIsolated(context.Background(), dsn, "burrow_test_00000000000000ff")
	if !errors.Is(err, ErrNotIsolated) || !strings.Contains(err.Error(), `current_schema is "public"`) {
		t.Fatalf("err %v", err)
	}
}

// TestThrowawayErrorsHideDSN: connection errors name neither the user, the database nor the host.
func TestThrowawayErrorsHideDSN(t *testing.T) {
	_, dsn := throwawayAdmin(t)
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		t.Skip("BURROW_TEST_DSN is not a URL")
	}
	u.User = url.User("nosuchuser9z")
	u.Path = "/nosuchdb9z"
	bad := u.String()
	ctx := context.Background()
	check := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", what)
		}
		for _, leak := range []string{"nosuchuser9z", "nosuchdb9z", u.Hostname(), u.Query().Get("host")} {
			if leak != "" && strings.Contains(err.Error(), leak) {
				t.Fatalf("%s: error %q contains %q", what, err, leak)
			}
		}
	}
	_, err = OpenIsolated(ctx, bad, "burrow_test_00000000000000ff")
	check("open isolated", err)
	admin, err := pgxpool.New(ctx, bad)
	if err != nil {
		t.Fatal("parse bad dsn")
	}
	defer admin.Close()
	_, err = CreateThrowaway(ctx, admin)
	check("create throwaway", err)
	check("drop throwaway", DropThrowaway(ctx, admin, "burrow_test_00000000000000ff"))
	_, err = VectorExtensionSchema(ctx, admin)
	check("vector extension schema", err)
}

func TestVectorExtensionSchema(t *testing.T) {
	admin, _ := throwawayAdmin(t)
	got, err := VectorExtensionSchema(context.Background(), admin)
	if err != nil || got != "public" {
		t.Fatalf("schema %q err %v, want public", got, err)
	}
}
