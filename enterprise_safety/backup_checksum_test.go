package enterprise_safety

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

type pgChecksumStubState struct {
	mu          sync.Mutex
	stmts       []string
	execErr     error
	queryErr    func(query string) error
	queryRows   func(query string) driver.Rows
	txOpts      []driver.TxOptions
	txRollbacks int
}

var (
	pgChecksumStubs    sync.Map
	registerPGStubOnce sync.Once
)

type pgChecksumStubDriver struct{}

func (pgChecksumStubDriver) Open(dsn string) (driver.Conn, error) {
	v, ok := pgChecksumStubs.Load(dsn)
	if !ok {
		return nil, errors.New("unknown stub " + dsn)
	}
	return &pgChecksumStubConn{st: v.(*pgChecksumStubState)}, nil
}

type pgChecksumStubConn struct{ st *pgChecksumStubState }

func (c *pgChecksumStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *pgChecksumStubConn) Close() error              { return nil }
func (c *pgChecksumStubConn) Begin() (driver.Tx, error) { return &pgChecksumStubTx{st: c.st}, nil }
func (c *pgChecksumStubConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.st.mu.Lock()
	c.st.txOpts = append(c.st.txOpts, opts)
	c.st.mu.Unlock()
	return &pgChecksumStubTx{st: c.st}, nil
}

func (c *pgChecksumStubConn) ExecContext(
	_ context.Context, query string, _ []driver.NamedValue,
) (driver.Result, error) {
	c.st.mu.Lock()
	c.st.stmts = append(c.st.stmts, query)
	c.st.mu.Unlock()
	if c.st.execErr != nil {
		return nil, c.st.execErr
	}
	return driver.RowsAffected(0), nil
}

func (c *pgChecksumStubConn) QueryContext(
	_ context.Context, query string, _ []driver.NamedValue,
) (driver.Rows, error) {
	c.st.mu.Lock()
	c.st.stmts = append(c.st.stmts, query)
	c.st.mu.Unlock()
	if c.st.queryErr != nil {
		if err := c.st.queryErr(query); err != nil {
			return nil, err
		}
	}
	if c.st.queryRows != nil {
		if rows := c.st.queryRows(query); rows != nil {
			return rows, nil
		}
	}
	return &pgChecksumRows{count: 7, checksum: "7"}, nil
}

type pgChecksumStubTx struct{ st *pgChecksumStubState }

func (tx *pgChecksumStubTx) Commit() error { return nil }
func (tx *pgChecksumStubTx) Rollback() error {
	tx.st.mu.Lock()
	tx.st.txRollbacks++
	tx.st.mu.Unlock()
	return nil
}

func newPGChecksumStubDB(t *testing.T) (*sql.DB, *pgChecksumStubState) {
	t.Helper()
	registerPGStubOnce.Do(func() { sql.Register("enterprise-safety-pg-checksum-stub", pgChecksumStubDriver{}) })
	st := &pgChecksumStubState{}
	dsn := t.Name()
	pgChecksumStubs.Store(dsn, st)
	t.Cleanup(func() { pgChecksumStubs.Delete(dsn) })
	db, err := sql.Open("enterprise-safety-pg-checksum-stub", dsn)
	if err != nil {
		t.Fatalf("open stub db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, st
}

type pgChecksumRows struct {
	count    int64
	checksum interface{}
	done     bool
}

func (r *pgChecksumRows) Columns() []string { return []string{"count", "md5"} }
func (r *pgChecksumRows) Close() error      { return nil }
func (r *pgChecksumRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.count
	dest[1] = r.checksum
	return nil
}

// TestPostgresChecksumQueryPinsSessionAndAvoidsStringAgg verifies that the
// PostgreSQL checksum runs inside a read-only REPEATABLE READ transaction,
// pins all formatting session settings via SET LOCAL, references the table
// only through alias t, avoids string_agg and ctid, and rolls back cleanly.
func TestPostgresChecksumQueryPinsSessionAndAvoidsStringAgg(t *testing.T) {
	t.Parallel()
	db, st := newPGChecksumStubDB(t)
	st.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "FROM public.orders t") {
			return &pgChecksumRows{count: 42, checksum: "abc123"}
		}
		return nil
	}
	f := NewBackupIntegrityFramework("postgres", t.TempDir())

	orders := ObjectReference{Type: "table", SchemaName: "public", Name: "orders"}
	checksum, rowCount, _, err := f.getTableDataInfo(db, orders)
	if err != nil {
		t.Fatalf("getTableDataInfo: %v", err)
	}
	if rowCount != 42 || checksum != "abc123" {
		t.Errorf("getTableDataInfo = checksum %q, rows %d; want abc123 and 42", checksum, rowCount)
	}

	if len(st.txOpts) != 1 {
		t.Fatalf("BeginTx calls = %d, want 1", len(st.txOpts))
	}
	if !st.txOpts[0].ReadOnly || st.txOpts[0].Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) {
		t.Errorf("txOpts = %+v, want ReadOnly=true and LevelRepeatableRead", st.txOpts[0])
	}
	if st.txRollbacks != 1 {
		t.Errorf("txRollbacks = %d, want 1", st.txRollbacks)
	}

	// Written out as literals, not read from postgresChecksumSessionSettings:
	// comparing against the slice itself would stay green if a setting were
	// deleted from it, which is exactly the regression this guards.
	wantSets := []string{
		"SET LOCAL DateStyle = 'ISO, MDY'",
		"SET LOCAL TimeZone = 'UTC'",
		"SET LOCAL IntervalStyle = 'postgres'",
		"SET LOCAL extra_float_digits = 3",
		"SET LOCAL bytea_output = 'hex'",
		"SET LOCAL lc_monetary = 'C'",
	}
	if len(st.stmts) != len(wantSets)+1 {
		t.Fatalf("statements (%d) = %q, want %d SET LOCAL + 1 checksum query",
			len(st.stmts), st.stmts, len(wantSets))
	}
	for i, wantSet := range wantSets {
		if st.stmts[i] != wantSet {
			t.Errorf("statement[%d] = %q, want %q", i, st.stmts[i], wantSet)
		}
	}

	query := st.stmts[len(st.stmts)-1]
	const from = "FROM public.orders t"
	if strings.Count(query, from) != 1 {
		t.Fatalf("checksum query %q does not read %q exactly once", query, from)
	}
	rest := strings.Replace(query, from, "", 1)
	for _, ref := range []string{"orders", "public"} {
		if strings.Contains(rest, ref) {
			t.Errorf("checksum query names %q outside its FROM clause, which PostgreSQL "+
				"rejects once the table is aliased t:\n%s", ref, query)
		}
	}
	if strings.Contains(query, "ctid") {
		t.Errorf("checksum query orders by ctid, which changes when rows move:\n%s", query)
	}
	if strings.Contains(strings.ToLower(query), "string_agg") {
		t.Errorf("checksum query uses string_agg, which fails above ~33M rows:\n%s", query)
	}
	if got := strings.Count(query, "COALESCE(SUM("); got != 4 {
		t.Errorf("checksum query has %d COALESCE(SUM(...)) chunk sums, want 4:\n%s", got, query)
	}
	// bit_xor exists only from PostgreSQL 14; using it would make the
	// checksum fail on older servers.
	if strings.Contains(strings.ToLower(query), "bit_xor") {
		t.Errorf("checksum query uses bit_xor, which PostgreSQL 13 and older lack:\n%s", query)
	}
}

// TestPostgresChecksumQueryErrorIsReturned verifies that failures on SET LOCAL
// or on the checksum query itself are returned wrapped with the table name.
func TestPostgresChecksumQueryErrorIsReturned(t *testing.T) {
	t.Parallel()
	t.Run("query error", func(t *testing.T) {
		t.Parallel()
		db, st := newPGChecksumStubDB(t)
		st.queryErr = func(query string) error {
			if strings.Contains(query, "FROM public.orders t") {
				return errors.New(`invalid reference to FROM-clause entry for table "orders"`)
			}
			return nil
		}
		f := NewBackupIntegrityFramework("postgres", t.TempDir())

		_, _, _, err := f.getTableDataInfo(db, ObjectReference{Type: "table", SchemaName: "public", Name: "orders"})
		if err == nil || !strings.Contains(err.Error(), "invalid reference") ||
			!strings.Contains(err.Error(), "checksum public.orders:") {
			t.Fatalf("getTableDataInfo error = %v, want the checksum query's error wrapped with public.orders", err)
		}
	})

	t.Run("set local error", func(t *testing.T) {
		t.Parallel()
		db, st := newPGChecksumStubDB(t)
		st.execErr = errors.New("permission denied to set parameter")
		f := NewBackupIntegrityFramework("postgres", t.TempDir())

		_, _, _, err := f.getTableDataInfo(db, ObjectReference{Type: "table", SchemaName: "public", Name: "orders"})
		if err == nil || !strings.Contains(err.Error(), "permission denied") ||
			!strings.Contains(err.Error(), "pin session settings for public.orders") {
			t.Fatalf("getTableDataInfo error = %v, want the SET LOCAL error wrapped with public.orders", err)
		}
	})
}
