// Package dbcatalog observes the physical catalogs of an explicitly selected
// namespace and table list. It does not migrate, repair, admit workloads, or
// establish a schema lease. It has no global database, GORM, or driver
// registration side effects.
package dbcatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Dialect string

const (
	Postgres Dialect = "postgres"
	DM       Dialect = "dm"

	inspectionTimeout   = 30 * time.Second
	maxRowsPerQuery     = 4096
	maxMetadataBytes    = 8 << 20
	maxTablesPerInspect = 256
)

// Snapshot is a canonically ordered observation, not an adoption manifest or a
// readiness decision. Missing catalog rows mean NotObserved, not proven absent.
// No timestamp is included, so equivalent observations serialize identically.
type Snapshot struct {
	Dialect         Dialect          `json:"dialect"`
	Namespace       Namespace        `json:"namespace"`
	Store           Store            `json:"store"`
	Consistency     string           `json:"consistency"`
	Visibility      string           `json:"visibility"`
	Unsupported     []string         `json:"unsupported"`
	Tables          []Table          `json:"tables"`
	PostgresDetails *PostgresDetails `json:"postgres_details,omitempty"`
}

type Namespace struct {
	Name  string  `json:"name"`
	ID    string  `json:"id"`
	Owner *string `json:"owner"`
}

// Store contains catalog observations only. Database names/OIDs and DM magic
// are not attestation of an immutable store, restore lineage, or authorization.
type Store struct {
	DatabaseName  *string `json:"database_name"`
	DatabaseID    *string `json:"database_id"`
	DMMagic       *string `json:"dm_magic"`
	ServerVersion *string `json:"server_version"`
}

type Table struct {
	Name        string       `json:"name"`
	Observed    bool         `json:"observed"`
	Kind        *string      `json:"kind"`
	Columns     []Column     `json:"columns"`
	Indexes     []Index      `json:"indexes"`
	Constraints []Constraint `json:"constraints"`
}

type Column struct {
	Name      string  `json:"name"`
	Position  int     `json:"position"`
	Type      string  `json:"type"`
	Nullable  *bool   `json:"nullable"`
	Default   *string `json:"default"`
	Identity  *string `json:"identity"`
	Generated *string `json:"generated"`
}

type Index struct {
	Name        string      `json:"name"`
	Unique      bool        `json:"unique"`
	Primary     *bool       `json:"primary"`
	Method      *string     `json:"method"`
	Valid       *bool       `json:"valid"`
	Ready       *bool       `json:"ready"`
	Definition  *string     `json:"definition"`
	Predicate   *string     `json:"predicate"`
	Expressions *string     `json:"expressions"`
	Parts       []IndexPart `json:"parts"`
}

type IndexPart struct {
	Position int     `json:"position"`
	Column   *string `json:"column"`
	SQL      *string `json:"sql"`
	Key      *bool   `json:"key"`
}

type Constraint struct {
	Name              string      `json:"name"`
	Type              string      `json:"type"`
	Definition        *string     `json:"definition"`
	Validated         *bool       `json:"validated"`
	Deferrable        *bool       `json:"deferrable"`
	InitiallyDeferred *bool       `json:"initially_deferred"`
	Columns           []KeyColumn `json:"columns"`
}

type KeyColumn struct {
	Position int `json:"position"`
	// Name is nil for a PostgreSQL exclusion-constraint expression. The full
	// observed expression remains in Constraint.Definition and its index.
	Name *string `json:"name"`
}

type ErrorCode string

const (
	InvalidInput         ErrorCode = "invalid_input"
	UnsupportedDialect   ErrorCode = "unsupported_dialect"
	UnsupportedVersion   ErrorCode = "unsupported_version"
	NamespaceNotObserved ErrorCode = "namespace_not_observed"
	NamespaceMismatch    ErrorCode = "namespace_mismatch"
	PermissionDenied     ErrorCode = "permission_denied"
	DatabaseError        ErrorCode = "database_error"
	InvalidCatalog       ErrorCode = "invalid_catalog"
	LimitExceeded        ErrorCode = "limit_exceeded"
	Canceled             ErrorCode = "canceled"
	DeadlineExceeded     ErrorCode = "deadline_exceeded"
)

// Error's public message is sanitized. Unwrap preserves driver/cancellation
// identity for errors.Is/As; callers must not log unwrapped driver messages.
type Error struct {
	Code      ErrorCode
	Operation string
	cause     error
}

func (e *Error) Error() string { return fmt.Sprintf("dbcatalog: %s (%s)", e.Code, e.Operation) }
func (e *Error) Unwrap() error { return e.cause }

func failure(code ErrorCode, operation string) error {
	return &Error{Code: code, Operation: operation}
}

func databaseFailure(ctx context.Context, operation string, cause error) error {
	// Some drivers report a native query cancellation rather than wrapping
	// the context error. Keep both causes when the operation context expired.
	if err := ctx.Err(); err != nil && !errors.Is(cause, err) {
		cause = errors.Join(err, cause)
	}
	code := DatabaseError
	switch {
	case errors.Is(cause, context.Canceled):
		code = Canceled
	case errors.Is(cause, context.DeadlineExceeded):
		code = DeadlineExceeded
	default:
		var state interface{ SQLState() string }
		if errors.As(cause, &state) && state.SQLState() == "42501" {
			code = PermissionDenied
		}
	}
	return &Error{Code: code, Operation: operation, cause: cause}
}

var (
	postgresIdent    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	dmNamespaceIdent = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
	dmTableIdent     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
)

func validateTableNames(tableNames []string, ident *regexp.Regexp) error {
	if len(tableNames) == 0 || len(tableNames) > maxTablesPerInspect {
		return failure(InvalidInput, "tables")
	}
	seen := make(map[string]struct{}, len(tableNames))
	for _, name := range tableNames {
		if !ident.MatchString(name) {
			return failure(InvalidInput, "tables")
		}
		if _, exists := seen[name]; exists {
			return failure(InvalidInput, "tables")
		}
		seen[name] = struct{}{}
	}
	return nil
}

// Inspect uses one pinned connection from the caller-owned pool and only fixed
// SELECT catalog queries over the explicit table scope. It never opens a DSN,
// registers a driver, changes the current schema, starts a transaction, or
// closes the caller's pool. The caller must supply a driver with context
// cancellation support. An overall 30-second deadline, 4096 rows per query,
// 256 tables per call, and an 8 MiB metadata budget bound collection. The
// result cannot be transactionally consistent with concurrent DDL because this
// diagnostic operation acquires no schema guard.
func Inspect(ctx context.Context, db *sql.DB, dialect Dialect, namespace string, tableNames []string) (snapshot *Snapshot, err error) {
	if ctx == nil || db == nil {
		return nil, failure(InvalidInput, "input")
	}
	var namespaceIdent, tableIdent *regexp.Regexp
	switch dialect {
	case Postgres:
		namespaceIdent, tableIdent = postgresIdent, postgresIdent
	case DM:
		namespaceIdent, tableIdent = dmNamespaceIdent, dmTableIdent
	default:
		return nil, failure(UnsupportedDialect, "dialect")
	}
	if !namespaceIdent.MatchString(namespace) {
		return nil, failure(InvalidInput, "namespace")
	}
	if err := validateTableNames(tableNames, tableIdent); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, inspectionTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, databaseFailure(ctx, "connection", err)
	}
	defer func() {
		if closeErr := conn.Close(); err == nil && closeErr != nil {
			snapshot, err = nil, databaseFailure(ctx, "connection_close", closeErr)
		}
	}()
	return newCapture(ctx, conn, dialect, namespace, tableNames).inspect(false)
}

type catalogQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (c *capture) inspect(relativePostgresDefinitions bool) (*Snapshot, error) {
	var err error
	if c.snapshot.Dialect == Postgres {
		err = c.postgres(relativePostgresDefinitions)
	} else {
		err = c.dm()
	}
	if err != nil {
		return nil, err
	}
	if err := c.canonicalize(); err != nil {
		return nil, err
	}
	return c.snapshot, nil
}

type capture struct {
	ctx      context.Context
	conn     catalogQueryer
	snapshot *Snapshot
	tables   map[string]*Table
	bytes    int
}

func newCapture(ctx context.Context, conn catalogQueryer, dialect Dialect, namespace string, tableNames []string) *capture {
	s := &Snapshot{
		Dialect:     dialect,
		Namespace:   Namespace{Name: namespace},
		Consistency: "unguarded_multi_statement_observation",
		Visibility:  "catalog_visibility_not_qualified",
		Unsupported: []string{},
		Tables:      make([]Table, len(tableNames)),
	}
	c := &capture{ctx: ctx, conn: conn, snapshot: s, tables: make(map[string]*Table, len(tableNames))}
	for i, name := range tableNames {
		table := &s.Tables[i]
		table.Name = name
		table.Columns, table.Indexes, table.Constraints = []Column{}, []Index{}, []Constraint{}
		c.tables[name] = table
	}
	return c
}

func (c *capture) scope(postgres bool) (string, []any) {
	args := []any{c.snapshot.Namespace.Name}
	markers := make([]string, 0, len(c.snapshot.Tables))
	for _, table := range c.snapshot.Tables {
		args = append(args, table.Name)
		if postgres {
			markers = append(markers, fmt.Sprintf("$%d", len(args)))
		} else {
			markers = append(markers, "?")
		}
	}
	return "(" + strings.Join(markers, ",") + ")", args
}

func (c *capture) metadata(operation string, values ...string) error {
	for _, value := range values {
		if len(value) > maxMetadataBytes-c.bytes {
			return failure(LimitExceeded, operation)
		}
		c.bytes += len(value)
	}
	return nil
}

func (c *capture) rows(operation, query string, args []any, scan func(*sql.Rows) error) (err error) {
	rows, err := c.conn.QueryContext(c.ctx, query, args...)
	if err != nil {
		return databaseFailure(c.ctx, operation, err)
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = databaseFailure(c.ctx, operation+"_close", closeErr)
		}
	}()
	count := 0
	for rows.Next() {
		count++
		if count > maxRowsPerQuery {
			return failure(LimitExceeded, operation)
		}
		if err = scan(rows); err != nil {
			var typed *Error
			if errors.As(err, &typed) {
				return err
			}
			return databaseFailure(c.ctx, operation+"_scan", err)
		}
	}
	if err = rows.Err(); err != nil {
		return databaseFailure(c.ctx, operation+"_rows", err)
	}
	return nil
}

func (c *capture) table(name, operation string) (*Table, error) {
	table, ok := c.tables[name]
	if !ok {
		return nil, failure(InvalidCatalog, operation)
	}
	return table, nil
}

func (c *capture) canonicalize() error {
	sort.Strings(c.snapshot.Unsupported)
	sort.Slice(c.snapshot.Tables, func(i, j int) bool { return c.snapshot.Tables[i].Name < c.snapshot.Tables[j].Name })
	for i := range c.snapshot.Tables {
		table := &c.snapshot.Tables[i]
		sort.Slice(table.Columns, func(i, j int) bool { return table.Columns[i].Position < table.Columns[j].Position })
		names := map[string]bool{}
		for j, column := range table.Columns {
			if column.Name == "" || column.Position < 1 || names[column.Name] || (j > 0 && table.Columns[j-1].Position == column.Position) {
				return failure(InvalidCatalog, "columns")
			}
			names[column.Name] = true
		}
		sort.Slice(table.Indexes, func(i, j int) bool { return table.Indexes[i].Name < table.Indexes[j].Name })
		for j := range table.Indexes {
			index := &table.Indexes[j]
			sort.Slice(index.Parts, func(i, j int) bool { return index.Parts[i].Position < index.Parts[j].Position })
			for k, part := range index.Parts {
				if part.Position < 1 || (k > 0 && index.Parts[k-1].Position == part.Position) {
					return failure(InvalidCatalog, "index_parts")
				}
			}
		}
		sort.Slice(table.Constraints, func(i, j int) bool { return table.Constraints[i].Name < table.Constraints[j].Name })
		for j := range table.Constraints {
			constraint := &table.Constraints[j]
			sort.Slice(constraint.Columns, func(i, j int) bool { return constraint.Columns[i].Position < constraint.Columns[j].Position })
			for k, column := range constraint.Columns {
				if (column.Name == nil && constraint.Type != "x") || (column.Name != nil && *column.Name == "") ||
					column.Position < 1 || (k > 0 && constraint.Columns[k-1].Position == column.Position) {
					return failure(InvalidCatalog, "constraint_columns")
				}
			}
		}
	}
	return nil
}

func pointer[T any](value T) *T { return &value }

func nullableText(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return pointer(value.String)
}
