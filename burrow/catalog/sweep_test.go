package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func randomSchemaName(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return testSchemaPrefix + hex.EncodeToString(buf)
}

// mkSchema creates schema name and registers a cleanup that drops it if the
// sweep did not.
func mkSchema(t *testing.T, pool *pgxpool.Pool, name string, stmts ...string) {
	t.Helper()
	mkSchemaStamped(t, pool, name, "", stmts...)
}

// stampAt is the creation comment for a schema created at t.
func stampAt(at time.Time) string {
	return "burrow_test_created=" + at.UTC().Format(time.RFC3339)
}

// mkSchemaStamped is mkSchema with the schema comment set to comment when it
// is not empty.
func mkSchemaStamped(t *testing.T, pool *pgxpool.Pool, name, comment string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	id := pgx.Identifier{name}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+id); err != nil {
		t.Fatalf("create schema failed: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+id+" CASCADE") })
	if comment != "" {
		setComment(t, pool, name, comment)
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, strings.ReplaceAll(s, "$S", id)); err != nil {
			t.Fatalf("setup %q failed: %v", s, err)
		}
	}
}

func schemaExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(),
		`select exists (select 1 from pg_namespace where nspname = $1)`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func setComment(t *testing.T, pool *pgxpool.Pool, name, comment string) {
	t.Helper()
	if strings.Contains(comment, "'") {
		t.Fatal("comment must not contain a quote")
	}
	if _, err := pool.Exec(context.Background(), "COMMENT ON SCHEMA "+pgx.Identifier{name}.Sanitize()+" IS '"+comment+"'"); err != nil {
		t.Fatalf("comment schema failed: %v", err)
	}
}

const migTable = `CREATE TABLE $S.schema_migrations (version text primary key, applied_at timestamptz not null default now())`

func TestSweepTestSchemas(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	now := time.Now()

	stampedFresh, stampedAged := randomSchemaName(t), randomSchemaName(t)
	unstampedEmpty, unstampedRel := randomSchemaName(t), randomSchemaName(t)
	unstampedAgedMig, unstampedFreshMig := randomSchemaName(t), randomSchemaName(t)
	malformed, emptyMig := randomSchemaName(t), randomSchemaName(t)
	mkSchemaStamped(t, pool, stampedFresh, stampAt(now))
	mkSchemaStamped(t, pool, stampedAged, stampAt(now))
	setComment(t, pool, stampedAged, stampAt(now.Add(-72*time.Hour)))
	mkSchema(t, pool, unstampedEmpty)
	mkSchema(t, pool, unstampedRel, `CREATE TABLE $S.t (x int)`)
	mkSchema(t, pool, unstampedAgedMig, migTable,
		`INSERT INTO $S.schema_migrations (version, applied_at) VALUES ('0001', now() - interval '3 days'), ('0002', now())`)
	mkSchema(t, pool, unstampedFreshMig, migTable, `INSERT INTO $S.schema_migrations (version) VALUES ('0001')`)
	mkSchema(t, pool, emptyMig, migTable)
	mkSchemaStamped(t, pool, malformed, "burrow_test_created=yesterday")

	keepNames := []string{
		"burrow_test_xyz",
		randomSchemaName(t) + "x",
		"x" + randomSchemaName(t),
		strings.ToUpper(randomSchemaName(t)),
		"burrow_other_" + strings.TrimPrefix(randomSchemaName(t), testSchemaPrefix),
	}
	for _, n := range keepNames {
		mkSchemaStamped(t, pool, n, stampAt(now.Add(-720*time.Hour)), migTable)
	}

	dropped, skipped, err := SweepTestSchemas(ctx, pool, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{stampedAged, unstampedAgedMig} {
		if !slices.Contains(dropped, want) || schemaExists(t, pool, want) {
			t.Errorf("%s not dropped", want)
		}
	}
	kept := []string{stampedFresh, unstampedEmpty, unstampedRel, unstampedFreshMig, emptyMig, malformed}
	for _, n := range kept {
		if slices.Contains(dropped, n) || !schemaExists(t, pool, n) {
			t.Errorf("%s was dropped", n)
		}
	}
	for _, n := range []string{unstampedEmpty, unstampedRel, emptyMig, malformed} {
		if !slices.Contains(skipped, n) {
			t.Errorf("%s not listed as skipped", n)
		}
	}
	for _, n := range []string{stampedFresh, unstampedFreshMig, stampedAged} {
		if slices.Contains(skipped, n) {
			t.Errorf("%s listed as skipped", n)
		}
	}
	for _, n := range append([]string{"public", "information_schema"}, keepNames...) {
		if slices.Contains(dropped, n) || slices.Contains(skipped, n) || !schemaExists(t, pool, n) {
			t.Errorf("%s was touched", n)
		}
	}
	for _, d := range append(slices.Clone(dropped), skipped...) {
		if !sweepNameRE.MatchString(d) {
			t.Errorf("reported non-matching name %q", d)
		}
	}
	again, _, err := SweepTestSchemas(ctx, pool, 24*time.Hour)
	if err != nil || slices.Contains(again, stampedAged) {
		t.Fatalf("second sweep %v %v", again, err)
	}
}

func TestSweepTestSchemasRefusesShortThreshold(t *testing.T) {
	pool := newTestPool(t)
	name := randomSchemaName(t)
	mkSchemaStamped(t, pool, name, stampAt(time.Now().Add(-72*time.Hour)))
	for _, d := range []time.Duration{30 * time.Minute, 0, -time.Hour, time.Hour - time.Nanosecond} {
		if got, sk, err := SweepTestSchemas(context.Background(), pool, d); err == nil || got != nil || sk != nil {
			t.Errorf("%v: got %v, %v, %v; want an error", d, got, sk, err)
		}
	}
	if !schemaExists(t, pool, name) {
		t.Fatal("schema dropped by a refused sweep")
	}
}

func TestSweepSkipsUninspectableAndStopsOnDropError(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	old := stampAt(time.Now().Add(-72 * time.Hour))
	// fixed prefixes fix the listing order: bad < names[0] < names[1] < names[2]
	sfx := strings.TrimPrefix(randomSchemaName(t), testSchemaPrefix)[:15]
	names := []string{testSchemaPrefix + "1" + sfx, testSchemaPrefix + "2" + sfx, testSchemaPrefix + "3" + sfx}
	for _, n := range names {
		mkSchemaStamped(t, pool, n, old)
	}
	// a migrations table whose applied_at cannot be read: the schema is skipped
	bad := testSchemaPrefix + "0" + sfx
	mkSchema(t, pool, bad, `CREATE TABLE $S.schema_migrations (version text, applied_at text)`,
		`INSERT INTO $S.schema_migrations VALUES ('1', 'not a time')`)
	// the query is min(text), which scans fine as text but not as a time
	dropped, skipped, err := sweep(ctx, pool, 24*time.Hour, func(_ context.Context, _ *pgxpool.Pool, name string) error {
		if name == names[1] {
			return errors.New("boom")
		}
		return dropTestSchema(ctx, pool, name)
	})
	if err == nil || !strings.Contains(err.Error(), names[1]) {
		t.Fatalf("err = %v", err)
	}
	if !slices.Contains(skipped, bad) || !schemaExists(t, pool, bad) {
		t.Errorf("uninspectable schema not skipped: %v", skipped)
	}
	if slices.Contains(dropped, names[1]) || !schemaExists(t, pool, names[1]) {
		t.Errorf("failed schema reported dropped")
	}
	if !slices.Contains(dropped, names[0]) || schemaExists(t, pool, names[0]) {
		t.Errorf("schema before the failure not dropped: %v", dropped)
	}
	if slices.Contains(dropped, names[2]) {
		t.Errorf("sweep continued past a failed drop")
	}
}

func TestSweepCancelledContextReturnsError(t *testing.T) {
	pool := newTestPool(t)
	name := randomSchemaName(t)
	mkSchema(t, pool, name, migTable, `INSERT INTO $S.schema_migrations (version) VALUES ('0001')`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, skipped, err := sweep(ctx, pool, 24*time.Hour, dropTestSchema)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if slices.Contains(skipped, name) || !schemaExists(t, pool, name) {
		t.Errorf("cancelled schema skipped or dropped: %v", skipped)
	}
}

// cancelOnInspect cancels a context when the sweep starts inspecting a schema.
type cancelOnInspect struct{ cancel context.CancelFunc }

func (c cancelOnInspect) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "to_regclass") {
		c.cancel()
	}
	return ctx
}

func (cancelOnInspect) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSweepCancelDuringInspectionReturnsError(t *testing.T) {
	base := newTestPool(t)
	name := randomSchemaName(t)
	mkSchema(t, base, name, migTable, `INSERT INTO $S.schema_migrations (version) VALUES ('0001')`)
	cfg, err := pgxpool.ParseConfig(os.Getenv("BURROW_TEST_DSN"))
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg.ConnConfig.Tracer = cancelOnInspect{cancel}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal("connect failed")
	}
	defer pool.Close()
	dropped, skipped, err := sweep(ctx, pool, 24*time.Hour, dropTestSchema)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(dropped) != 0 || slices.Contains(skipped, name) || !schemaExists(t, base, name) {
		t.Errorf("dropped %v skipped %v", dropped, skipped)
	}
}

func TestSweepKeepsAndSkipsFutureSchemas(t *testing.T) {
	pool := newTestPool(t)
	future, futureMig := randomSchemaName(t), randomSchemaName(t)
	mkSchemaStamped(t, pool, future, stampAt(time.Now().Add(24*time.Hour)))
	mkSchema(t, pool, futureMig, migTable,
		`INSERT INTO $S.schema_migrations (version) VALUES ('0001')`,
		`UPDATE $S.schema_migrations SET applied_at = now() + interval '1 day'`)
	dropped, skipped, err := SweepTestSchemas(context.Background(), pool, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{future, futureMig} {
		if slices.Contains(dropped, n) || !schemaExists(t, pool, n) {
			t.Errorf("%s dropped", n)
		}
		if !slices.Contains(skipped, n) {
			t.Errorf("%s not listed as skipped", n)
		}
	}
}
