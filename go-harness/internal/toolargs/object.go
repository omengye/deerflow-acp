// Package toolargs validates the top-level object shared by policy and dispatch.
package toolargs

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Object uses decoded keys so escaped spellings cannot hide duplicates.
// Go's struct decoder also accepts case-insensitive field names, whereas a
// permission matcher has to see the exact field that will be executed.
func Object(raw []byte) (map[string]json.RawMessage, bool) {
	return object(raw, false)
}

// MCP servers define their own field casing. Fold a single spelling for
// matching only. Multiple spellings of a policy field remain ambiguous.
func MCPObject(raw []byte) (map[string]json.RawMessage, bool) {
	return object(raw, true)
}

func object(raw []byte, foldNames bool) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if open, err := d.Token(); err != nil || open != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		for _, name := range permissionFields {
			if strings.EqualFold(key, name) {
				if key != name && !foldNames {
					return nil, false
				}
				key = name
				break
			}
		}
		if fields[key] != nil {
			return nil, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if close, err := d.Token(); err != nil || close != json.Delim('}') {
		return nil, false
	}
	_, err := d.Token()
	return fields, err == io.EOF
}

var permissionFields = []string{
	"command", "cmd", "script", "executable", "args",
	"path", "file_path", "target_path", "source_path", "source", "destination", "dest", "from", "to", "directory", "dir",
}
