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
  AND cn.nspname = COALESCE(NULLIF($1, ''), current_schema())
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
// exists, so a misspelt or missing table is an error rather than a table
// with no foreign keys. An empty schema means the connection's current one.
const pgTableExistsQuery = `
SELECT CASE WHEN EXISTS (
  SELECT 1 FROM pg_class t
  JOIN pg_namespace n ON n.oid = t.relnamespace
  WHERE n.nspname = COALESCE(NULLIF($1, ''), current_schema())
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

// loadTableForeignKeys discovers the foreign key constraints defined on one
// table from the database catalog for the framework's provider. The qualifier is
// the PostgreSQL schema or MySQL database; empty means the connection's
// current schema or database. Both names are sent as bound parameters and
// matched against the stored names, so they are never written into SQL text.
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

	var query, existsQuery string
	switch f.ProviderType {
	case "postgres":
		query, existsQuery = pgTableForeignKeysQuery, pgTableExistsQuery
	case "mysql":
		query, existsQuery = mysqlTableForeignKeysQuery, mysqlTableExistsQuery
	default:
		return nil, fmt.Errorf("load table foreign keys: unsupported provider %q", f.ProviderType)
	}

	var exists int
	if err := db.QueryRowContext(ctx, existsQuery, qualifier, table).Scan(&exists); err != nil {
		return nil, fmt.Errorf("load table foreign keys: look up table: %w", err)
	}
	if exists == 0 {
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

	indexByKey := make(map[string]int)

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

		key := childSchema + "." + childTable + "." + constraint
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
	if len(rel.ChildColumns) == 0 || len(rel.ChildColumns) != len(rel.ParentColumns) {
		return "", fmt.Errorf(
			"invalid foreign key %q: mismatched or empty column lists", rel.ConstraintName,
		)
	}

	quote := func(kind, name string) (string, error) {
		q, err := quoteCatalogIdentifier(providerType, kind, name)
		if err != nil {
			return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		return q, nil
	}
	qualified := func(kind, schema, table string) (string, error) {
		qs, err := quote(kind+" schema", schema)
		if err != nil {
			return "", err
		}
		qt, err := quote(kind+" table", table)
		if err != nil {
			return "", err
		}
		return qs + "." + qt, nil
	}

	childName, err := qualified("child", rel.ChildSchema, rel.ChildTable)
	if err != nil {
		return "", err
	}
	parentName, err := qualified("parent", rel.ParentSchema, rel.ParentTable)
	if err != nil {
		return "", err
	}

	notNullConds := make([]string, len(rel.ChildColumns))
	joinConds := make([]string, len(rel.ChildColumns))
	for i := range rel.ChildColumns {
		childCol, err := quote("child column", rel.ChildColumns[i])
		if err != nil {
			return "", err
		}
		parentCol, err := quote("parent column", rel.ParentColumns[i])
		if err != nil {
			return "", err
		}
		notNullConds[i] = "c." + childCol + " IS NOT NULL"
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

// foreignKeyMatchesDependency reports whether rel's parent table is the one
// dependency names. A dependency may name the parent as "table",
// "schema.table" or "table.<table>"; the match is exact.
func foreignKeyMatchesDependency(rel foreignKeyRelation, dependency string) bool {
	dep := strings.TrimSpace(dependency)
	return dep == rel.ParentTable ||
		dep == rel.ParentSchema+"."+rel.ParentTable ||
		dep == "table."+rel.ParentTable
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
