package sessiondb

import (
	"reflect"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"gorm.io/gorm"
)

// The official SQLite service maps content and actions (including compacted
// history) into Go structs after Find returns. A GORM callback sees those
// exact rows as raw JSON without a second read or racing a concurrent writer.
type historyCheck struct{}

func (historyCheck) Name() string { return "deerflow:history_json" }
func (c historyCheck) Initialize(db *gorm.DB) error {
	if err := db.Callback().Query().After("gorm:query").Register(c.Name(), checkHistoryJSON); err != nil {
		return err
	}
	return db.Callback().Create().Before("gorm:create").Register(c.Name(), checkHistoryJSON)
}

func checkHistoryJSON(db *gorm.DB) {
	stmt := db.Statement
	if db.Error != nil || stmt.Table != "events" || stmt.Schema == nil {
		return
	}
	check := func(row reflect.Value) bool {
		for _, name := range []string{"content", "actions"} {
			field := stmt.Schema.FieldsByDBName[name]
			if field == nil {
				return false
			}
			raw := field.ReflectValueOf(stmt.Context, row)
			if raw.Kind() != reflect.Slice || raw.Type().Elem().Kind() != reflect.Uint8 {
				return false
			}
			if raw.Len() != 0 && !toolargs.RoundTrips(raw.Bytes()) {
				return false
			}
		}
		return true
	}
	rows := stmt.ReflectValue
	if rows.Kind() == reflect.Slice {
		for i := 0; i < rows.Len(); i++ {
			if !check(rows.Index(i)) {
				db.AddError(harness.ErrExecutionConflict)
				return
			}
		}
	} else if rows.Kind() != reflect.Struct || !check(rows) {
		db.AddError(harness.ErrExecutionConflict)
	}
}
