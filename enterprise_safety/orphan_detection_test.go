package enterprise_safety

import (
	"context"
	"database/sql/driver"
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

			orphans := fw.detectOrphanedRecords(context.Background(), db, obj)
			if len(orphans) != 1 {
				t.Fatalf("%s: got %d orphans, want 1", provider, len(orphans))
			}
			if orphans[0].Name != "invoice_lines" ||
				orphans[0].ParentName != "invoices" ||
				orphans[0].OrphanedCount != 5 {
				t.Errorf("%s: orphan = %+v, want invoice_lines -> invoices (count 5)", provider, orphans[0])
			}

			stmts := queries(rec.statements())
			if len(stmts) != 2 {
				t.Fatalf("%s: executed %d queries (%q), want 2 (catalog + count)", provider, len(stmts), stmts)
			}
			wantCount := "SELECT COUNT(*) FROM billing.invoice_lines c " +
				"WHERE c.tenant_id IS NOT NULL AND c.invoice_id IS NOT NULL " +
				"AND NOT EXISTS (SELECT 1 FROM billing.invoices p " +
				"WHERE p.tenant_id = c.tenant_id AND p.id = c.invoice_id)"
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

	orphans := fw.detectOrphanedRecords(context.Background(), db, obj)
	if len(orphans) != 1 || orphans[0].ParentName != "products" {
		t.Fatalf("orphans = %+v, want only products", orphans)
	}
}

// TestDetectOrphanedRecordsSkipsUnsafeCatalogIdentifiers verifies that an
// unsafe identifier returned by a catalog never reaches dynamic SQL.
func TestDetectOrphanedRecordsSkipsUnsafeCatalogIdentifiers(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "pg_constraint") {
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{"fk_bad", "billing", "invoice_lines", "invoice_id; DROP TABLE x", "billing", "invoices", "id"},
				},
			}
		}
		return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(1)}}}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	orphans := fw.detectOrphanedRecords(context.Background(), db, ObjectInfo{
		Type:       "table",
		SchemaName: "billing",
		Name:       "invoice_lines",
	})
	if len(orphans) != 0 {
		t.Fatalf("orphans = %+v, want empty when catalog identifier is unsafe", orphans)
	}
	if got := len(rec.statements()); got != 1 {
		t.Errorf("executed %d statements, want only the catalog query", got)
	}
}
