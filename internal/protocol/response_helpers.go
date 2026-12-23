// Small wire helpers shared by the response decoders.
package protocol

import (
	"encoding/json"
	"strings"
)

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// responseInt parses a non-negative JSON integer literal. Fractions,
// exponents, quoted strings and overflow all fail: usage accounting and
// block indices must be exact. (encoding/json would otherwise coerce a JSON
// string into a json.Number.)
func responseInt(raw json.RawMessage) (int, *RouterError) {
	bad := &RouterError{Status: 502, Code: CodeUpstreamBad, Msg: "Upstream returned an invalid response"}
	lit := strings.TrimSpace(string(raw))
	if lit == "" {
		return 0, bad
	}
	for i := 0; i < len(lit); i++ {
		if lit[i] < '0' || lit[i] > '9' {
			return 0, bad
		}
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, bad
	}
	i, err := n.Int64()
	if err != nil || i < 0 {
		return 0, bad
	}
	return int(i), nil
}

func responseString(obj map[string]json.RawMessage, key string) (string, *RouterError) {
	raw, ok := obj[key]
	if !ok {
		return "", &RouterError{Status: 502, Code: CodeUpstreamBad, Msg: "Upstream returned an invalid response"}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || s == "" {
		return "", &RouterError{Status: 502, Code: CodeUpstreamBad, Msg: "Upstream returned an invalid response"}
	}
	return s, nil
}

func streamIndex(raw json.RawMessage) (int, *RouterError) {
	bad := &RouterError{Status: 502, Code: CodeUpstreamBad, Msg: "Upstream returned an invalid response"}
	lit := strings.TrimSpace(string(raw))
	if lit == "" {
		return 0, bad
	}
	for i := 0; i < len(lit); i++ {
		if lit[i] < '0' || lit[i] > '9' {
			return 0, bad
		}
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, bad
	}
	i, err := n.Int64()
	if err != nil || i < 0 {
		return 0, bad
	}
	return int(i), nil
}

func mustRaw(m map[string]json.RawMessage) json.RawMessage {
	out, _ := json.Marshal(m)
	return out
}
