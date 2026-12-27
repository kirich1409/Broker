package providers

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// Keep the public examples executable, including both request and response.
func TestProtocolExamples(t *testing.T) {
	raw, err := os.ReadFile("../../docs/provider-v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err = json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../docs/PROVIDER.md")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(doc), "\n")
	inside := false
	var prev map[string]any
	seen := map[string]bool{}
	for i, line := range lines {
		if strings.HasPrefix(line, "```") {
			inside = line == "```jsonl"
			continue
		}
		if !inside || line == "" {
			continue
		}
		var obj map[string]any
		if err = json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d: %s", i+1, err)
		}
		if err = resolved.Validate(obj); err != nil {
			t.Fatalf("line %d: %s", i+1, err)
		}
		if prev == nil {
			method, ok := obj["method"].(string)
			if !ok {
				t.Fatalf("missing method at line %d", i+1)
			}
			seen[method] = true
			prev = obj
		} else {
			if prev["id"] != obj["id"] || obj["method"] != nil {
				t.Fatalf("mismatched reply at line %d", i+1)
			}
			prev = nil
		}
	}
	if prev != nil || len(seen) != 5 {
		t.Fatal("incomplete protocol example")
	}
	for _, bad := range []string{
		`{"jsonrpc":"2.0","id":9,"result":{"id":"a","instance":"b","type":"camera","state":"free","tags":[],"memory":{"node":"local","stopped":true}}}`,
		`{"jsonrpc":"2.0","id":9,"result":{"id":"a","instance":"b","type":"camera","state":"free","tags":[],"memory":{"node":"local","local-forecast-bytes":-1}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocol":2}}`,
		`{"jsonrpc":"2.0","id":9,"method":"release","params":{"id":"a","instance":"b"}}`,
		`{"jsonrpc":"2.0","id":9,"result":{"resources":[{"id":"a","instance":"b","type":"camera","state":"busy","tags":[]}]}}`,
		`{"jsonrpc":"2.0","id":9,"result":{"resources":[]},"error":{"code":-32000,"message":"no"}}`,
	} {
		var obj any
		if err := json.Unmarshal([]byte(bad), &obj); err != nil {
			t.Fatal(err)
		}
		if resolved.Validate(obj) == nil {
			t.Fatalf("accepted malformed example %s", bad)
		}
	}
}

func TestInvalidMemoryDoesNotBreakV1(t *testing.T) {
	for _, invalid := range []string{`false`, `{"node":"local","local-forecast-bytes":"bad"}`, `{"node":"local","local-footprint-bytes":-1}`} {
		var r Resource
		err := json.Unmarshal([]byte(`{"id":"a","instance":"b","type":"camera","state":"free","tags":[],"memory":`+invalid+`}`), &r)
		if err != nil || !valid(r) || r.Memory == nil || r.Memory.Node != "" {
			t.Fatal("bad observation affected a valid resource", err, r)
		}
	}
}
