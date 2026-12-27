package jsonutil

import (
	"encoding/json"
	"testing"
)

func TestPayloadIntegerPrecision(t *testing.T) {
	for _, raw := range []string{
		`{"text":"id 9223372036854775808, \"id\": 9007199254740993"}`,
		`["1234567890123456",123456789012345,"1234567890123456"]`,
	} {
		if hasLongInteger([]byte(raw)) {
			t.Fatal("digits inside a string should not switch decoders", raw)
		}
	}
	raw := []byte(`["\\",9007199254740991,9007199254740993,{"id":-9223372036854775809},0.25]`)
	var arr []any
	if err := UnmarshalPayload(raw, &arr); err != nil || arr[1] != float64(9007199254740991) || arr[2] != json.Number("9007199254740993") || arr[3].(map[string]any)["id"] != json.Number("-9223372036854775809") || arr[4] != 0.25 {
		t.Fatal(arr, err)
	}
	for _, invalid := range []string{`[9007199254740993] {}`, `[9007199254740993,1e999]`} {
		if UnmarshalPayload([]byte(invalid), &arr) == nil {
			t.Fatal("invalid payload accepted", invalid)
		}
	}
}
