package enterprise_safety

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

type tableRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *tableRows) Columns() []string { return r.cols }
func (r *tableRows) Close() error      { return nil }
func (r *tableRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

// TestDetectOrphanedRecordsUsesCatalogNotHardcodedComments verifies that
// orphan detection queries the database foreign key catalog and detects
// orphans on arbitrary tables (no hard-coded comments/posts table names),
// including composite foreign keys, for both PostgreSQL and MySQL.
func TestDetectOrphanedRecordsUsesCatalogNotHardcodedComments(t *testing.T) {
	t.Parallel()

	for _, provider := range []string{"postgres", "mysql"} {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			db, rec := newRecordingDB(t)
			rec.queryRows = func(query string) driver.Rows {
				if strings.Contains(query, "pg_constraint") || strings.Contains(query, "key_column_usage") {
					return &tableRows{
						cols: []string{
							"constraint_name",
							"child_schema",
							"child_table",
							"child_column",
							"parent_schema",
							"parent_table",
							"parent_column",
						},
						rows: [][]driver.Value{
							// Composite FK: billing.invoice_lines(tenant_id, invoice_id) -> billing.invoices.
							{
								"fk_invoice_lines_invoices", "billing", "invoice_lines",
								"tenant_id", "billing", "invoices", "tenant_id",
							},
							{
								"fk_invoice_lines_invoices", "billing", "invoice_lines",
								"invoice_id", "billing", "invoices", "id",
							},
						},
					}
				}
				return &tableRows{
					cols: []string{"count"},
					rows: [][]driver.Value{{int64(5)}},
				}
			}

			fw := NewCascadeDeleteTestFramework(provider)
			obj := ObjectInfo{
				Type:         "table",
				SchemaName:   "billing",
				DatabaseName: "billing",
				Name:         "invoice_lines",
				Dependencies: []string{"invoices"},
			}

			orphans, err := fw.detectOrphanedRecords(context.Background(), db, obj)
			if err != nil {
				t.Fatalf("%s: detectOrphanedRecords error = %v", provider, err)
			}
			if len(orphans) != 1 {
				t.Fatalf("%s: got %d orphans, want 1", provider, len(orphans))
			}
			if orphans[0].Name != "invoice_lines" ||
				orphans[0].ParentName != "billing.invoices" ||
				orphans[0].OrphanedCount != 5 {
				t.Errorf("%s: orphan = %+v, want invoice_lines -> invoices (count 5)", provider, orphans[0])
			}

			stmts := queries(rec.statements())
			if len(stmts) != 2 {
				t.Fatalf("%s: executed %d queries (%q), want 2 (catalog + count)", provider, len(stmts), stmts)
			}
			q := `"`
			if provider == "mysql" {
				q = "`"
			}
			wantCount := strings.ReplaceAll(`SELECT COUNT(*) FROM "billing"."invoice_lines" c `+
				`WHERE c."tenant_id" IS NOT NULL AND c."invoice_id" IS NOT NULL `+
				`AND NOT EXISTS (SELECT 1 FROM "billing"."invoices" p `+
				`WHERE p."tenant_id" = c."tenant_id" AND p."id" = c."invoice_id")`, `"`, q)
			if stmts[1] != wantCount {
				t.Errorf("%s: orphan count query =\n%s\nwant\n%s", provider, stmts[1], wantCount)
			}
		})
	}
}

// TestDetectOrphanedRecordsFiltersByDependencies verifies that when
// obj.Dependencies names specific parents, unrelated foreign keys on the
// table are skipped.
func TestDetectOrphanedRecordsFiltersByDependencies(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "pg_constraint") {
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{"fk_lines_invoices", "billing", "invoice_lines", "invoice_id", "billing", "invoices", "id"},
					{"fk_lines_products", "billing", "invoice_lines", "product_id", "catalog", "products", "id"},
				},
			}
		}
		return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(3)}}}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	obj := ObjectInfo{
		Type:         "table",
		SchemaName:   "billing",
		Name:         "invoice_lines",
		Dependencies: []string{"catalog.products"},
	}

	orphans, err := fw.detectOrphanedRecords(context.Background(), db, obj)
	if err != nil {
		t.Fatalf("detectOrphanedRecords error = %v", err)
	}
	if len(orphans) != 1 || orphans[0].ParentName != "catalog.products" {
		t.Fatalf("orphans = %+v, want only products", orphans)
	}
}

// TestDetectOrphanedRecordsReportsFailures verifies that a check which could
// not run returns an error instead of an empty list, so it can never read as
// "no orphans".
func TestDetectOrphanedRecordsReportsFailures(t *testing.T) {
	t.Parallel()

	catalog := func(rows ...[]driver.Value) driver.Rows {
		return &tableRows{cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"}, rows: rows}
	}
	obj := ObjectInfo{Type: "table", SchemaName: "billing", Name: "invoice_lines"}

	tests := []struct {
		name      string
		catalog   driver.Rows
		queryErr  func(query string) error
		wantInErr string
	}{
		{
			name:      "catalog query fails",
			queryErr:  func(string) error { return errors.New("permission denied for pg_constraint") },
			wantInErr: "permission denied",
		},
		{
			name: "count query fails",
			catalog: catalog([]driver.Value{
				"fk_lines_invoices", "billing", "invoice_lines", "invoice_id", "billing", "invoices", "id",
			}),
			queryErr: func(query string) error {
				if strings.Contains(query, "SELECT COUNT(*)") {
					return errors.New("canceling statement due to statement timeout")
				}
				return nil
			},
			wantInErr: "fk_lines_invoices",
		},
		{
			name: "catalog returns an empty column name",
			catalog: catalog([]driver.Value{
				"fk_bad", "billing", "invoice_lines", "", "billing", "invoices", "id",
			}),
			wantInErr: "empty identifier",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, rec := newRecordingDB(t)
			rec.queryErr = tc.queryErr
			rec.queryRows = func(query string) driver.Rows {
				if strings.Contains(query, "pg_constraint") && tc.catalog != nil {
					return tc.catalog
				}
				return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}
			}

			fw := NewCascadeDeleteTestFramework("postgres")
			orphans, err := fw.detectOrphanedRecords(context.Background(), db, obj)
			if err == nil {
				t.Fatalf("detectOrphanedRecords = %+v, nil; want an error", orphans)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) || !strings.Contains(err.Error(), "billing.invoice_lines") {
				t.Errorf("error = %q, want it to name billing.invoice_lines and contain %q", err, tc.wantInErr)
			}
		})
	}
}

// TestRunCascadeDeleteTestFailsWhenOrphanCheckFails verifies that the public
// cascade-delete test reports failure, with the reason, when its orphan check
// cannot run.
func TestRunCascadeDeleteTestFailsWhenOrphanCheckFails(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryErr = func(query string) error {
		if strings.Contains(query, "pg_constraint") {
			return errors.New("permission denied for pg_constraint")
		}
		return nil
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	res := fw.RunCascadeDeleteTest(context.Background(), db, CascadeTestScenario{
		Name:          "orders cascade",
		PrimaryObject: ObjectInfo{Type: "table", SchemaName: "billing", Name: "invoices"},
		DependentObjects: []ObjectInfo{
			{Type: "table", SchemaName: "billing", Name: "invoice_lines"},
		},
	})
	if res.Success {
		t.Fatal("RunCascadeDeleteTest succeeded although its orphan check could not run")
	}
	if !strings.Contains(res.Error, "Orphan detection failed") || !strings.Contains(res.Error, "permission denied") {
		t.Errorf("Error = %q, want the orphan detection failure and its cause", res.Error)
	}
}
