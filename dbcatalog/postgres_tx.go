package dbcatalog

import (
	"context"
	"database/sql"
)

// PostgresDetails contains additional catalog facts from InspectPostgresTx.
type PostgresDetails struct {
	Relations  []PostgresRelation
	Collations []PostgresCollation
	Sequences  []PostgresSequence
}

// PostgresRelation records persistence and behavior of an in-scope relation.
type PostgresRelation struct {
	Table, Persistence               string
	Inherited, HasRules, HasTriggers bool
}

// PostgresCollation identifies a column collation in its owning schema.
type PostgresCollation struct {
	Table, Column, Schema, Collation string
}

// PostgresSequence records a sequence owned by an in-scope column.
type PostgresSequence struct {
	Table, Column, Name, Type, Dependency, Persistence string
	Start, Increment, Max, Min, Cache                  int64
	Cycles                                             bool
}

// InspectPostgresTx observes explicit tables through a caller-owned PostgreSQL
// transaction. The caller sets the active schema to namespace and chooses the
// isolation and any DDL coordination. Inspection issues only SELECT statements
// under the same limits as Inspect. It leaves the transaction open for the caller,
// including when a query error requires the caller to roll it back.
func InspectPostgresTx(ctx context.Context, tx *sql.Tx, namespace string, tableNames []string) (*Snapshot, error) {
	if ctx == nil || tx == nil {
		return nil, failure(InvalidInput, "input")
	}
	if !postgresIdent.MatchString(namespace) {
		return nil, failure(InvalidInput, "namespace")
	}
	if err := validateTableNames(tableNames, postgresIdent); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, inspectionTimeout)
	defer cancel()

	c := newCapture(ctx, tx, Postgres, namespace, tableNames)
	if err := c.checkActivePostgresNamespace(); err != nil {
		return nil, err
	}
	snapshot, err := c.inspect(true)
	if err != nil {
		return nil, err
	}
	if err := c.postgresDetails(); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (c *capture) checkActivePostgresNamespace() error {
	const operation = "postgres.current_schema"
	var active sql.NullString
	if err := c.rows(operation, "SELECT pg_catalog.current_schema()", nil, func(rows *sql.Rows) error {
		return rows.Scan(&active)
	}); err != nil {
		return err
	}
	if !active.Valid || active.String != c.snapshot.Namespace.Name {
		return failure(NamespaceMismatch, operation)
	}
	return nil
}

func (c *capture) postgresDetails() error {
	details := &PostgresDetails{}
	in, args := c.scope(true)
	const relationPrefix = `SELECT t.relname,t.relpersistence::text,
EXISTS (SELECT FROM pg_catalog.pg_inherits i WHERE i.inhparent = t.oid OR i.inhrelid = t.oid),
EXISTS (SELECT FROM pg_catalog.pg_rewrite r WHERE r.ev_class = t.oid),
EXISTS (SELECT FROM pg_catalog.pg_trigger g WHERE g.tgrelid = t.oid AND NOT g.tgisinternal)
FROM pg_catalog.pg_class t JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
WHERE n.nspname = $1 AND t.relname IN `
	if err := c.rows("postgres.relation_properties", relationPrefix+in+postgresRelationKinds+" ORDER BY t.relname", args, func(rows *sql.Rows) error {
		var relation PostgresRelation
		if err := rows.Scan(&relation.Table, &relation.Persistence, &relation.Inherited, &relation.HasRules, &relation.HasTriggers); err != nil {
			return err
		}
		if err := c.metadata("postgres.relation_properties", relation.Table, relation.Persistence); err != nil {
			return err
		}
		details.Relations = append(details.Relations, relation)
		return nil
	}); err != nil {
		return err
	}
	const collationPrefix = `SELECT t.relname,a.attname,cn.nspname,c.collname
FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class t ON t.oid = a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
JOIN pg_catalog.pg_collation c ON c.oid = a.attcollation
JOIN pg_catalog.pg_namespace cn ON cn.oid = c.collnamespace
WHERE n.nspname = $1 AND a.attnum > 0 AND NOT a.attisdropped AND t.relname IN `
	if err := c.rows("postgres.column_collations", collationPrefix+in+postgresRelationKinds+" ORDER BY t.relname, a.attnum", args, func(rows *sql.Rows) error {
		var column PostgresCollation
		if err := rows.Scan(&column.Table, &column.Column, &column.Schema, &column.Collation); err != nil {
			return err
		}
		if err := c.metadata("postgres.column_collations", column.Table, column.Column, column.Schema, column.Collation); err != nil {
			return err
		}
		details.Collations = append(details.Collations, column)
		return nil
	}); err != nil {
		return err
	}
	const sequencePrefix = `SELECT t.relname,a.attname,s.relname,
pg_catalog.format_type(q.seqtypid, NULL),d.deptype::text,s.relpersistence::text,
q.seqstart,q.seqincrement,q.seqmax,q.seqmin,q.seqcache,q.seqcycle
FROM pg_catalog.pg_depend d
JOIN pg_catalog.pg_class s ON s.oid = d.objid AND s.relkind = 'S'
JOIN pg_catalog.pg_sequence q ON q.seqrelid = s.oid
JOIN pg_catalog.pg_class t ON t.oid = d.refobjid
JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace AND n.oid = s.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
WHERE d.classid = 'pg_catalog.pg_class'::pg_catalog.regclass
AND d.refclassid = d.classid AND d.objsubid = 0 AND d.deptype IN ('a','i')
AND n.nspname = $1 AND t.relname IN `
	if err := c.rows("postgres.owned_sequences", sequencePrefix+in+postgresRelationKinds+" ORDER BY t.relname, a.attnum, s.relname", args, func(rows *sql.Rows) error {
		var seq PostgresSequence
		if err := rows.Scan(&seq.Table, &seq.Column, &seq.Name, &seq.Type, &seq.Dependency, &seq.Persistence,
			&seq.Start, &seq.Increment, &seq.Max, &seq.Min, &seq.Cache, &seq.Cycles); err != nil {
			return err
		}
		if err := c.metadata("postgres.owned_sequences", seq.Table, seq.Column, seq.Name, seq.Type, seq.Dependency, seq.Persistence); err != nil {
			return err
		}
		details.Sequences = append(details.Sequences, seq)
		return nil
	}); err != nil {
		return err
	}
	c.snapshot.PostgresDetails = details
	return nil
}
