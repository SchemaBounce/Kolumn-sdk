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

type mysqlStubState struct {
	queryErr  func(query string) error
	queryRows func(query string) driver.Rows
}

var (
	mysqlStubs        sync.Map
	registerMySQLOnce sync.Once
)

type mysqlStubDriver struct{}

func (mysqlStubDriver) Open(dsn string) (driver.Conn, error) {
	v, ok := mysqlStubs.Load(dsn)
	if !ok {
		return nil, errors.New("unknown stub " + dsn)
	}
	return &mysqlStubConn{st: v.(*mysqlStubState)}, nil
}

type mysqlStubConn struct{ st *mysqlStubState }

func (c *mysqlStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *mysqlStubConn) Close() error              { return nil }
func (c *mysqlStubConn) Begin() (driver.Tx, error) { return nil, errors.New("no transactions") }

func (c *mysqlStubConn) QueryContext(
	_ context.Context, query string, _ []driver.NamedValue,
) (driver.Rows, error) {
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
	return &fixedRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(7)}}}, nil
}

func newMySQLStubDB(t *testing.T) (*sql.DB, *mysqlStubState) {
	t.Helper()
	registerMySQLOnce.Do(func() { sql.Register("enterprise-safety-mysql-stub", mysqlStubDriver{}) })
	st := &mysqlStubState{}
	dsn := t.Name()
	mysqlStubs.Store(dsn, st)
	t.Cleanup(func() { mysqlStubs.Delete(dsn) })
	db, err := sql.Open("enterprise-safety-mysql-stub", dsn)
	if err != nil {
		t.Fatalf("open stub db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, st
}

type fixedRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *fixedRows) Columns() []string { return r.cols }
func (r *fixedRows) Close() error      { return nil }
func (r *fixedRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

// TestMySQLChecksumQueryErrorIsReturned verifies that a failing CHECKSUM TABLE
// query returns a wrapped error naming the table rather than silently producing
// an empty checksum.
func TestMySQLChecksumQueryErrorIsReturned(t *testing.T) {
	t.Parallel()
	db, st := newMySQLStubDB(t)
	st.queryErr = func(query string) error {
		if strings.HasPrefix(query, "CHECKSUM TABLE") {
			return errors.New("SELECT command denied to user")
		}
		return nil
	}
	f := NewBackupIntegrityFramework("mysql", t.TempDir())

	_, _, _, err := f.getTableDataInfo(db, ObjectReference{Type: "table", DatabaseName: "shop", Name: "orders"})
	if err == nil {
		t.Fatal("getTableDataInfo returned nil error, want CHECKSUM TABLE failure")
	}
	if !strings.Contains(err.Error(), "shop.orders") || !strings.Contains(err.Error(), "SELECT command denied") {
		t.Fatalf("getTableDataInfo error = %v, want table name and underlying error", err)
	}
}

// TestMySQLChecksumNullReturnsError verifies that a NULL CHECKSUM TABLE result
// (which MySQL returns when a table does not exist) fails instead of leaving
// DataChecksum empty.
func TestMySQLChecksumNullReturnsError(t *testing.T) {
	t.Parallel()
	db, st := newMySQLStubDB(t)
	st.queryRows = func(query string) driver.Rows {
		if strings.HasPrefix(query, "CHECKSUM TABLE") {
			return &fixedRows{
				cols: []string{"Table", "Checksum"},
				rows: [][]driver.Value{{"shop.orders", nil}},
			}
		}
		return nil
	}
	f := NewBackupIntegrityFramework("mysql", t.TempDir())

	_, _, _, err := f.getTableDataInfo(db, ObjectReference{Type: "table", DatabaseName: "shop", Name: "orders"})
	if err == nil {
		t.Fatal("getTableDataInfo returned nil error for NULL checksum, want table-not-found error")
	}
	if !strings.Contains(err.Error(), "shop.orders") || !strings.Contains(err.Error(), "table not found") {
		t.Fatalf("getTableDataInfo error = %v, want shop.orders and table not found", err)
	}
}

// TestMySQLChecksumSuccess verifies that a valid CHECKSUM TABLE row populates
// the returned checksum and row count.
func TestMySQLChecksumSuccess(t *testing.T) {
	t.Parallel()
	db, st := newMySQLStubDB(t)
	st.queryRows = func(query string) driver.Rows {
		if strings.HasPrefix(query, "CHECKSUM TABLE") {
			return &fixedRows{
				cols: []string{"Table", "Checksum"},
				rows: [][]driver.Value{{"shop.orders", "3141592653"}},
			}
		}
		return nil
	}
	f := NewBackupIntegrityFramework("mysql", t.TempDir())

	obj := ObjectReference{Type: "table", DatabaseName: "shop", Name: "orders"}
	checksum, rowCount, _, err := f.getTableDataInfo(db, obj)
	if err != nil {
		t.Fatalf("getTableDataInfo: %v", err)
	}
	if checksum != "3141592653" || rowCount != 7 {
		t.Errorf("getTableDataInfo = checksum %q, rows %d; want 3141592653 and 7", checksum, rowCount)
	}
}
