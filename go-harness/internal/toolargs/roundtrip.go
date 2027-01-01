package toolargs

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ADKObject preserves the permission matcher's key policy, including MCP's
// single-spelling exception. ADK stores arguments as map[string]any, so a
// plain json.Unmarshal would both hide duplicates and round some numbers.
func ADKObject(raw []byte, mcp bool) bool {
	if !utf8.Valid(raw) {
		return false
	}
	fields, ok := object(raw, mcp)
	if !ok {
		return false
	}
	for _, v := range fields {
		if !roundTrips(v, 1, 64) {
			return false
		}
	}
	return true
}

// RoundTrips checks an entire persisted event field before ADK decodes it.
// Allow headroom for content, parts and compaction wrappers around arguments.
func RoundTrips(raw []byte) bool {
	return utf8.Valid(raw) && roundTrips(raw, 0, 80)
}

func roundTrips(raw []byte, depth, limit int) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if !checkValue(d, depth, limit) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func checkValue(d *json.Decoder, depth, limit int) bool {
	if depth > limit {
		return false
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	if n, ok := token.(json.Number); ok {
		return sameNumber(n)
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return true
	}
	keys := map[string]bool{}
	for d.More() {
		if token == json.Delim('{') {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok || keys[key] {
				return false
			}
			keys[key] = true
		}
		if !checkValue(d, depth+1, limit) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

// Match the exact decimal value that encoding/json will send to the tool.
// The shortest decimal for a float need not equal its binary value: 0.1
// round-trips, but 9007199254740993 and 1e-500 do not.
func sameNumber(n json.Number) bool {
	f, err := n.Float64()
	if err != nil {
		return false
	}
	wire, err := json.Marshal(f)
	if err != nil {
		return false
	}
	if string(wire) == string(n) {
		return true
	}
	a, ea, ok := decimal(string(n))
	b, eb, ok2 := decimal(string(wire))
	return ok && ok2 && a == b && ea == eb
}

// Both inputs are already valid JSON numbers. Compare significand and
// exponent separately; never expand powers of ten, even for hostile exponents.
func decimal(raw string) (string, int64, bool) {
	mantissa := raw
	var exponent int64
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		var err error
		exponent, err = strconv.ParseInt(raw[i+1:], 10, 32)
		if err != nil {
			return "", 0, false
		}
		mantissa = raw[:i]
	}
	digits, negative := strings.CutPrefix(mantissa, "-")
	if left, right, ok := strings.Cut(digits, "."); ok {
		exponent -= int64(len(right))
		digits = left + right
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0", 0, true
	}
	sig := strings.TrimRight(digits, "0")
	exponent += int64(len(digits) - len(sig))
	if negative {
		sig = "-" + sig
	}
	return sig, exponent, true
}
