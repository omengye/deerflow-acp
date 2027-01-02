package sessiondb

import (
	"bytes"
	"encoding/json"
	"reflect"

	"github.com/omengye/deerflow-acp/go-harness/harness"
	"github.com/omengye/deerflow-acp/go-harness/internal/toolargs"
	"gorm.io/gorm"
)

// Validate that stored/loaded FunctionCall.Args JSON numbers round-trip
// losslessly through float64, without rejecting >2^53 integers in tool
// responses, state deltas, or non-event queries.
type historyCheck struct{}

func (historyCheck) Name() string { return "deerflow:history_json" }
func (c historyCheck) Initialize(db *gorm.DB) error {
	if err := db.Callback().Query().After("gorm:query").Register(c.Name(), checkHistoryJSON); err != nil {
		return err
	}
	return db.Callback().Create().Before("gorm:create").Register(c.Name(), checkHistoryJSON)
}

func checkContentFunctionCallArgs(raw []byte) bool {
	if len(raw) == 0 || !bytes.Contains(raw, []byte("functionCall")) {
		return true
	}
	var content struct {
		Parts []struct {
			FunctionCall *struct {
				Args json.RawMessage `json:"args"`
			} `json:"functionCall"`
		} `json:"parts"`
	}
	if json.Unmarshal(raw, &content) != nil {
		return true
	}
	for _, p := range content.Parts {
		if p.FunctionCall != nil && len(p.FunctionCall.Args) > 0 {
			if !toolargs.RoundTrips(p.FunctionCall.Args) {
				return false
			}
		}
	}
	return true
}

func checkHistoryJSON(db *gorm.DB) {
	stmt := db.Statement
	if db.Error != nil || stmt.Table != "events" || stmt.Schema == nil {
		return
	}
	field := stmt.Schema.FieldsByDBName["content"]
	if field == nil {
		return
	}
	check := func(row reflect.Value) bool {
		if row.Kind() == reflect.Pointer {
			if row.IsNil() {
				return true
			}
			row = row.Elem()
		}
		if row.Kind() != reflect.Struct {
			return true
		}
		raw := field.ReflectValueOf(stmt.Context, row)
		if raw.Kind() != reflect.Slice || raw.Type().Elem().Kind() != reflect.Uint8 {
			return true
		}
		return checkContentFunctionCallArgs(raw.Bytes())
	}
	rows := stmt.ReflectValue
	if rows.Kind() == reflect.Slice {
		for i := 0; i < rows.Len(); i++ {
			if !check(rows.Index(i)) {
				db.AddError(harness.ErrExecutionConflict)
				return
			}
		}
	} else if rows.Kind() == reflect.Struct || rows.Kind() == reflect.Pointer {
		if !check(rows) {
			db.AddError(harness.ErrExecutionConflict)
		}
	}
}
