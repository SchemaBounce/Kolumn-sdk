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
  AND cn.nspname = $1
  AND ct.relname = $2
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
  AND table_schema = ?
  AND table_name = ?
ORDER BY table_schema, table_name, constraint_name, ordinal_position`

// loadTableForeignKeys discovers foreign key constraints defined on the given
// table from the database catalog for the framework's provider.
func (f *CascadeDeleteTestFramework) loadTableForeignKeys(
	ctx context.Context, db *sql.DB, qualifier, table string,
) ([]foreignKeyRelation, error) {
	if db == nil {
		return nil, errors.New("load table foreign keys: database connection is nil")
	}
	if _, err := qualifiedSQLName(qualifier, table); err != nil {
		return nil, fmt.Errorf("load table foreign keys: %w", err)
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

	return queryForeignKeyRelations(ctx, db, query, qualifier, table)
}

func queryForeignKeyRelations(
	ctx context.Context, db *sql.DB, query string, args ...interface{},
) ([]foreignKeyRelation, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query foreign keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var relations []foreignKeyRelation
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

// buildOrphanCountQuery builds a read-only COUNT(*) query that counts rows in
// the child table whose non-NULL foreign key values have no matching parent
// row. Every identifier is validated via qualifiedSQLName and
// validateSQLIdentifier before any SQL text is constructed.
func buildOrphanCountQuery(rel foreignKeyRelation) (string, error) {
	if len(rel.ChildColumns) == 0 || len(rel.ChildColumns) != len(rel.ParentColumns) {
		return "", fmt.Errorf(
			"invalid foreign key %q: mismatched or empty column lists", rel.ConstraintName,
		)
	}

	childName, err := qualifiedSQLName(rel.ChildSchema, rel.ChildTable)
	if err != nil {
		return "", fmt.Errorf("child table in %q: %w", rel.ConstraintName, err)
	}
	parentName, err := qualifiedSQLName(rel.ParentSchema, rel.ParentTable)
	if err != nil {
		return "", fmt.Errorf("parent table in %q: %w", rel.ConstraintName, err)
	}

	notNullConds := make([]string, len(rel.ChildColumns))
	joinConds := make([]string, len(rel.ChildColumns))
	for i := range rel.ChildColumns {
		childCol := rel.ChildColumns[i]
		parentCol := rel.ParentColumns[i]
		if err := validateSQLIdentifier("child column", childCol); err != nil {
			return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		if err := validateSQLIdentifier("parent column", parentCol); err != nil {
			return "", fmt.Errorf("foreign key %q: %w", rel.ConstraintName, err)
		}
		notNullConds[i] = fmt.Sprintf("c.%s IS NOT NULL", childCol)
		joinConds[i] = fmt.Sprintf("p.%s = c.%s", parentCol, childCol)
	}

	// #nosec G201 -- all table and column names are validated above via qualifiedSQLName/validateSQLIdentifier
	return fmt.Sprintf(
		"SELECT COUNT(*) FROM %s c WHERE %s AND NOT EXISTS (SELECT 1 FROM %s p WHERE %s)",
		childName,
		strings.Join(notNullConds, " AND "),
		parentName,
		strings.Join(joinConds, " AND "),
	), nil
}

// foreignKeyMatchesDependencies reports whether rel references any of the
// dependency names listed on an ObjectInfo. When dependencies is empty, every
// foreign key on the table matches.
func foreignKeyMatchesDependencies(rel foreignKeyRelation, dependencies []string) bool {
	if len(dependencies) == 0 {
		return true
	}
	qualified := rel.ParentSchema + "." + rel.ParentTable
	typed := "table." + rel.ParentTable
	for _, dep := range dependencies {
		trimmed := strings.TrimSpace(dep)
		if trimmed == rel.ParentTable || trimmed == qualified || trimmed == typed {
			return true
		}
	}
	return false
}
