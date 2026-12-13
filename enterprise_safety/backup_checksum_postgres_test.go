package enterprise_safety

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq" // PostgreSQL driver for the live checksum test
)

// postgresTestDSNEnv names the environment variable that points the live
// checksum test at a throwaway PostgreSQL. The test creates and drops its own
// table there. Without it the test is skipped, so `go test ./...` never dials
// the network.
const postgresTestDSNEnv = "KOLUMN_SDK_TEST_POSTGRES_DSN"

// goldenPostgresChecksum is the checksum of the rows checksumTestRows inserts.
// It pins the checksum format: if it changes, every checksum a caller has
// stored changes with it, so a change here must be deliberate.
const goldenPostgresChecksum = "59c145ccdd6b98fc20bb9b4bbab1aa57" // pragma: allowlist secret

// checksumTestRows covers every type whose text form depends on a session
// setting: timestamptz (TimeZone, DateStyle), date (DateStyle), interval
// (IntervalStyle), float8 (extra_float_digits), bytea (bytea_output) and
// money (lc_monetary). Rows 2 and 3 are identical, so the test can check that
// duplicates do not cancel out.
const checksumTestRows = `
	INSERT INTO %s (id, ts, d, iv, f, b, m, note) VALUES
		(1, '2024-03-10 01:30:00+00', '2024-03-10', '1 day 02:03:04', 0.1, '\xdeadbeef', 1234.56, 'first'),
		(2, '2023-12-31 23:59:59.123456+00', '1999-01-08', '-3 months 4 days', 1e-300, '\x00ff', -0.01, NULL),
		(2, '2023-12-31 23:59:59.123456+00', '1999-01-08', '-3 months 4 days', 1e-300, '\x00ff', -0.01, NULL),
		(4, '1970-01-01 00:00:00+00', '2000-02-29', '1 year 2 mons 00:00:00.5', 2.0/3, '', 0, 'üñí')`

// TestPostgresChecksumIsSessionIndependentLive is the check issue #33 asks
// for: the same rows, read from two sessions whose DateStyle, TimeZone,
// IntervalStyle, extra_float_digits and bytea_output all differ, must give
// one checksum, on a real PostgreSQL. lc_monetary is not varied: the stock
// postgres image has no second locale that prints money differently. Its
// SET LOCAL is checked by TestPostgresChecksumQueryPinsSessionAndAvoidsStringAgg.
//
// Run it against a throwaway server, for example:
//
//	docker run -d --rm --name pg -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1:55432:5432 postgres:16
//	KOLUMN_SDK_TEST_POSTGRES_DSN='postgres://postgres@127.0.0.1:55432/postgres?sslmode=disable' \
//	  go test -run Live ./enterprise_safety/
func TestPostgresChecksumIsSessionIndependentLive(t *testing.T) {
	dsn := os.Getenv(postgresTestDSNEnv)
	if dsn == "" {
		t.Skipf("%s is not set; skipping the live PostgreSQL checksum test", postgresTestDSNEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// One connection per pool, so a session-level SET stays on the
	// connection that the checksum then runs on.
	tokyo := openPostgresSession(ctx, t, dsn,
		"SET DateStyle = 'German, DMY'",
		"SET TimeZone = 'Asia/Tokyo'",
		"SET IntervalStyle = 'sql_standard'",
		"SET extra_float_digits = 0",
		"SET bytea_output = 'escape'",
	)
	losAngeles := openPostgresSession(ctx, t, dsn,
		"SET DateStyle = 'SQL, MDY'",
		"SET TimeZone = 'America/Los_Angeles'",
		"SET IntervalStyle = 'iso_8601'",
		"SET extra_float_digits = 1",
		"SET bytea_output = 'hex'",
	)

	table := fmt.Sprintf("kolumn_sdk_checksum_%d", time.Now().UnixNano())
	name := "public." + table
	mustExec(ctx, t, tokyo, fmt.Sprintf(`CREATE TABLE %s (
		id int, ts timestamptz, d date, iv interval, f float8, b bytea, m money, note text)`, name))
	t.Cleanup(func() {
		if _, err := tokyo.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+name); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	mustExec(ctx, t, tokyo, fmt.Sprintf(checksumTestRows, name))

	// Without pinning, the two sessions really do print the rows
	// differently; otherwise this test could not tell pinned from unpinned.
	rawText := fmt.Sprintf(`SELECT string_agg(CAST((t.*) AS text), '|' ORDER BY id) FROM %s t`, name)
	tokyoText, laText := queryString(ctx, t, tokyo, rawText), queryString(ctx, t, losAngeles, rawText)
	if tokyoText == laText {
		t.Fatalf("both sessions print the rows as %q; the session settings did not take effect", tokyoText)
	}

	f := NewBackupIntegrityFramework("postgres", t.TempDir())
	ref := ObjectReference{Type: "table", SchemaName: "public", Name: table}

	tokyoSum, tokyoRows, _, err := f.getTableDataInfoContext(ctx, tokyo, ref)
	if err != nil {
		t.Fatalf("checksum from the Tokyo session: %v", err)
	}
	laSum, laRows, _, err := f.getTableDataInfoContext(ctx, losAngeles, ref)
	if err != nil {
		t.Fatalf("checksum from the Los Angeles session: %v", err)
	}
	if tokyoSum != laSum || tokyoRows != laRows {
		t.Fatalf("same rows, different sessions: Tokyo (%s, %d rows), Los Angeles (%s, %d rows)",
			tokyoSum, tokyoRows, laSum, laRows)
	}
	if tokyoRows != 4 {
		t.Errorf("row count = %d, want 4", tokyoRows)
	}
	if tokyoSum != goldenPostgresChecksum {
		t.Errorf("checksum = %s, want %s; the checksum format changed", tokyoSum, goldenPostgresChecksum)
	}

	// SET LOCAL ends with the transaction: the caller's settings survive.
	if tz := queryString(ctx, t, tokyo, "SHOW TimeZone"); tz != "Asia/Tokyo" {
		t.Errorf("TimeZone after the checksum = %q, want the session's own Asia/Tokyo", tz)
	}
	if ds := queryString(ctx, t, tokyo, "SHOW DateStyle"); ds != "German, DMY" {
		t.Errorf("DateStyle after the checksum = %q, want the session's own German, DMY", ds)
	}

	// Removing one of two identical rows changes the checksum.
	mustExec(ctx, t, tokyo, fmt.Sprintf(`DELETE FROM %s WHERE ctid = (SELECT min(ctid) FROM %s WHERE id = 2)`, name, name))
	oneDup, rows, _, err := f.getTableDataInfoContext(ctx, losAngeles, ref)
	if err != nil {
		t.Fatalf("checksum after removing a duplicate: %v", err)
	}
	if rows != 3 || oneDup == tokyoSum {
		t.Errorf("after removing a duplicate row: checksum %s (before %s), %d rows; want a new checksum and 3 rows",
			oneDup, tokyoSum, rows)
	}

	// An empty table still gets a checksum, distinct from a non-empty one.
	mustExec(ctx, t, tokyo, "DELETE FROM "+name)
	empty, rows, _, err := f.getTableDataInfoContext(ctx, tokyo, ref)
	if err != nil {
		t.Fatalf("checksum of the empty table: %v", err)
	}
	if rows != 0 || empty == "" || empty == oneDup {
		t.Errorf("empty table: checksum %q, %d rows; want a non-empty checksum of its own and 0 rows", empty, rows)
	}
}

func openPostgresSession(ctx context.Context, t *testing.T, dsn string, settings ...string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open PostgreSQL: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	for _, stmt := range settings {
		mustExec(ctx, t, db, stmt)
	}
	return db
}

func mustExec(ctx context.Context, t *testing.T, db *sql.DB, stmt string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

func queryString(ctx context.Context, t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	var s string
	if err := db.QueryRowContext(ctx, query).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}
