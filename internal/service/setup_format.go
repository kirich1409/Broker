package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

var (
	invalidClient = errors.New("не удалось однозначно прочитать конфигурацию клиента, проверьте формат и повторяющиеся ключи")
	existingEntry = errors.New("найдена сторонняя запись или переопределение, проверьте её вручную")
)

func parseCodex(data string, mcp, hook bool) error {
	var root map[string]any
	if toml.Unmarshal([]byte(data), &root) != nil {
		return invalidClient
	}
	if mcp {
		if v, ok := root["mcp_servers"]; ok {
			servers, ok := v.(map[string]any)
			if !ok {
				return invalidClient
			}
			if _, found := servers["resource_broker"]; found {
				return existingEntry
			}
		}
		if profiles, ok := root["profiles"].(map[string]any); ok {
			for _, profile := range profiles {
				if cfg, ok := profile.(map[string]any); ok {
					if _, exists := cfg["mcp_servers"]; exists {
						return existingEntry
					}
				}
			}
		}
	}
	if hook {
		// Also catches inline hooks, comments excluded, escapes decoded.
		b, err := json.Marshal(root)
		if err != nil {
			return invalidClient
		}
		if bytes.Contains(b, []byte("gradle_guard.py")) {
			return existingEntry
		}
	}
	return nil
}

func codexMCP(data, binary string, args []string) (string, error) {
	if err := parseCodex(data, true, false); err != nil {
		return "", err
	}
	section, err := toml.Marshal(map[string]any{"command": binary, "args": args, "tool_timeout_sec": 1800})
	if err != nil {
		return "", invalidClient
	}
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	next := data + "[mcp_servers.resource_broker]\n" + string(section)
	var check map[string]any
	if toml.Unmarshal([]byte(next), &check) != nil {
		return "", invalidClient
	}
	return next, nil
}

// Store only opening offsets and object keys. Decoding keys before checking
// uniqueness catches escaped duplicates. The original comments stay in place.
type setupNode struct {
	offset          int
	object          map[string]*setupNode
	array, nonempty bool
}

type setupDocument struct {
	root   *setupNode
	source string
	guard  bool
}

func parseDocument(data string, allowComments bool) (setupDocument, error) {
	doc := setupDocument{source: data}
	b := []byte(data)
	if allowComments {
		b = jsonc(b)
	}
	if !json.Valid(b) {
		return doc, invalidClient
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var walk func(int) (*setupNode, error)
	walk = func(depth int) (*setupNode, error) {
		if depth > 64 {
			return nil, invalidClient
		}
		t, err := dec.Token()
		if err != nil {
			return nil, invalidClient
		}
		node := &setupNode{offset: int(dec.InputOffset())}
		switch t {
		case json.Delim('{'):
			node.object = make(map[string]*setupNode)
		case json.Delim('['):
			node.array = true
		default:
			if s, ok := t.(string); ok && strings.Contains(s, "gradle_guard.py") {
				doc.guard = true
			}
			return node, nil
		}
		for dec.More() {
			node.nonempty = true
			var key string
			if !node.array {
				k, err := dec.Token()
				if err != nil {
					return nil, invalidClient
				}
				key = k.(string)
				if _, dup := node.object[key]; dup {
					return nil, invalidClient
				}
			}
			child, err := walk(depth + 1)
			if err != nil {
				return nil, err
			}
			if !node.array {
				node.object[key] = child
			}
		}
		_, err = dec.Token()
		return node, err
	}
	var err error
	doc.root, err = walk(0)
	if err != nil || doc.root.object == nil {
		return doc, invalidClient
	}
	return doc, nil
}

// The keys are fixed literals. Insert one property or one PreToolUse element
// before the first existing entry, without reserializing the enclosing object.
func (d setupDocument) insert(keys []string, value any, array bool) (string, error) {
	node := d.root
	for len(keys) > 0 {
		if node.object == nil {
			return "", invalidClient
		}
		child, ok := node.object[keys[0]]
		if !ok {
			break
		}
		node = child
		keys = keys[1:]
	}
	if len(keys) == 0 {
		if !array {
			return "", existingEntry
		}
		if !node.array {
			return "", invalidClient
		}
	} else if array {
		value = []any{value}
	}
	for i := len(keys) - 1; i >= 1; i-- {
		value = map[string]any{keys[i]: value}
	}
	b, err := json.Marshal(value)
	if err != nil {
		return "", invalidClient
	}
	add := string(b)
	if len(keys) > 0 {
		add = `"` + keys[0] + `":` + add
	}
	if node.nonempty {
		add += ","
	}
	return d.source[:node.offset] + add + d.source[node.offset:], nil
}

var openCodeKeys = []string{"mcp", "servers", "resource_broker"}

func openCodeMCP(data string, comments bool, command []string) (string, error) {
	doc, err := parseDocument(data, comments)
	if err != nil {
		return "", err
	}
	if mcp := doc.root.object["mcp"]; mcp != nil && mcp.object["resource_broker"] != nil {
		return "", existingEntry
	}
	return doc.insert(openCodeKeys, map[string]any{"type": "local", "command": command, "codemode": false,
		"timeout": map[string]int{"execution": 1800000}}, false)
}

func codexHook(data, command string) (string, error) {
	doc, err := parseDocument(data, false)
	if err != nil {
		return "", err
	}
	if doc.guard {
		return "", existingEntry
	}
	return doc.insert([]string{"hooks", "PreToolUse"}, map[string]any{
		"matcher": "^Bash$", "hooks": []any{map[string]any{"type": "command", "timeout": 3, "command": command}},
	}, true)
}
