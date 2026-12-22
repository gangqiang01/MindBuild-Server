package dbdictionary

import (
	"errors"
	"fmt"
)

const postgresForeignKeys = `SELECT ns.nspname, src.relname, sa.attname, nt.nspname, dst.relname, da.attname
FROM pg_catalog.pg_constraint fk
JOIN pg_catalog.pg_class src ON src.oid = fk.conrelid
JOIN pg_catalog.pg_namespace ns ON ns.oid = src.relnamespace
JOIN pg_catalog.pg_class dst ON dst.oid = fk.confrelid
JOIN pg_catalog.pg_namespace nt ON nt.oid = dst.relnamespace
JOIN pg_catalog.pg_attribute sa ON sa.attrelid = src.oid AND sa.attnum = fk.conkey[1]
JOIN pg_catalog.pg_attribute da ON da.attrelid = dst.oid AND da.attnum = fk.confkey[1]
WHERE fk.contype = 'f' AND pg_catalog.array_length(fk.conkey, 1) = 1
 AND ns.nspname NOT LIKE 'pg\_%' AND ns.nspname <> 'information_schema'
 AND nt.nspname NOT LIKE 'pg\_%' AND nt.nspname <> 'information_schema'
 AND pg_catalog.has_schema_privilege(ns.oid, 'USAGE')
 AND pg_catalog.has_schema_privilege(nt.oid, 'USAGE')
 AND pg_catalog.has_column_privilege(src.oid, sa.attnum, 'SELECT')
 AND pg_catalog.has_column_privilege(dst.oid, da.attnum, 'SELECT')
ORDER BY ns.nspname, src.relname, sa.attname, nt.nspname, dst.relname, da.attname
LIMIT 1001`

const mysqlForeignKeys = `SELECT k.TABLE_SCHEMA, k.TABLE_NAME, k.COLUMN_NAME,
 k.REFERENCED_TABLE_SCHEMA, k.REFERENCED_TABLE_NAME, k.REFERENCED_COLUMN_NAME
FROM information_schema.KEY_COLUMN_USAGE k
WHERE BINARY k.TABLE_SCHEMA = BINARY DATABASE()
 AND BINARY k.REFERENCED_TABLE_SCHEMA = BINARY DATABASE()
 AND k.REFERENCED_COLUMN_NAME IS NOT NULL
 AND (SELECT COUNT(*) FROM information_schema.KEY_COLUMN_USAGE other
      WHERE BINARY other.CONSTRAINT_SCHEMA = BINARY k.CONSTRAINT_SCHEMA
       AND BINARY other.TABLE_NAME = BINARY k.TABLE_NAME
       AND BINARY other.CONSTRAINT_NAME = BINARY k.CONSTRAINT_NAME) = 1
ORDER BY k.TABLE_SCHEMA, k.TABLE_NAME, k.COLUMN_NAME, k.REFERENCED_TABLE_NAME, k.REFERENCED_COLUMN_NAME
LIMIT 1001`

func readForeignKeys(rows queryColumnRows) ([]relationship, error) {
	var result []relationship
	for rows.Next() {
		var rel relationship
		if err := rows.Scan(&rel.From.Schema, &rel.From.Table, &rel.From.Column,
			&rel.To.Schema, &rel.To.Table, &rel.To.Column); err != nil {
			return nil, fmt.Errorf("scan database foreign keys: %w", err)
		}
		if len(result) >= 1000 {
			return nil, errors.New("database foreign keys exceed the supported discovery limit")
		}
		result = append(result, rel)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read database foreign keys: %w", err)
	}
	return result, nil
}

func visibleForeignKeys(tables []table, relationships []relationship) []relationship {
	visible := make(map[columnRef]bool)
	for _, t := range tables {
		for _, col := range t.Columns {
			ref := columnRef{Schema: t.Schema, Table: t.Name, Column: col}
			visible[ref] = true
		}
	}
	result := make([]relationship, 0)
	seen := make(map[string]bool)
	for _, rel := range relationships {
		key := rel.From.label() + "|" + rel.To.label()
		if !visible[rel.From] || !visible[rel.To] || validateRelationships([]relationship{rel}) != nil || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, rel)
	}
	return result
}
