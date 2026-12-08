package triage

import (
	"encoding/json"
	"testing"
)

func TestJSONStringAt(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		path []string
		want string
	}{
		{name: "empty raw", raw: "", path: []string{"a"}, want: ""},
		{name: "empty raw empty path", raw: "", want: ""},
		{name: "invalid json", raw: `{"a":`, path: []string{"a"}, want: ""},
		{name: "empty path string", raw: `"x"`, want: "x"},
		{name: "empty path non-string", raw: `7`, want: ""},
		{name: "top-level key", raw: `{"a":"x"}`, path: []string{"a"}, want: "x"},
		{name: "nested key", raw: `{"a":{"b":"x"}}`, path: []string{"a", "b"}, want: "x"},
		{name: "missing key", raw: `{"a":{"c":"x"}}`, path: []string{"a", "b"}, want: ""},
		{name: "null intermediate", raw: `{"a":null}`, path: []string{"a", "b"}, want: ""},
		{name: "null leaf", raw: `{"a":null}`, path: []string{"a"}, want: ""},
		{name: "non-string leaf", raw: `{"a":42}`, path: []string{"a"}, want: ""},
		{name: "object leaf", raw: `{"a":{"b":"x"}}`, path: []string{"a"}, want: ""},
		{name: "non-object root", raw: `["a"]`, path: []string{"a"}, want: ""},
		{name: "non-object intermediate", raw: `{"a":"s"}`, path: []string{"a", "b"}, want: ""},
		{name: "duplicate keys last wins", raw: `{"a":"x","a":"y"}`, path: []string{"a"}, want: "y"},
		{name: "escaped string", raw: `{"a":"x\"y"}`, path: []string{"a"}, want: `x"y`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := jsonStringAt(json.RawMessage(tc.raw), tc.path...); got != tc.want {
				t.Fatalf("jsonStringAt(%s, %q) = %q, want %q", tc.raw, tc.path, got, tc.want)
			}
		})
	}
}
