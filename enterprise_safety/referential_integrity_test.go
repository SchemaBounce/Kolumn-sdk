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

type integrityStubState struct {
	mu        sync.Mutex
	stmts     []string
	queryErr  func(query string) error
	queryRows func(query string) driver.Rows
}

var (
	integrityStubs    sync.Map
	registerIntegOnce sync.Once
)

type integrityStubDriver struct{}

func (integrityStubDriver) Open(dsn string) (driver.Conn, error) {
	v, ok := integrityStubs.Load(dsn)
	if !ok {
		return nil, errors.New("unknown stub " + dsn)
	}
	return &integrityStubConn{st: v.(*integrityStubState)}, nil
}

type integrityStubConn struct{ st *integrityStubState }

func (c *integrityStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *integrityStubConn) Close() error              { return nil }
func (c *integrityStubConn) Begin() (driver.Tx, error) { return nil, errors.New("no transactions") }

func (c *integrityStubConn) QueryContext(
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
	return &integrityRows{cols: []string{"n"}, rows: [][]driver.Value{{int64(0)}}}, nil
}

func newIntegrityStubDB(t *testing.T) (*sql.DB, *integrityStubState) {
	t.Helper()
	registerIntegOnce.Do(func() { sql.Register("enterprise-safety-integrity-stub", integrityStubDriver{}) })
	st := &integrityStubState{}
	dsn := t.Name()
	integrityStubs.Store(dsn, st)
	t.Cleanup(func() { integrityStubs.Delete(dsn) })
	db, err := sql.Open("enterprise-safety-integrity-stub", dsn)
	if err != nil {
		t.Fatalf("open stub db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, st
}

type integrityRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *integrityRows) Columns() []string { return r.cols }
func (r *integrityRows) Close() error      { return nil }
func (r *integrityRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

// TestRunReferentialIntegrityTestCannotFakePassWithoutChecks verifies that
// RunReferentialIntegrityTest never reports Success=true when no real check
// ran (nil DB, unsupported provider, or failing catalog/integrity query).
func TestRunReferentialIntegrityTestCannotFakePassWithoutChecks(t *testing.T) {
	t.Parallel()

	t.Run("nil db", func(t *testing.T) {
		t.Parallel()
		fw := NewCascadeDeleteTestFramework("postgres")
		res := fw.RunReferentialIntegrityTest(context.Background(), nil)
		if res.Success {
			t.Fatal("RunReferentialIntegrityTest(nil) succeeded, want failure")
		}
		if res.Error == "" {
			t.Fatal("RunReferentialIntegrityTest(nil) returned empty Error")
		}
	})

	t.Run("unsupported provider", func(t *testing.T) {
		t.Parallel()
		db, st := newIntegrityStubDB(t)
		fw := NewCascadeDeleteTestFramework("sqlite")
		res := fw.RunReferentialIntegrityTest(context.Background(), db)
		if res.Success {
			t.Fatal("unsupported provider reported Success=true")
		}
		if !strings.Contains(res.Error, "unsupported provider") {
			t.Errorf("Error = %q, want unsupported provider", res.Error)
		}
		if len(st.stmts) != 0 {
			t.Errorf("executed %d statements for unsupported provider, want 0", len(st.stmts))
		}
	})

	t.Run("catalog query error", func(t *testing.T) {
		t.Parallel()
		db, st := newIntegrityStubDB(t)
		st.queryErr = func(string) error { return errors.New("permission denied") }
		fw := NewCascadeDeleteTestFramework("postgres")
		res := fw.RunReferentialIntegrityTest(context.Background(), db)
		if res.Success {
			t.Fatal("catalog error reported Success=true")
		}
		if !strings.Contains(res.Error, "permission denied") {
			t.Errorf("Error = %q, want permission denied", res.Error)
		}
	})

	t.Run("orphan check query error", func(t *testing.T) {
		t.Parallel()
		db, st := newIntegrityStubDB(t)
		st.queryRows = func(query string) driver.Rows {
			if strings.Contains(query, "pg_constraint") {
				return &integrityRows{
					cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
					rows: [][]driver.Value{
						{"fk_orders_users", "public", "orders", "user_id", "public", "users", "id"},
					},
				}
			}
			return nil
		}
		st.queryErr = func(query string) error {
			if strings.Contains(query, "SELECT COUNT(*)") {
				return errors.New("table locked")
			}
			return nil
		}
		fw := NewCascadeDeleteTestFramework("postgres")
		res := fw.RunReferentialIntegrityTest(context.Background(), db)
		if res.Success {
			t.Fatal("orphan query error reported Success=true")
		}
		if !strings.Contains(res.Error, "fk_orders_users") || !strings.Contains(res.Error, "table locked") {
			t.Errorf("Error = %q, want fk_orders_users and table locked", res.Error)
		}
	})
}

// TestRunReferentialIntegrityTestDetectsOrphans verifies that orphaned rows
// discovered through the FK catalog are reported as integrity violations and
// fail the test for both PostgreSQL and MySQL.
func TestRunReferentialIntegrityTestDetectsOrphans(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"postgres", "mysql"} {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			db, st := newIntegrityStubDB(t)
			st.queryRows = func(query string) driver.Rows {
				if strings.Contains(query, "pg_constraint") || strings.Contains(query, "key_column_usage") {
					return &integrityRows{
						cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
						rows: [][]driver.Value{
							{"fk_orders_customers", "sales", "orders", "customer_id", "sales", "customers", "id"},
						},
					}
				}
				return &integrityRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(4)}}}
			}

			fw := NewCascadeDeleteTestFramework(provider)
			res := fw.RunReferentialIntegrityTest(context.Background(), db)
			if res.Success {
				t.Fatalf("%s: expected failure when orphans exist", provider)
			}
			if res.Error != "" {
				t.Fatalf("%s: unexpected Error %q when violations were collected", provider, res.Error)
			}
			if len(res.IntegrityViolations) != 1 {
				t.Fatalf("%s: got %d violations, want 1", provider, len(res.IntegrityViolations))
			}
			violation := res.IntegrityViolations[0]
			if violation.Type != "orphaned_foreign_key" {
				t.Errorf("%s: Type = %q, want orphaned_foreign_key", provider, violation.Type)
			}
			if !strings.Contains(violation.Description, "fk_orders_customers") ||
				!strings.Contains(violation.Description, "4 orphaned row(s)") {
				t.Errorf("%s: Description = %q, want constraint name and count", provider, violation.Description)
			}
			if fw.Metrics.FailedTests != 1 || fw.Metrics.IntegrityViolations != 1 {
				t.Errorf("%s: Metrics = %+v, want FailedTests=1 IntegrityViolations=1", provider, fw.Metrics)
			}
		})
	}
}

// TestRunReferentialIntegrityTestPassesWhenClean verifies that a database
// where catalog and orphan queries execute and find zero orphans reports
// Success=true.
func TestRunReferentialIntegrityTestPassesWhenClean(t *testing.T) {
	t.Parallel()
	db, st := newIntegrityStubDB(t)
	st.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "pg_constraint") {
			return &integrityRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{"fk_orders_customers", "sales", "orders", "customer_id", "sales", "customers", "id"},
				},
			}
		}
		return &integrityRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	res := fw.RunReferentialIntegrityTest(context.Background(), db)
	if !res.Success {
		t.Fatalf("expected Success=true for clean DB, got Error=%q Violations=%+v", res.Error, res.IntegrityViolations)
	}
	if len(st.stmts) != 2 {
		t.Fatalf("executed %d statements, want 2 (catalog + orphan count)", len(st.stmts))
	}
	want := `SELECT COUNT(*) FROM "sales"."orders" c WHERE c."customer_id" IS NOT NULL ` +
		`AND NOT EXISTS (SELECT 1 FROM "sales"."customers" p WHERE p."id" = c."customer_id")`
	if st.stmts[1] != want {
		t.Errorf("orphan count query =\n%s\nwant\n%s", st.stmts[1], want)
	}
}

// TestBuildOrphanCountQueryQuotesCatalogNames verifies that names read from
// the catalog are quoted as stored, so a mixed-case PostgreSQL table such as
// "Post" is not folded to post, and an embedded quote cannot end the
// identifier.
func TestBuildOrphanCountQueryQuotesCatalogNames(t *testing.T) {
	t.Parallel()

	rel := foreignKeyRelation{
		ConstraintName: "Post_authorId_fkey",
		ChildSchema:    "public",
		ChildTable:     "Post",
		ChildColumns:   []string{"authorId"},
		ParentSchema:   "public",
		ParentTable:    `odd"name`,
		ParentColumns:  []string{"id"},
	}
	tests := []struct {
		provider string
		want     string
	}{
		{
			provider: "postgres",
			want: `SELECT COUNT(*) FROM "public"."Post" c WHERE c."authorId" IS NOT NULL ` +
				`AND NOT EXISTS (SELECT 1 FROM "public"."odd""name" p WHERE p."id" = c."authorId")`,
		},
		{
			provider: "mysql",
			want: "SELECT COUNT(*) FROM `public`.`Post` c WHERE c.`authorId` IS NOT NULL " +
				"AND NOT EXISTS (SELECT 1 FROM `public`.`odd\"name` p WHERE p.`id` = c.`authorId`)",
		},
	}
	for _, tc := range tests {
		got, err := buildOrphanCountQuery(tc.provider, rel)
		if err != nil {
			t.Fatalf("%s: buildOrphanCountQuery error = %v", tc.provider, err)
		}
		if got != tc.want {
			t.Errorf("%s: query =\n%s\nwant\n%s", tc.provider, got, tc.want)
		}
	}

	backtick := rel
	backtick.ParentTable = "odd`name"
	got, err := buildOrphanCountQuery("mysql", backtick)
	if err != nil || !strings.Contains(got, "`public`.`odd``name` p") {
		t.Errorf("mysql backtick name: query = %q, err = %v; want the backtick doubled", got, err)
	}

	fk := func(childSchema, childTable string, childCols, parentCols []string) foreignKeyRelation {
		return foreignKeyRelation{
			ConstraintName: "fk",
			ChildSchema:    childSchema,
			ChildTable:     childTable,
			ChildColumns:   childCols,
			ParentSchema:   "s",
			ParentTable:    "p",
			ParentColumns:  parentCols,
		}
	}
	for name, bad := range map[string]foreignKeyRelation{
		"empty column":  fk("s", "c", []string{""}, []string{"id"}),
		"NUL in table":  fk("s", "c\x00", []string{"a"}, []string{"id"}),
		"empty schema":  fk("", "c", []string{"a"}, []string{"id"}),
		"column counts": fk("s", "c", []string{"a", "b"}, []string{"id"}),
	} {
		if q, err := buildOrphanCountQuery("postgres", bad); err == nil {
			t.Errorf("%s: buildOrphanCountQuery = %q, nil; want an error", name, q)
		}
	}
	if q, err := buildOrphanCountQuery("sqlite", rel); err == nil {
		t.Errorf("unsupported provider: buildOrphanCountQuery = %q, nil; want an error", q)
	}
}

// closeErrRows is a catalog result whose Close fails, as a dropped
// connection can make it do after the last row.
type closeErrRows struct{ integrityRows }

func (r *closeErrRows) Close() error { return errors.New("connection reset while closing rows") }

// TestRunReferentialIntegrityTestReportsCatalogCloseError verifies that an
// error closing the catalog rows fails the check instead of being dropped.
func TestRunReferentialIntegrityTestReportsCatalogCloseError(t *testing.T) {
	t.Parallel()
	db, st := newIntegrityStubDB(t)
	st.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "pg_constraint") {
			return &closeErrRows{integrityRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{"fk_orders_customers", "sales", "orders", "customer_id", "sales", "customers", "id"},
				},
			}}
		}
		return nil
	}

	res := NewCascadeDeleteTestFramework("postgres").RunReferentialIntegrityTest(context.Background(), db)
	if res.Success {
		t.Fatal("RunReferentialIntegrityTest succeeded although closing the catalog rows failed")
	}
	// database/sql reports a Close failure at the end of iteration through
	// rows.Err(); the deferred Close check covers early returns.
	if !strings.Contains(res.Error, "connection reset while closing rows") {
		t.Errorf("Error = %q, want the close failure", res.Error)
	}
}

// TestAllForeignKeysQuerySkipsOtherSessionsTempTables pins the filter that
// keeps another session's temporary tables, which this session cannot read,
// out of the PostgreSQL catalog read.
func TestAllForeignKeysQuerySkipsOtherSessionsTempTables(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"c.conparentid = 0", "NOT pg_is_other_temp_schema(cn.oid)"} {
		if !strings.Contains(pgAllForeignKeysQuery, want) {
			t.Errorf("pgAllForeignKeysQuery lacks %q", want)
		}
	}
}
