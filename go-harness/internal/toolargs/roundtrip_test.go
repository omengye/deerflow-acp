package toolargs

import (
	"strings"
	"testing"
)

func TestADKObjectRoundTrip(t *testing.T) {
	for _, s := range []string{"0", "-0.0", "1.00", "1E+002", "-123.4500e-9", "1e-308", "5e-324", "9007199254740992", "9007199254740994", "9.007199254740992e15", "1e20", "1.7976931348623157e308", "0.10000000000000000000000", `"9007199254740993"`} {
		for _, raw := range []string{`{"value":` + s + `}`, `{"x":[1,{"y":[` + s + `]}]}`} {
			if !ADKObject([]byte(raw), false) || !RoundTrips([]byte(raw)) {
				t.Errorf("rejected unchanged value %s", raw)
			}
		}
	}
	for _, s := range []string{"9007199254740993", "-9007199254740993", "90071992547409930e-1", "9.007199254740993E+15", "9223372036854775807", "0.10000000000000001", "1e-324", "1e309", "1e1000000000", "1e-1000000000", "1e" + strings.Repeat("9", 10000)} {
		for _, raw := range []string{`{"value":` + s + `}`, `{"x":[1,{"y":[` + s + `]}]}`} {
			if ADKObject([]byte(raw), false) || ADKObject([]byte(raw), true) || RoundTrips([]byte(raw)) {
				t.Errorf("admitted lossy number %.60s", raw)
			}
		}
	}
	for _, s := range []string{`{"x":1,"x":2}`, `{"x":[{"a":0,"\u0061":1}]}`, `{"command":"ls","Command":"pwd"}`, `{"v":01}`, `{"v":1}{}`, `{"v":` + strings.Repeat("[", 65) + "1" + strings.Repeat("]", 65) + "}"} {
		if ADKObject([]byte(s), false) || ADKObject([]byte(s), true) {
			t.Errorf("accepted ambiguous JSON %.60s", s)
		}
	}
}
