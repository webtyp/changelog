package changelog

import (
	"sync"
	"sync/atomic"

	"webtyp.com/fmt"
	"webtyp.com/model"
	"webtyp.com/storage"
)

type TxConn interface {
	storage.Conn
	BeginTx() (storage.TxBoundExecutor, error)
}

type NewModel func() model.Model

type Op string

const (
	OpUpsert Op = "upsert" // the row exists (created or updated)
	OpDelete Op = "delete" // the row no longer exists
)

type trackedModel struct {
	name     string
	newModel NewModel
	schema   []model.Field
	columns  []string
	pkIndex  int
	pkName   string
}

type Log struct {
	conn    TxConn
	tracked []trackedModel
	head    atomic.Int64
	floor   atomic.Int64 // the highest version whose deletion was forgotten (Trim)
	mu      sync.Mutex // serialises all tracked writes of this process

	notifyMu sync.Mutex
	notify   []func(head int64)
}

// OnChange registers fn, called after every committed write that recorded at least one change,
// with the new head. It runs in the writer's goroutine, after the log's lock is released (fn may
// read the log); keep it short — a signal, never the data.
func (l *Log) OnChange(fn func(head int64)) {
	if fn == nil {
		return
	}
	l.notifyMu.Lock()
	l.notify = append(l.notify, fn)
	l.notifyMu.Unlock()
}

// changed calls the OnChange callbacks. Callers must not hold l.mu.
func (l *Log) changed(head int64) {
	l.notifyMu.Lock()
	fns := l.notify
	l.notifyMu.Unlock()
	for _, fn := range fns {
		fn(head)
	}
}

func New(conn TxConn, tracked ...NewModel) (*Log, error) {
	if conn == nil {
		return nil, errConnRequired
	}
	if len(tracked) == 0 {
		return nil, errAtLeastOneModel
	}

	l := &Log{
		conn: conn,
	}

	for _, fn := range tracked {
		if fn == nil {
			return nil, errFactoryReturnedNil
		}
		m := fn()
		if m == nil {
			return nil, errFactoryReturnedNil
		}
		name := m.ModelName()
		for _, t := range l.tracked {
			if t.name == name {
				return nil, logError(fmt.Sprintf(string(errTrackedTwice), name))
			}
		}
		schema := m.Schema()
		var pkIdx = -1
		var pkName = ""
		for i, f := range schema {
			if f.IsPK() {
				if f.IsAutoInc() {
					return nil, logError(fmt.Sprintf(string(errNeedsCallerMintedPK), name))
				}
				pkIdx = i
				pkName = f.Name
				break
			}
		}
		if pkIdx == -1 {
			return nil, logError(fmt.Sprintf(string(errNeedsCallerMintedPK), name))
		}
		l.tracked = append(l.tracked, trackedModel{
			name:     name,
			newModel: fn,
			schema:   schema,
			columns:  storage.Columns(schema),
			pkIndex:  pkIdx,
			pkName:   pkName,
		})
	}

	// Read current head
	plan, err := conn.Compile(storage.Query{
		Action:  storage.ActionReadAll,
		Table:   ChangeModel.Name,
		Columns: storage.Columns(ChangeModel.Fields),
		OrderBy: []storage.Order{storage.Desc(Change_.Version)},
		Limit:   1,
	}, &Change{})
	if err != nil {
		return nil, logError(fmt.Sprintf(string(errChangeLogMissing), err))
	}
	rows, err := conn.Query(plan.Query, plan.Args...)
	if err != nil {
		return nil, logError(fmt.Sprintf(string(errChangeLogMissing), err))
	}
	defer rows.Close()

	if rows.Next() {
		var c Change
		if err := rows.Scan(c.Pointers()...); err != nil {
			return nil, err
		}
		l.head.Store(c.Version)
	} // else empty -> head 0

	marks, err := readMarks(conn, conn.Query, storage.Eq(Mark_.Day, floorDay))
	if err != nil {
		return nil, logError(fmt.Sprintf(string(errChangeLogMissing), err))
	}
	if len(marks) > 0 {
		l.floor.Store(marks[0].Head)
	}

	return l, nil
}

func (l *Log) Since(cursor int64, limit int) ([]Change, error) {
	if limit <= 0 {
		return nil, errLimitPositive
	}

	plan, err := l.conn.Compile(storage.Query{
		Action:  storage.ActionReadAll,
		Table:   ChangeModel.Name,
		Columns: storage.Columns(ChangeModel.Fields),
		Conditions: []storage.Condition{
			storage.Gt(Change_.Version, cursor),
			storage.Lte(Change_.Version, l.Head()),
		},
		OrderBy: []storage.Order{storage.Asc(Change_.Version)},
		Limit:   limit,
	}, &Change{})
	if err != nil {
		return nil, err
	}

	rows, err := l.conn.Query(plan.Query, plan.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var changes []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(c.Pointers()...); err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, rows.Err()
}

func (l *Log) Head() int64 {
	return l.head.Load()
}

type pendingWrite struct {
	query storage.Query
	model model.Model
	plan  storage.Plan
}

func (l *Log) Compile(q storage.Query, m model.Model) (storage.Plan, error) {
	inner, err := l.conn.Compile(q, m)
	if err != nil {
		return inner, err
	}
	if (q.Action == storage.ActionCreate || q.Action == storage.ActionUpdate || q.Action == storage.ActionDelete) && m != nil {
		name := m.ModelName()
		isTracked := false
		for _, t := range l.tracked {
			if t.name == name {
				isTracked = true
				break
			}
		}
		if isTracked {
			return storage.Plan{
				Mode:  inner.Mode,
				Query: inner.Query,
				Args:  []any{&pendingWrite{query: q, model: m, plan: inner}},
			}, nil
		}
	}
	return inner, nil
}

func (l *Log) Exec(query string, args ...any) (storage.Result, error) {
	if len(args) == 1 {
		if pw, ok := args[0].(*pendingWrite); ok {
			return l.execTracked(pw)
		}
	}
	return l.conn.Exec(query, args...)
}

func (l *Log) execTracked(pw *pendingWrite) (storage.Result, error) {
	res, head, moved, err := l.writeTracked(pw)
	if moved {
		l.changed(head) // after the lock is released
	}
	return res, err
}

// writeTracked commits pw and its change-log rows; moved reports whether the head advanced.
func (l *Log) writeTracked(pw *pendingWrite) (res storage.Result, head int64, moved bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	tx, err := l.conn.BeginTx()
	if err != nil {
		return nil, 0, false, err
	}
	defer tx.Rollback()

	before := l.head.Load()
	head = before
	if res, err = doTrackedWrite(tx, l.conn, pw, l.tracked, &head); err != nil {
		return nil, 0, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, 0, false, err
	}
	l.head.Store(head)
	return res, head, head != before, nil
}

func doTrackedWrite(tx storage.TxBoundExecutor, compiler storage.Compiler, pw *pendingWrite, tracked []trackedModel, head *int64) (storage.Result, error) {
	var ids []string
	name := pw.model.ModelName()

	var tm trackedModel
	for _, t := range tracked {
		if t.name == name {
			tm = t
			break
		}
	}

	if pw.query.Action == storage.ActionCreate {
		pkName := tm.pkName
		idx := -1
		for i, col := range pw.query.Columns {
			if col == pkName {
				idx = i
				break
			}
		}
		if idx == -1 || idx >= len(pw.query.Values) {
			return nil, logError(fmt.Sprintf(string(errCreateNoPKValue), pw.query.Table))
		}
		val := pw.query.Values[idx]
		if val == nil {
			return nil, logError(fmt.Sprintf(string(errCreateNoPKValue), pw.query.Table))
		}
		ids = append(ids, fmt.Convert(val).String())
	} else {
		fresh := tm.newModel()

		plan, err := compiler.Compile(storage.Query{
			Action:     storage.ActionReadAll,
			Table:      pw.query.Table,
			Columns:    tm.columns,
			Conditions: pw.query.Conditions,
		}, fresh)
		if err != nil {
			return nil, err
		}
		rows, err := tx.Query(plan.Query, plan.Args...)
		if err != nil {
			return nil, err
		}

		schema := tm.schema
		idx := tm.pkIndex
		for rows.Next() {
			ptrs := fresh.Pointers()
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, err
			}
			vals := model.ReadValues(schema, ptrs)
			ids = append(ids, fmt.Convert(vals[idx]).String())
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// Exec original write
	res, err := tx.Exec(pw.plan.Query, pw.plan.Args...)
	if err != nil {
		return nil, err
	}

	// For create, we collected ID before Exec.
	// For update/delete, we collected ID before Exec, which matches the condition.

	// Record changes
	op := OpUpsert
	if pw.query.Action == storage.ActionDelete {
		op = OpDelete
	}
	for _, id := range ids {
		*head = *head + 1

		// delete existing change log rows
		delPlan, err := compiler.Compile(storage.Query{
			Action: storage.ActionDelete,
			Table:  ChangeModel.Name,
			Conditions: []storage.Condition{
				storage.Eq(Change_.TableName, pw.query.Table),
				storage.Eq(Change_.RowId, id),
			},
		}, &Change{})
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(delPlan.Query, delPlan.Args...); err != nil {
			return nil, err
		}

		// insert new change log row
		c := &Change{
			Version:   *head,
			TableName: pw.query.Table,
			RowId:     id,
			Op:        string(op),
		}
		insPlan, err := compiler.Compile(storage.Query{
			Action:  storage.ActionCreate,
			Table:   ChangeModel.Name,
			Columns: []string{Change_.Version, Change_.TableName, Change_.RowId, Change_.Op},
			Values:  []any{c.Version, c.TableName, c.RowId, c.Op},
		}, c)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(insPlan.Query, insPlan.Args...); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (l *Log) QueryRow(query string, args ...any) storage.Scanner {
	return l.conn.QueryRow(query, args...)
}

func (l *Log) Query(query string, args ...any) (storage.Rows, error) {
	return l.conn.Query(query, args...)
}

func (l *Log) Close() error {
	return l.conn.Close()
}
