package jsonutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
)

// UnmarshalPayload preserves integer IDs outside the exact range of float64.
// Keep the usual numeric types for indexes, sampling parameters and usage.
func UnmarshalPayload(data []byte, dst any) error {
	if !hasLongInteger(data) {
		return json.Unmarshal(data, dst)
	}
	return DecodePayload(bytes.NewReader(data), dst)
}

func DecodePayload(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := EnsureEOF(dec); err != nil {
		return err
	}
	switch v := dst.(type) {
	case *map[string]any:
		_, err := payloadNumbers(*v)
		return err
	case *[]any:
		_, err := payloadNumbers(*v)
		return err
	case *any:
		n, err := payloadNumbers(*v)
		*v = n
		return err
	}
	return nil
}

func hasLongInteger(b []byte) bool {
	if len(b) < 16 {
		return false
	}
	digits := 0
	for i := 0; i < len(b); i++ {
		if b[i] >= '0' && b[i] <= '9' {
			digits++
			if digits == 16 {
				return true
			}
			continue
		}
		digits = 0
		if b[i] != '"' {
			continue
		}
		// Skip string data, including quoted IDs and escaped tool arguments.
		for {
			end := bytes.IndexByte(b[i+1:], '"')
			if end < 0 {
				return false
			}
			i += end + 1
			j := i
			for j > 0 && b[j-1] == '\\' {
				j--
			}
			if (i-j)%2 == 0 {
				break
			}
		}
	}
	return false
}

func payloadNumbers(v any) (any, error) {
	var err error
	switch x := v.(type) {
	case json.Number:
		if len(x) >= 16 && !strings.ContainsAny(string(x), ".eE") {
			if n, e := x.Int64(); e != nil || n >= 1<<53 || n <= -(1<<53) {
				return x, nil
			}
		}
		f, e := x.Float64()
		if e != nil {
			return nil, &json.UnmarshalTypeError{Value: "number " + x.String(), Type: reflect.TypeFor[float64]()}
		}
		return f, nil
	case []any:
		for i, value := range x {
			x[i], err = payloadNumbers(value)
			if err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for key, value := range x {
			x[key], err = payloadNumbers(value)
			if err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

func EnsureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}
