package changelog

import "webtyp.com/model"

var ChangeModel = model.Definition{
	Name: "change_log",
	Fields: model.Fields{
		{Name: "version", Type: model.Int(), DB: &model.FieldDB{PK: true}},
		{Name: "table_name", Type: model.Text(), NotNull: true},
		{Name: "row_id", Type: model.Text(), NotNull: true},
		{Name: "op", Type: model.Text(), NotNull: true},
	},
}

// MarkModel notes the head of the log on each day Trim ran; the row of day floorDay holds the floor: the deletions
// at or below it were forgotten.
var MarkModel = model.Definition{
	Name: "change_log_mark",
	Fields: model.Fields{
		{Name: "day", Type: model.Int(), DB: &model.FieldDB{PK: true}},
		{Name: "head", Type: model.Int(), NotNull: true},
	},
}
