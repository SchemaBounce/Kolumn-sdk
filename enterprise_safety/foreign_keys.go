package enterprise_safety

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// foreignKeyRelation describes a single foreign key constraint discovered from
// the database catalog, including composite multi-column constraints.
type foreignKeyRelation struct {
	ConstraintName string
	ChildSchema    string
	ChildTable     string
	ChildColumns   []string
	ParentSchema   string
	ParentTable    string
	ParentColumns  []string
}

// fkKey uniquely identifies a foreign key constraint when grouping column rows.
type fkKey struct {
	schema     string
	table      string
	constraint string
}

const pgAllForeignKeysQuery = `
SELECT
	c.conname,
	cn.nspname,
	ct.relname,
	ca.attname,
	pn.nspname,
	pt.relname,
	pa.attname
FROM pg_constraint c
JOIN pg_class ct ON ct.oid = c.conrelid
JOIN pg_namespace cn ON cn.oid = ct.relnamespace
JOIN pg_class pt ON pt.oid = c.confrelid
JOIN pg_namespace pn ON pn.oid = pt.relnamespace
JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS cols(child_attnum, parent_attnum, ord) ON true
JOIN pg_attribute ca ON ca.attrelid = c.conrelid AND ca.attnum = cols.child_attnum
JOIN pg_attribute pa ON pa.attrelid = c.confrelid AND pa.attnum = cols.parent_attnum
WHERE c.contype = 'f'
  AND c.conparentid = 0
  AND cn.nspname NOT IN ('pg_catalog', 'information_schema')
  AND NOT pg_is_other_temp_schema(cn.oid)
ORDER BY cn.nspname, ct.relname, c.conname, cols.ord`

const mysqlAllForeignKeysQuery = `
SELECT
	constraint_name,
	table_schema,
	table_name,
	column_name,
	referenced_table_schema,
	referenced_table_name,
	referenced_column_name
FROM information_schema.key_column_usage
WHERE referenced_table_name IS NOT NULL
  AND table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
ORDER BY table_schema, table_name, constraint_name, ordinal_position`

// pgTableForeignKeysQuery resolves an empty schema through PostgreSQL's full
// search_path via pg_table_is_visible(ct.oid), while preserving exact stored
// table names (including mixed-case ORM tables like "Post").
const pgTableForeignKeysQuery = `
SELECT
	c.conname,
	cn.nspname,
	ct.relname,
	ca.attname,
	pn.nspname,
	pt.relname,
	pa.attname
FROM pg_constraint c
JOIN pg_class ct ON ct.oid = c.conrelid
JOIN pg_namespace cn ON cn.oid = ct.relnamespace
JOIN pg_class pt ON pt.oid = c.confrelid
JOIN pg_namespace pn ON pn.oid = pt.relnamespace
JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS cols(child_attnum, parent_attnum, ord) ON true
JOIN pg_attribute ca ON ca.attrelid = c.conrelid AND ca.attnum = cols.child_attnum
JOIN pg_attribute pa ON pa.attrelid = c.confrelid AND pa.attnum = cols.parent_attnum
WHERE c.contype = 'f'
  AND (($1 <> '' AND cn.nspname = $1) OR ($1 = '' AND pg_table_is_visible(ct.oid)))
  AND ct.relname = $2
  AND NOT EXISTS (
    SELECT 1 FROM pg_constraint pc
    WHERE pc.oid = c.conparentid AND pc.conrelid = c.conrelid
  )
ORDER BY cn.nspname, ct.relname, c.conname, cols.ord`

const mysqlTableForeignKeysQuery = `
SELECT
	constraint_name,
	table_schema,
	table_name,
	column_name,
	referenced_table_schema,
	referenced_table_name,
	referenced_column_name
FROM information_schema.key_column_usage
WHERE referenced_table_name IS NOT NULL
  AND table_schema = COALESCE(NULLIF(?, ''), DATABASE())
  AND table_name = ?
ORDER BY table_schema, table_name, constraint_name, ordinal_position`

// loadAllForeignKeys discovers every user-schema foreign key constraint from
// the database catalog for the framework's provider. On PostgreSQL it needs
// version 11 or later (pg_constraint.conparentid). It skips the per-partition
// copies of a foreign key and other sessions' temporary tables, which no
// other session can read.
func (f *CascadeDeleteTestFramework) loadAllForeignKeys(
	ctx context.Context, db *sql.DB,
) ([]foreignKeyRelation, error) {
	if db == nil {
		return nil, errors.New("load foreign keys: database connection is nil")
	}

	var query string
	switch f.ProviderType {
	case "postgres":
		query = pgAllForeignKeysQuery
	case "mysql":
		query = mysqlAllForeignKeysQuery
	default:
		return nil, fmt.Errorf("load foreign keys: unsupported provider %q", f.ProviderType)
	}

	return queryForeignKeyRelations(ctx, db, query)
}

// pgTableExistsQuery and mysqlTableExistsQuery answer 1 when the table
// exists, so a misspelt or missing table is distinguished from a table with
// no foreign keys, and post-delete checks can tell whether a child or parent
// table was dropped by a cascade. On PostgreSQL an empty schema resolves
// through the full search_path via pg_table_is_visible(t.oid).
const pgTableExistsQuery = `
SELECT CASE WHEN EXISTS (
  SELECT 1 FROM pg_class t
  JOIN pg_namespace n ON n.oid = t.relnamespace
  WHERE (($1 <> '' AND n.nspname = $1) OR ($1 = '' AND pg_table_is_visible(t.oid)))
    AND t.relname = $2
    AND t.relkind IN ('r', 'p')
) THEN 1 ELSE 0 END`

const mysqlTableExistsQuery = `
SELECT CASE WHEN EXISTS (
  SELECT 1 FROM information_schema.tables
  WHERE table_schema = COALESCE(NULLIF(?, ''), DATABASE())
    AND table_name = ?
    AND table_type = 'BASE TABLE'
) THEN 1 ELSE 0 END`

// tableExists reports whether the named table exists in the database catalog.
// On PostgreSQL an empty qualifier resolves through search_path; on MySQL it
// resolves through DATABASE().
func (f *CascadeDeleteTestFramework) tableExists(
	ctx context.Context, db *sql.DB, qualifier, table string,
) (bool, error) {
	if db == nil {
		return false, errors.New("look up table: database connection is nil")
	}
	if table == "" {
		return false, errors.New("look up table: empty table name")
	}

	var existsQuery string
	switch f.ProviderType {
	case "postgres":
		existsQuery = pgTableExistsQuery
	case "mysql":
		existsQuery = mysqlTableExistsQuery
	default:
		return false, fmt.Errorf("look up table: unsupported provider %q", f.ProviderType)
	}

	var exists int
	if err := db.QueryRowContext(ctx, existsQuery, qualifier, table).Scan(&exists); err != nil {
		return false, fmt.Errorf("look up table: %w", err)
	}
	return exists != 0, nil
}

// loadTableForeignKeys discovers the foreign key constraints defined on one
// table from the database catalog for the framework's provider. The qualifier is
// the PostgreSQL schema or MySQL database; empty resolves through search_path
// on PostgreSQL or DATABASE() on MySQL. Both names are sent as bound parameters
// and matched against the stored names, so they are never written into SQL text.
//
// It returns an error when the table does not exist. On PostgreSQL it leaves
// out the copies of a foreign key that PostgreSQL adds for each partition of
// a partitioned parent table: counted against one partition, every child row
// pointing into another partition would look orphaned. A partition's own
// copy of its parent table's foreign key is kept.
func (f *CascadeDeleteTestFramework) loadTableForeignKeys(
	ctx context.Context, db *sql.DB, qualifier, table string,
) ([]foreignKeyRelation, error) {
	if db == nil {
		return nil, errors.New("load table foreign keys: database connection is nil")
	}
	if table == "" {
		return nil, errors.New("load table foreign keys: empty table name")
	}

	var query string
	switch f.ProviderType {
	case "postgres":
		query = pgTableForeignKeysQuery
	case "mysql":
		query = mysqlTableForeignKeysQuery
	default:
		return nil, fmt.Errorf("load table foreign keys: unsupported provider %q", f.ProviderType)
	}

	exists, err := f.tableExists(ctx, db, qualifier, table)
	if err != nil {
		return nil, fmt.Errorf("load table foreign keys: %w", err)
	}
	if !exists {
		return nil, errors.New("load table foreign keys: table not found")
	}

	return queryForeignKeyRelations(ctx, db, query, qualifier, table)
}

func queryForeignKeyRelations(
	ctx context.Context, db *sql.DB, query string, args ...interface{},
) (relations []foreignKeyRelation, err error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query foreign keys: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			relations, err = nil, fmt.Errorf("close foreign key rows: %w", closeErr)
		}
	}()

	indexByKey := make(map[fkKey]int)

	for rows.Next() {
		var constraint, childSchema, childTable, childCol, parentSchema, parentTable, parentCol string
		if err := rows.Scan(
			&constraint,
			&childSchema,
			&childTable,
			&childCol,
			&parentSchema,
			&parentTable,
			&parentCol,
		); err != nil {
			return nil, fmt.Errorf("scan foreign key row: %w", err)
		}

		key := fkKey{schema: childSchema, table: childTable, constraint: constraint}
		idx, exists := indexByKey[key]
		if !exists {
			idx = len(relations)
			indexByKey[key] = idx
			relations = append(relations, foreignKeyRelation{
				ConstraintName: constraint,
				ChildSchema:    childSchema,
				ChildTable:     childTable,
				ParentSchema:   parentSchema,
				ParentTable:    parentTable,
			})
		}
		relations[idx].ChildColumns = append(relations[idx].ChildColumns, childCol)
		relations[idx].ParentColumns = append(relations[idx].ParentColumns, parentCol)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate foreign key rows: %w", err)
	}

	return relations, nil
}

// quoteCatalogIdentifier quotes a name read from the database catalog for
// providerType, so the query names exactly the stored object. Catalog names
// are the names as stored: left unquoted, PostgreSQL would fold "Post" to
// post and query a different table, or none. Embedded quote characters are
// doubled, so no catalog name can end the quoted identifier early.
func quoteCatalogIdentifier(providerType, kind, name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("invalid %s: empty identifier", kind)
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("invalid %s %q: contains a NUL byte", kind, name)
	}
	switch providerType {
	case "postgres":
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`, nil
	case "mysql":
		return "`" + strings.ReplaceAll(name, "`", "``") + "`", nil
	default:
		return "", fmt.Errorf("quote %s: unsupported provider %q", kind, providerType)
	}
}

// buildOrphanCountQuery builds a read-only COUNT(*) query that counts rows in
// the child table whose non-NULL foreign key values have no matching parent
// row. Every schema, table and column name comes from the catalog and is
// quoted for providerType with quoteCatalogIdentifier.
func buildOrphanCountQuery(providerType string, rel foreignKeyRelation) (string, error) {
	childName, notNullConds, err := buildChildKeyConditions(providerType, rel)
	if err != nil {
		return "", err
	}
	if len(rel.ChildColumns) != len(rel.ParentColumns) {
		return "", fmt.Errorf(
			"invalid foreign key %q: mismatched or empty column lists", rel.ConstraintName,
		)
	}

	parentSchema, err := quoteCatalogIdentifier(providerType, "parent schema", rel.ParentSchema)
	if err != nil {
		return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
	}
	parentTable, err := quoteCatalogIdentifier(providerType, "parent table", rel.ParentTable)
	if err != nil {
		return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
	}
	parentName := parentSchema + "." + parentTable

	joinConds := make([]string, len(rel.ChildColumns))
	for i := range rel.ChildColumns {
		childCol, err := quoteCatalogIdentifier(providerType, "child column", rel.ChildColumns[i])
		if err != nil {
			return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		parentCol, err := quoteCatalogIdentifier(providerType, "parent column", rel.ParentColumns[i])
		if err != nil {
			return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		joinConds[i] = "p." + parentCol + " = c." + childCol
	}

	// #nosec G201 -- every identifier is quoted above by quoteCatalogIdentifier
	return fmt.Sprintf(
		"SELECT COUNT(*) FROM %s c WHERE %s AND NOT EXISTS (SELECT 1 FROM %s p WHERE %s)",
		childName,
		strings.Join(notNullConds, " AND "),
		parentName,
		strings.Join(joinConds, " AND "),
	), nil
}

// buildNonNullKeyCountQuery builds a read-only COUNT(*) query that counts rows
// in the child table whose foreign key columns are all non-NULL. It is used
// after a cascade DDL delete has dropped the parent table (and with it the FK
// constraint), so every child row with a non-NULL key is now an orphan.
func buildNonNullKeyCountQuery(providerType string, rel foreignKeyRelation) (string, error) {
	childName, notNullConds, err := buildChildKeyConditions(providerType, rel)
	if err != nil {
		return "", err
	}

	// #nosec G201 -- every identifier is quoted above by quoteCatalogIdentifier
	return fmt.Sprintf(
		"SELECT COUNT(*) FROM %s c WHERE %s",
		childName,
		strings.Join(notNullConds, " AND "),
	), nil
}

func buildChildKeyConditions(providerType string, rel foreignKeyRelation) (string, []string, error) {
	if len(rel.ChildColumns) == 0 {
		return "", nil, fmt.Errorf(
			"invalid foreign key %q: mismatched or empty column lists", rel.ConstraintName,
		)
	}
	childSchema, err := quoteCatalogIdentifier(providerType, "child schema", rel.ChildSchema)
	if err != nil {
		return "", nil, fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
	}
	childTable, err := quoteCatalogIdentifier(providerType, "child table", rel.ChildTable)
	if err != nil {
		return "", nil, fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
	}
	notNullConds := make([]string, len(rel.ChildColumns))
	for i := range rel.ChildColumns {
		childCol, err := quoteCatalogIdentifier(providerType, "child column", rel.ChildColumns[i])
		if err != nil {
			return "", nil, fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		notNullConds[i] = "c." + childCol + " IS NOT NULL"
	}
	return childSchema + "." + childTable, notNullConds, nil
}

// formatObjectName formats a qualifier and table name for error messages
// without a leading dot when qualifier is empty.
func formatObjectName(qualifier, name string) string {
	if qualifier == "" {
		return name
	}
	return qualifier + "." + name
}

// foreignKeyMatchesDependency reports whether rel's parent table is the one
// dependency names. A dependency may name the parent as "table",
// "schema.table" or "table.<table>"; the match is exact.
func foreignKeyMatchesDependency(rel foreignKeyRelation, dependency string) bool {
	dep := strings.TrimSpace(dependency)
	return dep == rel.ParentTable ||
		dep == rel.ParentSchema+"."+rel.ParentTable ||
		dep == "table."+rel.ParentTable
}

// foreignKeyMatchesPrimary reports whether rel's parent is the scenario's
// primary object being dropped (a table, a schema, or a database). Used when a
// dependent table does not list explicit Dependencies, so unrelated FKs on the
// child table are not reported as orphans of this cascade.
func foreignKeyMatchesPrimary(providerType string, rel foreignKeyRelation, primary ObjectInfo) bool {
	switch primary.Type {
	case "table":
		if rel.ParentTable != primary.Name {
			return false
		}
		qual := objectQualifier(providerType, primary.SchemaName, primary.DatabaseName)
		return qual == "" || rel.ParentSchema == qual
	case "schema":
		target := primary.Name
		if target == "" {
			target = primary.SchemaName
		}
		return target != "" && rel.ParentSchema == target
	case "database":
		target := primary.Name
		if target == "" {
			target = primary.DatabaseName
		}
		return target != "" && rel.ParentSchema == target
	default:
		return false
	}
}

// selectDependencyForeignKeys returns the relations to check for orphans.
// With no dependencies, that is every relation. Otherwise it is the relations
// whose parent a dependency names, and every dependency that names no
// relation is returned in unmatched: such a dependency cannot be checked, and
// skipping it silently would report its orphans as none.
func selectDependencyForeignKeys(
	relations []foreignKeyRelation, dependencies []string,
) (selected []foreignKeyRelation, unmatched []string) {
	if len(dependencies) == 0 {
		return relations, nil
	}
	matched := make([]bool, len(dependencies))
	for _, rel := range relations {
		hit := false
		for i, dep := range dependencies {
			if foreignKeyMatchesDependency(rel, dep) {
				matched[i] = true
				hit = true
			}
		}
		if hit {
			selected = append(selected, rel)
		}
	}
	for i, ok := range matched {
		if !ok {
			unmatched = append(unmatched, dependencies[i])
		}
	}
	return selected, unmatched
}
