package providertest

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

// MCPCallMetas reads a capture of MCP tools/call requests, one JSON-RPC
// request per line, and returns each request's params._meta in order.
func MCPCallMetas(t testing.TB, path string) []json.RawMessage {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close %s: %v", path, err)
		}
	}()
	var metas []json.RawMessage
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Meta json.RawMessage `json:"_meta"`
			} `json:"params"`
		}
		if err := json.Unmarshal(lines.Bytes(), &req); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if req.Method != "tools/call" {
			t.Fatalf("%s: a %s request, want tools/call", path, req.Method)
		}
		metas = append(metas, req.Params.Meta)
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	return metas
}
