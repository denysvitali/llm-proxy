package jsonscan

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestDepthLimit(t *testing.T) {
	for _, depth := range []int{10000, 10001} {
		data := []byte(strings.Repeat("[", depth) + strings.Repeat("]", depth))
		if valid(data) != json.Valid(data) {
			t.Fatalf("wrong validation result at depth %d", depth)
		}
	}
}

func FuzzValue(f *testing.F) {
	for _, seed := range []string{
		` {"a": [null,true,false,-3.4e-12,"a\\"], "a":{},"\u0062":"\""} `,
		`[]`, `false`, `{"x":[],"y":[{}]}`, `{"x":1}{}`, `{"x":1,}`, `[tru]`, `[1e+]`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		doc := Parse(data)
		if (doc.Kind() != 0) != json.Valid(data) {
			t.Fatalf("validation disagrees with encoding/json for %q", data)
		}
		if doc.Kind() == 0 {
			return
		}
		checkChildren(t, data, doc, 0)
	})
}

func checkChildren(t *testing.T, data []byte, v Value, depth int) {
	t.Helper()
	if depth > 10 || (v.Kind() != '{' && v.Kind() != '[') {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(v.Bytes()))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	for key, child := range v.Children() {
		if v.Kind() == '{' {
			want, err := dec.Token()
			if err != nil || want != key {
				t.Fatalf("key=%q, want %v (%v)", key, want, err)
			}
		}
		var want json.RawMessage
		if err := dec.Decode(&want); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(child.Bytes(), want) || child.Start() != v.Start()+int(dec.InputOffset())-len(want) {
			t.Fatalf("child at offset %d = %q, want %q", child.Start(), child.Bytes(), want)
		}
		checkChildren(t, data, child, depth+1)
	}
	if dec.More() {
		t.Fatal("missing child")
	}
}
