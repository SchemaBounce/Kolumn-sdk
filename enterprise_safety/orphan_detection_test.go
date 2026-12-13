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
			if len(stmts) != 3 {
				t.Fatalf("%s: executed %d queries (%q), want 3 (table exists, catalog, count)",
					provider, len(stmts), stmts)
			}
			q := `"`
			if provider == "mysql" {
				q = "`"
			}
			wantCount := strings.ReplaceAll(`SELECT COUNT(*) FROM "billing"."invoice_lines" c `+
				`WHERE c."tenant_id" IS NOT NULL AND c."invoice_id" IS NOT NULL `+
				`AND NOT EXISTS (SELECT 1 FROM "billing"."invoices" p `+
				`WHERE p."tenant_id" = c."tenant_id" AND p."id" = c."invoice_id")`, `"`, q)
			if stmts[2] != wantCount {
				t.Errorf("%s: orphan count query =\n%s\nwant\n%s", provider, stmts[2], wantCount)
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
				if strings.Contains(query, "CASE WHEN EXISTS") {
					return tableExistsRows(1)
				}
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

// tableExistsRows answers the table-exists lookup: 1 when the table exists.
func tableExistsRows(n int64) driver.Rows {
	return &tableRows{cols: []string{"exists"}, rows: [][]driver.Value{{n}}}
}

// TestDetectOrphanedRecordsRefusesUncheckableDependencies verifies that a
// dependency the check cannot match, because the table declares no foreign key
// to it or because it is spelled in a form the matcher does not accept, is an
// error naming the dependency, and that no orphan count runs.
func TestDetectOrphanedRecordsRefusesUncheckableDependencies(t *testing.T) {
	t.Parallel()

	fk := []driver.Value{"fk_comments_posts", "public", "comments", "post_id", "public", "posts", "id"}
	tests := []struct {
		name    string
		catalog [][]driver.Value
		deps    []string
		want    string
	}{
		{name: "no foreign key declared", deps: []string{"posts"}, want: `["posts"]`},
		{name: "different case", catalog: [][]driver.Value{fk}, deps: []string{"Posts"}, want: `["Posts"]`},
		{
			name:    "typed form",
			catalog: [][]driver.Value{fk},
			deps:    []string{"table:public.posts"},
			want:    `["table:public.posts"]`,
		},
		{
			name:    "one of two unmatched",
			catalog: [][]driver.Value{fk},
			deps:    []string{"posts", "authors"},
			want:    `["authors"]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, rec := newRecordingDB(t)
			rec.queryRows = func(query string) driver.Rows {
				switch {
				case strings.Contains(query, "CASE WHEN EXISTS"):
					return tableExistsRows(1)
				case strings.Contains(query, "pg_constraint"):
					return &tableRows{cols: []string{"a", "b", "c", "d", "e", "f", "g"}, rows: tc.catalog}
				}
				return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(9)}}}
			}

			fw := NewCascadeDeleteTestFramework("postgres")
			orphans, err := fw.detectOrphanedRecords(context.Background(), db, ObjectInfo{
				Type: "table", SchemaName: "public", Name: "comments", Dependencies: tc.deps,
			})
			if err == nil {
				t.Fatalf("detectOrphanedRecords = %+v, nil; want an error for dependencies %q", orphans, tc.deps)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "public.comments") {
				t.Errorf("error = %q, want it to name public.comments and %s", err, tc.want)
			}
			for _, q := range queries(rec.statements()) {
				if strings.Contains(q, "SELECT COUNT(*)") {
					t.Errorf("ran an orphan count although a dependency could not be checked: %s", q)
				}
			}
		})
	}
}

// TestDetectOrphanedRecordsMissingTable verifies that a table that does not
// exist is an error, not a table with no foreign keys and so no orphans.
func TestDetectOrphanedRecordsMissingTable(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "CASE WHEN EXISTS") {
			return tableExistsRows(0)
		}
		return &tableRows{cols: []string{"a", "b", "c", "d", "e", "f", "g"}}
	}

	_, err := NewCascadeDeleteTestFramework("postgres").detectOrphanedRecords(context.Background(), db,
		ObjectInfo{Type: "table", SchemaName: "public", Name: "commnets"})
	if err == nil || !strings.Contains(err.Error(), "table not found") {
		t.Fatalf("error = %v, want table not found", err)
	}
	if got := len(rec.statements()); got != 1 {
		t.Errorf("executed %d statements, want only the table lookup", got)
	}
}

// TestDetectOrphanedRecordsEmptySchemaUsesSearchPath verifies that an empty
// SchemaName (PostgreSQL) resolves through the full search_path via
// pg_table_is_visible, an empty DatabaseName (MySQL) resolves through
// DATABASE(), and an error on an unqualified table never prints a leading dot.
func TestDetectOrphanedRecordsEmptySchemaUsesSearchPath(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"postgres", "mysql"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			db, rec := newRecordingDB(t)
			rec.queryRows = func(query string) driver.Rows {
				if strings.Contains(query, "CASE WHEN EXISTS") {
					return tableExistsRows(1)
				}
				return &tableRows{cols: []string{"a", "b", "c", "d", "e", "f", "g"}}
			}

			_, err := NewCascadeDeleteTestFramework(provider).detectOrphanedRecords(context.Background(), db,
				ObjectInfo{Type: "table", Name: "comments"})
			if err != nil {
				t.Fatalf("detectOrphanedRecords error = %v, want empty schema resolution to succeed", err)
			}
			wantToken := "pg_table_is_visible("
			if provider == "mysql" {
				wantToken = "COALESCE(NULLIF("
			}
			for _, q := range queries(rec.statements()) {
				if !strings.Contains(q, wantToken) {
					t.Errorf("%s catalog query lacks %q:\n%s", provider, wantToken, q)
				}
			}
		})
	}

	t.Run("missing unqualified table has no leading dot in error", func(t *testing.T) {
		t.Parallel()
		db, rec := newRecordingDB(t)
		rec.queryRows = func(query string) driver.Rows {
			if strings.Contains(query, "CASE WHEN EXISTS") {
				return tableExistsRows(0)
			}
			return &tableRows{cols: []string{"a", "b", "c", "d", "e", "f", "g"}}
		}
		_, err := NewCascadeDeleteTestFramework("postgres").detectOrphanedRecords(context.Background(), db,
			ObjectInfo{Type: "table", Name: "comments"})
		if err == nil {
			t.Fatal("expected table not found error")
		}
		if strings.Contains(err.Error(), ".comments") || !strings.Contains(err.Error(), "orphan check on comments:") {
			t.Errorf("error = %q, want 'orphan check on comments:' without leading dot", err)
		}
	})
}

// TestRunCascadeDeleteTestDetectsOrphansAfterDroppedParent verifies the core
// cascade DDL flow: foreign keys are snapshotted BEFORE DROP TABLE CASCADE
// removes them, unrelated foreign keys are ignored when Dependencies is empty,
// and after the parent is dropped every child row with a non-NULL key is
// counted as an orphan.
func TestRunCascadeDeleteTestDetectsOrphansAfterDroppedParent(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		stmts := rec.statements()
		dropped := false
		for _, s := range stmts {
			if strings.HasPrefix(s.query, "DROP TABLE") {
				dropped = true
				break
			}
		}
		last := stmts[len(stmts)-1]
		switch {
		case strings.Contains(query, "CASE WHEN EXISTS"):
			if dropped && len(last.args) == 2 && last.args[1] == "invoices" {
				return tableExistsRows(0) // parent dropped by CASCADE
			}
			return tableExistsRows(1)
		case strings.Contains(query, "pg_constraint"):
			if dropped {
				// DROP TABLE ... CASCADE already removed the FK constraint.
				return &tableRows{cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"}}
			}
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{
						"invoice_lines_invoice_id_fkey", "billing", "invoice_lines",
						"invoice_id", "billing", "invoices", "id",
					},
					{
						"invoice_lines_product_id_fkey", "billing", "invoice_lines",
						"product_id", "catalog", "products", "id",
					},
				},
			}
		case strings.Contains(query, `FROM "billing"."invoice_lines" c WHERE`):
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(2)}}}
		default:
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(3)}}}
		}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	res := fw.RunCascadeDeleteTest(context.Background(), db, CascadeTestScenario{
		Name:          "drop invoices cascade",
		PrimaryObject: ObjectInfo{Type: "table", SchemaName: "billing", Name: "invoices"},
		DependentObjects: []ObjectInfo{
			{Type: "table", SchemaName: "billing", Name: "invoice_lines"},
		},
	})
	if res.Error != "" {
		t.Fatalf("unexpected Error = %q", res.Error)
	}
	if len(res.OrphanedResources) != 1 {
		t.Fatalf("OrphanedResources = %+v, want 1 (only billing.invoices, not catalog.products)", res.OrphanedResources)
	}
	orphan := res.OrphanedResources[0]
	if orphan.Name != "invoice_lines" || orphan.ParentName != "billing.invoices" || orphan.OrphanedCount != 2 {
		t.Errorf("orphan = %+v, want invoice_lines -> billing.invoices (2)", orphan)
	}

	// Verify FK catalog lookup ran before DROP TABLE and post-drop count used
	// the non-NULL key query (not NOT EXISTS against the dropped parent).
	all := queries(rec.statements())
	fkIdx, dropIdx, countIdx := -1, -1, -1
	wantNonNull := `SELECT COUNT(*) FROM "billing"."invoice_lines" c WHERE c."invoice_id" IS NOT NULL`
	for i, q := range all {
		switch {
		case strings.Contains(q, "pg_constraint") && fkIdx < 0:
			fkIdx = i
		case strings.HasPrefix(q, "DROP TABLE") && dropIdx < 0:
			dropIdx = i
		case q == wantNonNull:
			countIdx = i
		}
	}
	if fkIdx < 0 || dropIdx < 0 || fkIdx >= dropIdx {
		t.Errorf("FK snapshot index %d must precede DROP TABLE index %d", fkIdx, dropIdx)
	}
	if countIdx < 0 || countIdx <= dropIdx {
		t.Errorf("expected non-NULL orphan count query %q after DROP TABLE; got %q", wantNonNull, all)
	}
}

// TestRunCascadeDeleteTestSkipsCascadedDependentTable verifies that when a
// cascade DDL (such as DROP SCHEMA CASCADE) drops the dependent table itself,
// orphan detection treats it as cascaded away rather than "table not found".
func TestRunCascadeDeleteTestSkipsCascadedDependentTable(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		stmts := rec.statements()
		dropped := false
		for _, s := range stmts {
			if strings.HasPrefix(s.query, "DROP SCHEMA") {
				dropped = true
				break
			}
		}
		switch {
		case strings.Contains(query, "CASE WHEN EXISTS"):
			if dropped {
				return tableExistsRows(0)
			}
			return tableExistsRows(1)
		case strings.Contains(query, "pg_constraint"):
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{
						"invoice_lines_invoice_id_fkey", "billing", "invoice_lines",
						"invoice_id", "billing", "invoices", "id",
					},
				},
			}
		default:
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}
		}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	res := fw.RunCascadeDeleteTest(context.Background(), db, CascadeTestScenario{
		Name:          "drop billing schema cascade",
		PrimaryObject: ObjectInfo{Type: "schema", SchemaName: "billing", Name: "billing"},
		DependentObjects: []ObjectInfo{
			{Type: "table", SchemaName: "billing", Name: "invoice_lines", Dependencies: []string{"invoices"}},
		},
	})
	if res.Error != "" {
		t.Fatalf("unexpected Error = %q (cascaded child table must not fail)", res.Error)
	}
	if len(res.OrphanedResources) != 0 {
		t.Errorf("OrphanedResources = %+v, want none when child table cascaded away", res.OrphanedResources)
	}
}

// TestRunCascadeDeleteTestUsesNotExistsWhenParentSurvives verifies that if the
// snapshotted parent table still exists after Step 3, orphan detection uses
// the NOT EXISTS query rather than counting every non-NULL key.
func TestRunCascadeDeleteTestUsesNotExistsWhenParentSurvives(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	rec.queryRows = func(query string) driver.Rows {
		switch {
		case strings.Contains(query, "CASE WHEN EXISTS"):
			return tableExistsRows(1)
		case strings.Contains(query, "pg_constraint"):
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{
						"invoice_lines_invoice_id_fkey", "billing", "invoice_lines",
						"invoice_id", "billing", "invoices", "id",
					},
				},
			}
		case strings.Contains(query, "NOT EXISTS"):
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(1)}}}
		default:
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(3)}}}
		}
	}

	fw := NewCascadeDeleteTestFramework("postgres")
	res := fw.RunCascadeDeleteTest(context.Background(), db, CascadeTestScenario{
		Name:          "surviving parent check",
		PrimaryObject: ObjectInfo{Type: "table", SchemaName: "billing", Name: "invoices"},
		DependentObjects: []ObjectInfo{
			{Type: "table", SchemaName: "billing", Name: "invoice_lines", Dependencies: []string{"invoices"}},
		},
	})
	if res.Error != "" {
		t.Fatalf("unexpected Error = %q", res.Error)
	}
	if len(res.OrphanedResources) != 1 || res.OrphanedResources[0].OrphanedCount != 1 {
		t.Fatalf("OrphanedResources = %+v, want 1 orphan via NOT EXISTS", res.OrphanedResources)
	}
	foundNotExists := false
	for _, q := range queries(rec.statements()) {
		if strings.Contains(q, "NOT EXISTS") {
			foundNotExists = true
		}
	}
	if !foundNotExists {
		t.Error("expected NOT EXISTS orphan count query when parent table still exists")
	}
}

// TestTableForeignKeysQuerySkipsReferencedPartitionCopies pins the filter
// that leaves out the foreign key copies PostgreSQL adds for each partition of
// a partitioned parent table. Counted against one partition, every child row
// pointing into another partition would look orphaned.
func TestTableForeignKeysQuerySkipsReferencedPartitionCopies(t *testing.T) {
	t.Parallel()
	want := "WHERE pc.oid = c.conparentid AND pc.conrelid = c.conrelid"
	if !strings.Contains(pgTableForeignKeysQuery, want) {
		t.Errorf("pgTableForeignKeysQuery lacks the partition-copy filter %q", want)
	}
}

// unrelatedCatalogStub answers every table lookup with "exists" and every
// catalog read with one foreign key from billing.invoice_lines to
// catalog.products, which is not the object the scenarios below drop.
func unrelatedCatalogStub(rec *recorder) {
	rec.queryRows = func(query string) driver.Rows {
		switch {
		case strings.Contains(query, "CASE WHEN EXISTS"):
			return tableExistsRows(1)
		case strings.Contains(query, "pg_constraint"):
			return &tableRows{
				cols: []string{"conname", "cs", "ct", "cc", "ps", "pt", "pc"},
				rows: [][]driver.Value{
					{"fk_lines_products", "billing", "invoice_lines", "product_id", "catalog", "products", "id"},
				},
			}
		default:
			return &tableRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}
		}
	}
}

// TestRunCascadeDeleteTestRefusesUnlinkedDependent verifies that a dependent
// table with no Dependencies and no foreign key to the dropped object fails the
// test before the delete runs, instead of reporting no orphans for a table it
// never checked.
func TestRunCascadeDeleteTestRefusesUnlinkedDependent(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	unrelatedCatalogStub(rec)

	res := NewCascadeDeleteTestFramework("postgres").RunCascadeDeleteTest(context.Background(), db,
		CascadeTestScenario{
			Name:             "drop invoices",
			PrimaryObject:    ObjectInfo{Type: "table", SchemaName: "billing", Name: "invoices"},
			DependentObjects: []ObjectInfo{{Type: "table", SchemaName: "billing", Name: "invoice_lines"}},
		})
	if res.Success {
		t.Fatal("RunCascadeDeleteTest succeeded although invoice_lines was never checked for orphans")
	}
	if !strings.Contains(res.Error, "billing.invoice_lines") ||
		!strings.Contains(res.Error, "no foreign key links it") {
		t.Errorf("Error = %q, want it to name billing.invoice_lines and say nothing links it", res.Error)
	}
	for _, q := range queries(rec.statements()) {
		if strings.HasPrefix(q, "DROP ") {
			t.Errorf("ran the delete although the orphan check could not be set up: %s", q)
		}
	}
}

// TestRunCascadeDeleteTestAllowsUnlinkedDependentInsideDroppedSchema verifies
// that a dependent table inside the schema being dropped needs no foreign key
// to the primary: it goes with the drop, so there is nothing to check.
func TestRunCascadeDeleteTestAllowsUnlinkedDependentInsideDroppedSchema(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	droppedSchemaCatalogStub(rec)

	res := NewCascadeDeleteTestFramework("postgres").RunCascadeDeleteTest(context.Background(), db,
		CascadeTestScenario{
			Name:             "drop billing schema",
			PrimaryObject:    ObjectInfo{Type: "schema", Name: "billing"},
			DependentObjects: []ObjectInfo{{Type: "table", SchemaName: "billing", Name: "invoice_lines"}},
		})
	if res.Error != "" {
		t.Fatalf("Error = %q, want none for a table that went with the dropped schema", res.Error)
	}
}

// droppedSchemaCatalogStub is unrelatedCatalogStub, except that a table
// lookup answers "gone" once a DROP SCHEMA has run, the way the catalog does
// after a schema drop takes its tables with it.
func droppedSchemaCatalogStub(rec *recorder) {
	unrelatedCatalogStub(rec)
	base := rec.queryRows
	rec.queryRows = func(query string) driver.Rows {
		if strings.Contains(query, "CASE WHEN EXISTS") {
			for _, s := range rec.statements() {
				if strings.HasPrefix(s.query, "DROP SCHEMA") {
					return tableExistsRows(0)
				}
			}
		}
		return base(query)
	}
}

// TestRunCascadeDeleteTestRefusesExemptDependentThatSurvives verifies that a
// dependent table exempted from the foreign key requirement because it lies
// inside the dropped schema fails the test when it is still there after the
// delete. The exemption assumes the drop takes the table with it; when it does
// not (for example DROP SCHEMA IF EXISTS on a name PostgreSQL folds to another
// schema), the table was never checked for orphans and must not read as clean.
func TestRunCascadeDeleteTestRefusesExemptDependentThatSurvives(t *testing.T) {
	t.Parallel()
	db, rec := newRecordingDB(t)
	unrelatedCatalogStub(rec) // every table lookup answers "exists", also after the drop

	res := NewCascadeDeleteTestFramework("postgres").RunCascadeDeleteTest(context.Background(), db,
		CascadeTestScenario{
			Name:             "drop billing schema",
			PrimaryObject:    ObjectInfo{Type: "schema", Name: "billing"},
			DependentObjects: []ObjectInfo{{Type: "table", SchemaName: "billing", Name: "invoice_lines"}},
		})
	if res.Success {
		t.Fatal("RunCascadeDeleteTest succeeded although billing.invoice_lines survived the drop unchecked")
	}
	if !strings.Contains(res.Error, "billing.invoice_lines") ||
		!strings.Contains(res.Error, "still exists after the delete") {
		t.Errorf("Error = %q, want it to name billing.invoice_lines and say it still exists after the delete",
			res.Error)
	}
	if len(res.OrphanedResources) != 0 {
		t.Errorf("OrphanedResources = %+v, want none reported for a table that was never checked",
			res.OrphanedResources)
	}
}
