package changelog

import (
	"webtyp.com/model"
	"webtyp.com/storage"
)

// floorDay is the day of the mark that holds the floor (1970-01-01 never runs Trim).
const floorDay = 0

// Floor is the highest version whose deletion the log forgot: a reader whose cursor is below it missed deletions it
// can no longer be told about and must copy its tables again (dbsync does).
func (l *Log) Floor() int64 { return l.floor.Load() }

// Trim forgets the deletions recorded more than days days before today. Days count from 1970-01-01 UTC; call it once
// a day (appkit's daily job). Each call notes today's head; the upserts stay (one per row, the log replaces them).
func (l *Log) Trim(today, days int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	tx, err := l.conn.BeginTx()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	marks, err := readMarks(l.conn, tx.Query, storage.Gt(Mark_.Day, int64(floorDay)))
	if err != nil {
		return err
	}
	if len(marks) == 0 || marks[0].Day != today {
		head := l.head.Load()
		if err := run(l.conn, tx, storage.Query{Action: storage.ActionCreate, Table: MarkModel.Name,
			Columns: []string{Mark_.Day, Mark_.Head}, Values: []any{today, head}}, &Mark{}); err != nil {
			return err
		}
		marks = append([]Mark{{Day: today, Head: head}}, marks...)
	}
	var cut *Mark
	for i := range marks { // newest first
		if marks[i].Day <= today-days {
			cut = &marks[i]
			break
		}
	}
	if cut == nil || cut.Head <= l.floor.Load() {
		return tx.Commit()
	}
	steps := []storage.Query{
		{Action: storage.ActionDelete, Table: ChangeModel.Name, Conditions: []storage.Condition{
			storage.Eq(Change_.Op, string(OpDelete)), storage.Lte(Change_.Version, cut.Head)}},
		{Action: storage.ActionDelete, Table: MarkModel.Name, Conditions: []storage.Condition{
			storage.Lt(Mark_.Day, cut.Day)}}, // the floor's own row too: it is written again below
		{Action: storage.ActionCreate, Table: MarkModel.Name, Columns: []string{Mark_.Day, Mark_.Head},
			Values: []any{int64(floorDay), cut.Head}},
	}
	for i, q := range steps {
		var m model.Model = &Mark{}
		if i == 0 {
			m = &Change{}
		}
		if err := run(l.conn, tx, q, m); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	l.floor.Store(cut.Head)
	return nil
}

// readMarks reads the marks matching conds, newest day first, through query (the connection or a transaction).
func readMarks(c storage.Compiler, query func(string, ...any) (storage.Rows, error), conds ...storage.Condition) ([]Mark, error) {
	plan, err := c.Compile(storage.Query{Action: storage.ActionReadAll, Table: MarkModel.Name, Columns: storage.Columns(MarkModel.Fields), Conditions: conds,
		OrderBy: []storage.Order{storage.Desc(Mark_.Day)}}, &Mark{})
	if err != nil {
		return nil, err
	}
	rows, err := query(plan.Query, plan.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Mark
	for rows.Next() {
		var m Mark
		if err := rows.Scan(m.Pointers()...); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// run compiles q and executes it in tx.
func run(c storage.Compiler, tx storage.TxBoundExecutor, q storage.Query, m model.Model) error {
	plan, err := c.Compile(q, m)
	if err != nil {
		return err
	}
	_, err = tx.Exec(plan.Query, plan.Args...)
	return err
}
