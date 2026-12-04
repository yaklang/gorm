# Generic bounded physical catalog inspection

`Inspect(ctx, db, dialect, namespace, tableNames)` is a pure-stdlib, read-only
observational foundation for inspecting an explicit set of tables inside a
PostgreSQL 12+ or DM schema. It is **not** a full-database crawler, schema
admission decision, managed readiness check, migration, or schema-use guard.

## Contract and bounds

The caller supplies and keeps ownership of an already configured `*sql.DB` and
its driver. This package has only standard-library dependencies: no GORM,
engine-global database, driver registration, DSN parser, default SQLite open,
AutoMigrate, patch registry, lock allocation, repair or business-row reads.
`Inspect` borrows one pinned `sql.Conn`, issues only fixed `SELECT` catalog
queries, closes every result set, and returns the connection to the caller's
pool. It does not construct, replace or close that pool.

`InspectPostgresTx(ctx, tx, namespace, tableNames)` uses a transaction supplied by
the caller. The caller sets the transaction's active schema to the requested
namespace, chooses its isolation, and coordinates concurrent DDL if needed.
The function verifies `current_schema()`, issues fixed `SELECT` queries, and
leaves commit or rollback to the caller. It collects `PostgresDetails` for
relation persistence, inheritance, rules and user triggers, column collations,
and owned sequence metadata. Index definitions use names relative to the
active schema. These additional observations follow the same metadata bounds.

Use `Postgres` or `DM` explicitly. PostgreSQL namespace and table matching
preserves exact case; accepted identifiers are ASCII identifiers up to 63
bytes. DM requires an explicit uppercase namespace up to 128 bytes and verifies
the current schema. DM table names preserve the exact catalog spelling, including
case. They start with an ASCII letter and may contain ASCII letters, digits,
and underscores up to 128 bytes. Both functions take table names as a `[]string`
and return one table observation per requested name. Exact duplicate names are
rejected before catalog queries. The namespace and table names are bound values.
Identifiers outside those forms, empty table lists, and implicit/search-path
namespace selection are unsupported.

Collection has a 30-second overall timeout (an earlier caller deadline wins),
at most 256 tables per call, 4096 rows per query, and an 8 MiB aggregate
metadata-text budget. A selected driver must implement effective context
cancellation. Any query, scan, iteration, close, limit or validation error
returns no partial snapshot. Public `Error` messages are sanitized and have
stable codes/operation names. `errors.Is/As` can inspect the underlying driver
cause; do not log that cause because drivers may include DSNs or credentials.
Unknown native permission errors remain database errors rather than successful
empty results. SQLSTATE `42501` maps to `PermissionDenied`.

Snapshots sort tables, columns, indexes/parts and constraints/columns
canonically. They contain no collection timestamp and do not hash themselves or
claim a schema identity. `Observed=false` means no row was observed; it does not
prove absence. `ALL_*` visibility may filter inaccessible DM objects even without
a query error. Every snapshot therefore explicitly reports unqualified catalog
visibility and an unguarded multi-statement observation: concurrent DDL can
change the schema between queries.

PostgreSQL 12+ collection includes namespace/database OIDs and owner, server
version number, table relkind, column ordinal/formatted type/default/nullability/
identity/generated flags, index method/uniqueness/primary/validity/readiness,
full index definition, predicate/expressions, ordered key/include positions and
constraint definition/validation/deferrability/ordered columns. An
exclusion-constraint expression retains its ordinal with `KeyColumn.Name` set
to nil; its full observed SQL remains in the constraint definition and
associated index. Ordinary missing column references still fail inspection.

DM uses these dictionary fields: `ALL_TABLES`; `ALL_TAB_COLUMNS`
`TABLE_NAME/COLUMN_NAME/COLUMN_ID/DATA_TYPE`; `ALL_INDEXES`/`ALL_IND_COLUMNS`
name, uniqueness and ordered column names; and `ALL_CONSTRAINTS` name/type. It
records the actual `CURRENT_SCHEMA`/`CURRENT_SCHID` and `DB_MAGIC` observations
and lists every unverified DM semantic field in `Unsupported`.
