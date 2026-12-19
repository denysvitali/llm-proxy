// Package jsonscan walks validated JSON without decoding or copying values.
// A Value borrows the input bytes. Keep them immutable while walking it.
package jsonscan

import (
	"bytes"
	"encoding/json"
	"iter"
	"unicode/utf8"

	"github.com/romshark/jscan/v2"
)

// Value is one complete JSON value. The zero value represents an absent field.
type Value struct {
	raw   []byte
	start int
}

func Parse(data []byte) Value {
	// Keep encoding/json's 10,000-level depth limit. Counts include
	// delimiters in strings, so defer ambiguous inputs to the standard library.
	if !valid(data) {
		return Value{}
	}
	return Value{bytes.TrimSpace(data), space(data, 0)}
}

func valid(data []byte) bool {
	if len(data) > 10000 && bytes.Count(data, []byte("{"))+bytes.Count(data, []byte("[")) > 10000 {
		return json.Valid(data)
	}
	return jscan.Valid(data)
}

// Start is the byte offset in the original input.
func (v Value) Start() int    { return v.start }
func (v Value) Bytes() []byte { return v.raw }
func (v Value) Kind() byte {
	if len(v.raw) == 0 {
		return 0
	}
	return v.raw[0]
}

// Children visits object fields (including duplicates) or array elements
// in wire order. Array elements have an empty key. Scalars have no children.
func (v Value) Children() iter.Seq2[string, Value] {
	return func(yield func(string, Value) bool) {
		obj := v.Kind() == '{'
		if !obj && v.Kind() != '[' {
			return
		}
		data := v.raw
		for i := space(data, 1); i < len(data)-1; {
			var key string
			if obj {
				end := stringEnd(data, i)
				key = decodeKey(data[i:end])
				i = space(data, space(data, end)+1)
			}
			end := valueEnd(data, i)
			if !yield(key, Value{data[i:end], v.start + i}) {
				return
			}
			i = space(data, end)
			if data[i] == ',' {
				i = space(data, i+1)
			}
		}
	}
}

func space(data []byte, i int) int {
	for i < len(data) && data[i] <= ' ' {
		i++
	}
	return i
}

// These skippers only operate on a document already checked by json.Valid.
func stringEnd(body []byte, i int) int {
	for i++; i < len(body); i++ {
		switch body[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(body)
}

func valueEnd(body []byte, i int) int {
	depth := 0
	for i < len(body) {
		switch body[i] {
		case '"':
			i = stringEnd(body, i)
			if depth == 0 {
				return i
			}
			continue
		case '{', '[':
			depth++
		case '}', ']':
			if depth == 0 {
				return i
			}
			depth--
			if depth == 0 {
				return i + 1
			}
		case ',', ' ', '\t', '\r', '\n':
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return i
}

func decodeKey(quoted []byte) string {
	raw := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(raw, '\\') < 0 && utf8.Valid(raw) {
		return string(raw)
	}
	var key string
	_ = json.Unmarshal(quoted, &key)
	return key
}
