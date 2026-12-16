package gorm

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// DefaultCreateBatchSize is the default number of rows per multi-row INSERT
// when batchSize is not specified or <= 0.
//
// This value balances SQLite's bind-parameter limit (32766) and transaction
// lock duration. For a struct with ~20 columns, 500 * 20 = 10000 < 32766.
const DefaultCreateBatchSize = 500

const (
	sqliteMaxBatchBindVars   = 32766
	mysqlMaxBatchBindVars    = 65535
	postgresMaxBatchBindVars = 65535
	mssqlMaxBatchBindVars    = 2100
)

type batchCreateRow struct {
	value        interface{}
	hookScope    *Scope
	primaryField *Field
	columns      []string
}

// CreateInBatches inserts a slice of records in batches.
// Each batch is a multi-row INSERT statement unless the dialect bounds source
// rows through BatchCreateDialect, for example to read each generated identity
// safely from its own INSERT result.
//
// BeforeSave/BeforeCreate/AfterCreate/AfterSave hooks are called for every
// element individually, just like v1's Create.
//
// If batchSize <= 0, DefaultCreateBatchSize (500) is used. Nil pointer and
// interface elements are skipped, so a sparse slice can be passed as is.
//
//	db.CreateInBatches(&users)        // uses DefaultCreateBatchSize
//	db.CreateInBatches(&users, 100)   // explicit batch size
func (s *DB) CreateInBatches(value interface{}, batchSize ...int) *DB {
	size := DefaultCreateBatchSize
	if len(batchSize) > 0 && batchSize[0] > 0 {
		size = batchSize[0]
	}
	return s.createInBatches(value, size, nil)
}

// createInBatches is the engine behind CreateInBatches and SaveInBatches. save
// is nil for a plain insert; SaveInBatches passes the upsert it wants, so the
// behavior travels as an argument instead of as state left on the DB handle.
func (s *DB) createInBatches(value interface{}, size int, save *batchSave) *DB {
	if save != nil {
		if _, ok := s.Get("gorm:insert_option"); ok {
			return batchErrorDB(s.clone(), errors.New("gorm: SaveInBatches builds its own conflict clause and cannot be combined with gorm:insert_option"))
		}
	}

	// Resolve the slice.
	rv := reflect.ValueOf(value)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		if save != nil {
			return batchErrorDB(s.clone(), fmt.Errorf("gorm: SaveInBatches requires a slice or array, got %T", value))
		}
		// Not a slice — fall back to single Create.
		return s.Create(value)
	}

	n := rv.Len()
	if n == 0 {
		return s.clone()
	}

	// Detect if we're already inside a transaction (v1 Begin() fails on a
	// sql.Tx because it's not a sqlDb). If so, use the current DB directly
	// without nesting Begin/Commit. Otherwise, wrap in a transaction.
	var txn *DB
	var ownTxn bool
	if _, ok := s.db.(sqlDb); ok {
		txn = s.Begin()
		ownTxn = true
	} else {
		// Already inside a transaction — use the clone directly.
		txn = s.clone()
		ownTxn = false
	}
	if txn.Error != nil {
		return txn
	}

	defer func() {
		if r := recover(); r != nil {
			if ownTxn {
				txn.Rollback()
			}
			panic(r)
		}
	}()

	totalRowsAffected := int64(0)

	for start := 0; start < n; start += size {
		end := start + size
		if end > n {
			end = n
		}

		rowsAffected, err := createBatch(txn, rv, start, end, save)
		if err != nil {
			txn.AddError(err)
			if ownTxn {
				txn.Rollback()
			}
			return txn
		}
		totalRowsAffected += rowsAffected
	}

	if ownTxn {
		txn.Commit()
	}
	txn.RowsAffected = totalRowsAffected
	return txn
}

// Only a homogeneous slice of structs without create/save hooks can share
// field wrappers. A hook can retain the scope or any of its fields.
func canReuseBatchScope(elem reflect.Type) bool {
	if elem.Kind() == reflect.Ptr {
		elem = elem.Elem()
	}
	if elem.Kind() != reflect.Struct {
		return false
	}
	ptr := reflect.PtrTo(elem)
	for _, name := range [...]string{"BeforeSave", "BeforeCreate", "AfterCreate", "AfterSave"} {
		if _, ok := ptr.MethodByName(name); ok {
			return false
		}
	}
	return true
}

type batchCreateState struct {
	txn           *DB
	now           interface{} // Box the batch timestamp once for Field.Set and SQL arguments.
	save          *batchSave
	quotedColumns map[string]string
	scratch       *Scope
	values        []interface{}
	hasExpr       bool
}

// createBatch prepares rows once, then splits them by column shape and the
// target database's bind-variable limit. Rows with different default/primary
// key shapes cannot share one VALUES clause without changing Create semantics.
func createBatch(txn *DB, rv reflect.Value, start, end int, save *batchSave) (int64, error) {
	// Avoid sizing the row and argument buffers for holes in sparse slices.
	capacity := end - start
	switch rv.Type().Elem().Kind() {
	case reflect.Ptr, reflect.Interface:
		for i := start; i < end; i++ {
			if isNilBatchElem(rv.Index(i)) {
				capacity--
			}
		}
	}
	rows := make([]batchCreateRow, 0, capacity)
	state := batchCreateState{txn: txn, now: txn.nowFunc(), save: save}
	var expectedColumns []string
	// A single batch uses one dialect. Reuse the quoted form of recurring
	// column names across rows, including rows that omit a defaulted field.
	if end-start > 1 {
		state.quotedColumns = make(map[string]string)
		if canReuseBatchScope(rv.Type().Elem()) {
			state.scratch = &Scope{db: txn, Search: &search{}}
		}
	}
	for i := start; i < end; i++ {
		elem := rv.Index(i)
		// Nil pointers and interfaces are not rows. Skip them for both insert and
		// upsert so a sparse slice can be handed over as is.
		if isNilBatchElem(elem) {
			continue
		}
		rows = append(rows, batchCreateRow{})
		row := &rows[len(rows)-1]
		before := len(state.values)
		if err := state.prepareRow(row, elem, expectedColumns); err != nil {
			return 0, err
		}
		if len(state.values)-before != len(row.columns) {
			return 0, errors.New("gorm: inconsistent columns in CreateInBatches")
		}
		expectedColumns = row.columns
		if len(rows) == 1 && capacity > 1 {
			// Estimate using the actual insert columns, excluding skipped fields.
			state.values = slices.Grow(state.values, (capacity-1)*len(expectedColumns))
		}
	}

	var totalRowsAffected int64
	for groupStart := 0; groupStart < len(rows); {
		dialect := txn.Dialect()
		maxRows := maxCreateBatchRows(dialect.GetName(), len(rows[groupStart].columns), len(rows)-groupStart)
		if extension, ok := dialect.(BatchCreateDialect); ok {
			if limit := extension.BatchCreateMaxRows(); limit > 0 && limit < maxRows {
				maxRows = limit
			}
		}
		groupEnd := groupStart + 1
		for groupEnd < len(rows) && groupEnd-groupStart < maxRows && sameBatchColumns(rows[groupStart].columns, rows[groupEnd].columns) {
			groupEnd++
		}

		// Each column contributes one entry before SQL expressions are expanded.
		n := (groupEnd - groupStart) * len(rows[groupStart].columns)
		args := state.values[:n:n]
		state.values = state.values[n:]
		rowsAffected, err := state.executeRows(rows[groupStart:groupEnd], args)
		if err != nil {
			return totalRowsAffected, err
		}
		totalRowsAffected += rowsAffected
		groupStart = groupEnd
	}
	return totalRowsAffected, nil
}

// isNilBatchElem reports whether a slice element is a nil pointer or interface.
func isNilBatchElem(elem reflect.Value) bool {
	for elem.Kind() == reflect.Interface {
		if elem.IsNil() {
			return true
		}
		elem = elem.Elem()
	}
	return elem.Kind() == reflect.Ptr && elem.IsNil()
}

// prepareRow collects one element's column values. A save stamps
// UpdatedAt on every row (gorm v2's Save does the same) so an update is visible
// even when the struct was loaded from the database; a plain create only fills
// a blank one.
func (state *batchCreateState) prepareRow(row *batchCreateRow, elem reflect.Value, expectedColumns []string) error {
	for elem.Kind() == reflect.Interface {
		if elem.IsNil() {
			return fmt.Errorf("gorm: nil interface in CreateInBatches")
		}
		elem = elem.Elem()
	}

	var value interface{}
	if elem.Kind() == reflect.Ptr {
		if elem.IsNil() {
			return fmt.Errorf("gorm: nil pointer in CreateInBatches")
		}
		value = elem.Interface()
	} else {
		if !elem.CanAddr() {
			return ErrUnaddressable
		}
		value = elem.Addr().Interface()
	}

	scope := state.scratch
	if scope != nil {
		scope.Value = value
		// The first row initializes the wrappers lazily via Fields.
		// Rebind each one before inspecting timestamps or defaults.
		model := scope.IndirectValue()
		for i := range scope.fieldStorage {
			field := &scope.fieldStorage[i]
			*field = field.StructField.bindField(model)
		}
	} else {
		// Keep each hook's own scope and search while sharing the transaction.
		scope = &Scope{db: state.txn, Value: value, Search: &search{}}
		if !scope.HasError() {
			scope.CallMethod("BeforeSave")
		}
		if !scope.HasError() {
			scope.CallMethod("BeforeCreate")
		}
	}
	if scope.HasError() {
		return scope.db.Error
	}

	if field, ok := scope.FieldByName("CreatedAt"); ok && field.IsBlank {
		if err := field.Set(state.now); err != nil {
			return err
		}
	}
	if field, ok := scope.FieldByName("UpdatedAt"); ok && (state.save != nil || field.IsBlank) {
		if err := field.Set(state.now); err != nil {
			return err
		}
	}

	fields := scope.Fields()
	row.value = value
	columnsMatch := expectedColumns != nil
	columnIndex := 0
	appendColumn := func(name string, value interface{}) {
		column, ok := state.quotedColumns[name]
		if !ok {
			column = scope.Quote(name)
			if state.quotedColumns != nil {
				state.quotedColumns[name] = column
			}
		}
		if columnsMatch && (columnIndex >= len(expectedColumns) || expectedColumns[columnIndex] != column) {
			row.columns = append(row.columns, expectedColumns[:columnIndex]...)
			columnsMatch = false
		}
		if !columnsMatch {
			row.columns = append(row.columns, column)
		}
		if _, ok := value.(*SqlExpr); ok {
			state.hasExpr = true
		}
		state.values = append(state.values, value)
		columnIndex++
	}

	for _, field := range fields {
		if field.IsPrimaryKey && state.save == nil {
			row.primaryField = field
		}
		if !scope.changeableField(field) {
			continue
		}
		if field.IsNormal && !field.IsIgnored {
			if field.IsBlank && field.HasDefaultValue {
				continue
			}
			// A save keyed on a natural key never writes the primary key: the
			// database assigns it on insert and keeps it on update.
			if state.save != nil && field.IsPrimaryKey && !state.save.keepsPrimaryKey(field) {
				continue
			}
			if !field.IsPrimaryKey || !field.IsBlank {
				appendColumn(field.DBName, state.fieldValue(field.Field))
			}
			continue
		}
		if field.Relationship != nil && field.Relationship.Kind == "belongs_to" {
			for _, foreignKey := range field.Relationship.ForeignDBNames {
				if foreignField, ok := scope.FieldByName(foreignKey); ok && !scope.changeableField(foreignField) {
					appendColumn(foreignField.DBName, foreignField.Field.Interface())
				}
			}
		}
	}
	if columnsMatch {
		if columnIndex == len(expectedColumns) {
			row.columns = expectedColumns
		} else {
			row.columns = append(row.columns, expectedColumns[:columnIndex]...)
		}
	}
	if state.scratch == nil {
		row.hookScope = scope
	} else if row.primaryField != nil {
		// ID assignment happens after all rows have been prepared.
		primary := *row.primaryField
		row.primaryField = &primary
	}
	return nil
}

// Interface copies addressable fields into fresh storage. Boxing common
// scalar values directly lets Go reuse small integer and boolean values.
// Match exact types so named fields keep their methods (e.g. driver.Valuer).
func (state *batchCreateState) fieldValue(v reflect.Value) interface{} {
	switch v.Type() {
	case reflect.TypeOf(false):
		return v.Bool()
	case reflect.TypeOf(int(0)):
		return int(v.Int())
	case reflect.TypeOf(int64(0)):
		return v.Int()
	case reflect.TypeOf(uint(0)):
		return uint(v.Uint())
	case reflect.TypeOf(uint64(0)):
		return v.Uint()
	case reflect.TypeOf(time.Time{}):
		if v.Equal(reflect.ValueOf(state.now)) {
			return state.now
		}
	}
	return v.Interface()
}

func (state *batchCreateState) executeRows(rows []batchCreateRow, args []interface{}) (int64, error) {
	txn, save := state.txn, state.save
	if len(rows) == 0 {
		return 0, nil
	}

	scope := txn.NewScope(rows[0].value)
	columns := rows[0].columns

	var extraOption string
	if value, ok := scope.Get("gorm:insert_option"); ok {
		extraOption = fmt.Sprint(value)
	}
	var fullSave BatchSaveDialect
	if save != nil {
		fullSave, _ = scope.Dialect().(BatchSaveDialect)
		if fullSave == nil && len(columns) > 0 {
			// Existing suffix-based dialects keep their original statement path.
			option, err := save.insertOption(scope, columns)
			if err != nil {
				return 0, err
			}
			extraOption = option
		}
	}
	var insertModifier string
	if value, ok := scope.Get("gorm:insert_modifier"); ok {
		insertModifier = strings.ToUpper(fmt.Sprint(value))
		if insertModifier == "INTO" {
			insertModifier = ""
		}
	}

	if fullSave != nil && insertModifier != "" {
		return 0, errors.New("gorm: SaveInBatches full-statement upsert cannot be combined with gorm:insert_modifier")
	}
	var quotedTarget, updates []string
	if fullSave != nil {
		var err error
		quotedTarget, updates, err = save.statementColumns(scope, columns)
		if err != nil {
			return 0, err
		}
		// A blank generated integer primary key identifies a fresh row. There
		// is no source key to match, so use an ordinary INSERT. Missing logical
		// conflict columns are never allowed to bypass the upsert builder.
		if save.generatedPrimaryInsert(scope, columns) {
			fullSave = nil
		}
	}

	if len(columns) == 0 {
		if fullSave != nil {
			return 0, errors.New("gorm: SaveInBatches has no values for its conflict target")
		}
		if len(rows) != 1 {
			return 0, fmt.Errorf("gorm: cannot batch multiple DEFAULT VALUES rows")
		}
		scope.Raw(fmt.Sprintf(
			"INSERT%v INTO %v %v%v",
			addExtraSpaceIfExist(insertModifier),
			scope.QuotedTableName(),
			scope.Dialect().DefaultValueStr(),
			addExtraSpaceIfExist(extraOption),
		))
	} else {
		// Ordinary values are already in statement order. Expressions may
		// expand to any number of parameters, so bind those into fresh storage.
		scope.SQLVars = args
		if state.hasExpr {
			scope.SQLVars = make([]interface{}, 0, len(args))
		}

		bind := func(index int) string {
			if state.hasExpr {
				return scope.AddToVars(args[index])
			}
			return scope.Dialect().BindVar(index + 1)
		}

		if fullSave != nil {
			sourceValues := make([][]string, len(rows))
			for i := range rows {
				sourceValues[i] = make([]string, len(columns))
				for j := range columns {
					sourceValues[i][j] = bind(i*len(columns) + j)
				}
			}
			statement, err := fullSave.BatchSaveSQL(scope.QuotedTableName(), columns, quotedTarget, updates, sourceValues)
			if err != nil {
				return 0, err
			}
			scope.Raw(statement)
		} else {
			header := fmt.Sprintf("INSERT%v INTO %v (%v) VALUES ", addExtraSpaceIfExist(insertModifier),
				scope.QuotedTableName(), strings.Join(columns, ","))
			var sql strings.Builder
			sql.Grow(len(header) + len(rows)*(len(columns)*2+2) + len(extraOption))
			sql.WriteString(header)
			for i := range rows {
				if i > 0 {
					sql.WriteByte(',')
				}
				sql.WriteByte('(')
				for j := range columns {
					if j > 0 {
						sql.WriteByte(',')
					}
					// Normalize ordinary question marks before Raw to avoid a
					// second full statement allocation on SQLite and MySQL.
					placeholder := bind(i*len(columns) + j)
					if placeholder == "$$$" {
						placeholder = "?"
					}
					sql.WriteString(placeholder)
				}
				sql.WriteByte(')')
			}
			sql.WriteString(addExtraSpaceIfExist(extraOption))
			scope.Raw(sql.String())
		}
	}

	result, err := scope.SQLDB().Exec(scope.SQL, scope.SQLVars...)
	if err != nil {
		return 0, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		rowsAffected = 0
	}

	// An upsert cannot tell which rows were inserted and which were updated, so
	// last-insert-id arithmetic would write wrong primary keys into the caller's
	// structs. A save leaves them alone.
	if save == nil {
		if extension, ok := scope.Dialect().(BatchCreateDialect); ok && extension.BatchCreateMaxRows() == 1 {
			if err := assignSingleBatchPrimaryKey(rows, rowsAffected, result.LastInsertId); err != nil {
				return rowsAffected, err
			}
		} else if err := assignBatchPrimaryKeys(scope.Dialect().GetName(), rows, rowsAffected, result.LastInsertId); err != nil {
			return rowsAffected, err
		}
	}
	for _, row := range rows {
		if row.hookScope == nil {
			continue
		}
		if !row.hookScope.HasError() {
			row.hookScope.CallMethod("AfterCreate")
		}
		if !row.hookScope.HasError() {
			row.hookScope.CallMethod("AfterSave")
		}
		if row.hookScope.HasError() {
			return rowsAffected, row.hookScope.db.Error
		}
	}
	return rowsAffected, nil
}

// assignSingleBatchPrimaryKey reads the result belonging to this row. Unlike
// multi-row assignment it does not infer IDs from a database sequence.
func assignSingleBatchPrimaryKey(rows []batchCreateRow, rowsAffected int64, lastInsertID func() (int64, error)) error {
	if len(rows) != 1 || rowsAffected != 1 {
		return nil
	}
	field := rows[0].primaryField
	if field == nil || !field.IsBlank {
		return nil
	}
	id, err := lastInsertID()
	if err != nil {
		return err
	}
	return field.Set(id)
}

func assignBatchPrimaryKeys(dialect string, rows []batchCreateRow, rowsAffected int64, lastInsertID func() (int64, error)) error {
	if len(rows) == 0 || rowsAffected != int64(len(rows)) {
		return nil
	}
	primaryField := rows[0].primaryField
	if primaryField == nil || !primaryField.IsBlank {
		return nil
	}

	firstID, err := lastInsertID()
	if err != nil {
		return nil
	}
	switch dialect {
	case "sqlite3":
		firstID -= rowsAffected - 1
	case "mysql":
		// MySQL reports the first generated ID for a multi-row INSERT.
	default:
		return nil
	}
	if firstID <= 0 {
		return nil
	}

	for index, row := range rows {
		field := row.primaryField
		if field == nil || !field.IsBlank {
			continue
		}
		if err := field.Set(firstID + int64(index)); err != nil {
			return err
		}
	}
	return nil
}

func maxCreateBatchRows(dialect string, columnCount, requested int) int {
	if requested < 1 {
		requested = 1
	}
	if columnCount < 1 {
		return 1
	}

	maxBindVars := 0
	switch dialect {
	case "sqlite3":
		maxBindVars = sqliteMaxBatchBindVars
	case "mysql":
		maxBindVars = mysqlMaxBatchBindVars
	case "postgres":
		maxBindVars = postgresMaxBatchBindVars
	case "mssql":
		maxBindVars = mssqlMaxBatchBindVars
	}
	if maxBindVars == 0 {
		return requested
	}
	if bounded := maxBindVars / columnCount; bounded < requested {
		if bounded < 1 {
			return 1
		}
		return bounded
	}
	return requested
}

func sameBatchColumns(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
