package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/arhammahajan/router/internal/routercli/routerctl"
)

func runModelsExplain(args []string) int {
	var (
		model     string
		ingress   = "openai-chat"
		bodyPath  string
		userAgent string
		jsonOut   bool
		streamSet bool
		streamVal bool
		headers   = map[string]string{}
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			return topicHelp("models")
		case a == "--json":
			jsonOut = true
		case a == "--stream":
			streamSet = true
			streamVal = true
		case a == "--no-stream":
			streamSet = true
			streamVal = false
		case a == "--ingress" || strings.HasPrefix(a, "--ingress="):
			val, ok := takeFlagValue(args, &i, "--ingress")
			if !ok {
				return failUsage("--ingress requires a value")
			}
			ingress = val
		case a == "--body" || strings.HasPrefix(a, "--body="):
			val, ok := takeFlagValue(args, &i, "--body")
			if !ok {
				return failUsage("--body requires a file path or '-'")
			}
			bodyPath = val
		case a == "--user-agent" || strings.HasPrefix(a, "--user-agent="):
			val, ok := takeFlagValue(args, &i, "--user-agent")
			if !ok {
				return failUsage("--user-agent requires a value")
			}
			userAgent = val
		case a == "--header" || strings.HasPrefix(a, "--header="):
			val, ok := takeFlagValue(args, &i, "--header")
			if !ok {
				return failUsage("--header requires KEY=VALUE")
			}
			k, v, hasEq := strings.Cut(val, "=")
			if !hasEq || strings.TrimSpace(k) == "" {
				return failUsage("--header must be KEY=VALUE")
			}
			headers[strings.TrimSpace(k)] = v
		case strings.HasPrefix(a, "-"):
			return failUsage("unknown models explain flag: %s", a)
		default:
			if model != "" {
				return failUsage("unexpected positional argument: %s", a)
			}
			model = a
		}
	}
	if strings.TrimSpace(model) == "" && bodyPath == "" {
		return failUsage("models explain requires <model> (or --body with a model field)")
	}

	req := routerctl.ExplainRequest{
		Model:     strings.TrimSpace(model),
		Ingress:   strings.TrimSpace(ingress),
		UserAgent: strings.TrimSpace(userAgent),
	}
	if len(headers) > 0 {
		req.Headers = headers
	}
	if streamSet {
		req.Stream = &streamVal
	}
	if bodyPath != "" {
		var (
			raw []byte
			err error
		)
		if bodyPath == "-" {
			raw, err = io.ReadAll(io.LimitReader(os.Stdin, 8<<20))
		} else {
			raw, err = os.ReadFile(bodyPath)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: read body %s: %v\n", progName, bodyPath, err)
			return 1
		}
		trimmed := bytes.TrimSpace(raw)
		if !json.Valid(trimmed) {
			fmt.Fprintf(os.Stderr, "%s: body is not valid JSON\n", progName)
			return 2
		}
		req.Body = json.RawMessage(trimmed)
	}

	opts, _, _ := routerOptions()
	raw, err := routerExplainModel(context.Background(), opts, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", progName, err)
		return 1
	}
	if jsonOut {
		var buf bytes.Buffer
		if err := json.Indent(&buf, raw, "", "  "); err != nil {
			fmt.Println(string(raw))
		} else {
			fmt.Println(buf.String())
		}
		return 0
	}
	printExplain(raw)
	return 0
}

func takeFlagValue(args []string, idx *int, name string) (string, bool) {
	a := args[*idx]
	if strings.HasPrefix(a, name+"=") {
		return a[len(name)+1:], true
	}
	if *idx+1 >= len(args) {
		return "", false
	}
	*idx++
	return args[*idx], true
}

func printExplain(raw json.RawMessage) {
	var doc struct {
		RequestedModel  string `json:"requested_model"`
		Ingress         string `json:"ingress"`
		Resolved        bool   `json:"resolved"`
		ErrorCode       string `json:"error_code"`
		ErrorReason     string `json:"error_reason"`
		CanonicalModel  string `json:"canonical_model"`
		UpstreamModel   string `json:"upstream_model"`
		RouteSource     string `json:"route_source"`
		Provider        string `json:"provider"`
		ProviderDialect string `json:"provider_dialect"`
		UpstreamDialect string `json:"upstream_dialect"`
		Mode            string `json:"mode"`
		Alias           struct {
			Matched bool   `json:"matched"`
			Name    string `json:"name"`
			Target  string `json:"target"`
			Scope   string `json:"scope"`
		} `json:"alias"`
		Routing *struct {
			RulesConfigured   int      `json:"rules_configured"`
			Matched           bool     `json:"matched"`
			Refused           bool     `json:"refused"`
			RuleName          string   `json:"rule_name"`
			Target            string   `json:"target"`
			MatchedConditions []string `json:"matched_conditions"`
			SkippedRules      []struct {
				RuleName            string `json:"rule_name"`
				Reason              string `json:"reason"`
				Target              string `json:"target"`
				TargetContextWindow int64  `json:"target_context_window"`
			} `json:"skipped_rules"`
		} `json:"routing"`
		Fallbacks *struct {
			Strategy                   string                  `json:"strategy"`
			StickySession              bool                    `json:"sticky_session"`
			StickySessionTTL           float64                 `json:"sticky_session_ttl"`
			FallbackOnFirstByteTimeout bool                    `json:"fallback_on_first_byte_timeout"`
			Targets                    []explainFallbackTarget `json:"targets"`
			ContextWindowTargets       []explainFallbackTarget `json:"context_window_targets"`
		} `json:"fallbacks"`
		Capabilities        map[string]any `json:"capabilities"`
		CapabilityOverrides []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
			Kind   string `json:"kind"`
		} `json:"capability_overrides"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		fmt.Println(string(raw))
		return
	}
	fmt.Printf("requested:  %s\n", doc.RequestedModel)
	fmt.Printf("ingress:    %s\n", doc.Ingress)
	if doc.Routing != nil && doc.Routing.RulesConfigured > 0 {
		switch {
		case doc.Routing.Refused:
			fmt.Printf("rule:       %s (refused; conditions: %s)\n",
				doc.Routing.RuleName, strings.Join(doc.Routing.MatchedConditions, ", "))
		case doc.Routing.Matched:
			fmt.Printf("rule:       %s -> %s (conditions: %s)\n",
				doc.Routing.RuleName, doc.Routing.Target, strings.Join(doc.Routing.MatchedConditions, ", "))
		default:
			fmt.Printf("rule:       none (%d configured)\n", doc.Routing.RulesConfigured)
		}
		for _, sk := range doc.Routing.SkippedRules {
			fmt.Printf("skipped:    %s -> %s (%s, context_window=%d)\n",
				sk.RuleName, sk.Target, sk.Reason, sk.TargetContextWindow)
		}
	}
	if doc.Alias.Matched {
		fmt.Printf("alias:      %s -> %s (scope: %s)\n", doc.Alias.Name, doc.Alias.Target, doc.Alias.Scope)
	}
	if !doc.Resolved {
		fmt.Printf("resolved:   false\n")
		if doc.ErrorCode != "" {
			fmt.Printf("error:      %s\n", doc.ErrorCode)
		}
		if doc.ErrorReason != "" {
			fmt.Printf("reason:     %s\n", doc.ErrorReason)
		}
		return
	}
	fmt.Printf("resolved:   true\n")
	fmt.Printf("canonical:  %s\n", doc.CanonicalModel)
	fmt.Printf("upstream:   %s\n", doc.UpstreamModel)
	fmt.Printf("provider:   %s\n", doc.Provider)
	fmt.Printf("dialect:    %s (%s)\n", doc.UpstreamDialect, doc.Mode)
	if doc.RouteSource != "" {
		fmt.Printf("source:     %s\n", doc.RouteSource)
	}
	if doc.Fallbacks != nil {
		flags := []string{"strategy=" + doc.Fallbacks.Strategy}
		if doc.Fallbacks.StickySession {
			if doc.Fallbacks.StickySessionTTL > 0 {
				flags = append(flags, fmt.Sprintf("sticky_session=true (ttl=%gs)", doc.Fallbacks.StickySessionTTL))
			} else {
				flags = append(flags, "sticky_session=true")
			}
		}
		if doc.Fallbacks.FallbackOnFirstByteTimeout {
			flags = append(flags, "fallback_on_first_byte_timeout=true")
		}
		fmt.Printf("fallbacks:  %s\n", strings.Join(flags, ", "))
		for _, t := range doc.Fallbacks.Targets {
			printExplainFallbackTarget("target", t)
		}
		for _, t := range doc.Fallbacks.ContextWindowTargets {
			printExplainFallbackTarget("context_window", t)
		}
	}
	if len(doc.CapabilityOverrides) > 0 {
		fmt.Println("overrides:")
		for _, ov := range doc.CapabilityOverrides {
			fmt.Printf("  %s  (%s)\n", ov.Path, ov.Source)
		}
	}
	if doc.Capabilities != nil {
		lines := summarizeCapabilities(doc.Capabilities)
		if len(lines) > 0 {
			fmt.Println("capabilities:")
			for _, line := range lines {
				fmt.Printf("  %s\n", line)
			}
		}
	}
}

type explainFallbackTarget struct {
	Route           string `json:"route"`
	Resolved        bool   `json:"resolved"`
	ErrorCode       string `json:"error_code"`
	Provider        string `json:"provider"`
	UpstreamModel   string `json:"upstream_model"`
	UpstreamDialect string `json:"upstream_dialect"`
	Mode            string `json:"mode"`
	Healthy         bool   `json:"healthy"`
	QuotaScore      string `json:"quota_score"`
	QuotaSkipped    string `json:"quota_skipped"`
}

func printExplainFallbackTarget(label string, t explainFallbackTarget) {
	if !t.Resolved {
		if t.ErrorCode != "" {
			fmt.Printf("  %s: %s (unresolved: %s)\n", label, t.Route, t.ErrorCode)
		} else {
			fmt.Printf("  %s: %s (unresolved)\n", label, t.Route)
		}
		return
	}
	health := "healthy"
	if !t.Healthy {
		health = "unhealthy"
	}
	details := []string{t.UpstreamDialect, t.Mode, health}
	if t.QuotaScore != "" {
		details = append(details, "score="+t.QuotaScore)
	}
	if t.QuotaSkipped != "" {
		details = append(details, "skipped="+t.QuotaSkipped)
	}
	fmt.Printf("  %s: %s -> %s/%s (%s)\n", label, t.Route, t.Provider, t.UpstreamModel, strings.Join(details, ", "))
}

func summarizeCapabilities(caps map[string]any) []string {
	var out []string
	var walk func(prefix string, node any)
	walk = func(prefix string, node any) {
		m, ok := node.(map[string]any)
		if !ok {
			return
		}
		// Fact leaf: has "value" and "kind"
		if kind, hasKind := m["kind"].(string); hasKind {
			val := m["value"]
			if val == nil || kind == "unknown" {
				return
			}
			src, _ := m["source"].(string)
			valStr := formatCapValue(val)
			if src != "" {
				out = append(out, fmt.Sprintf("%s = %s [%s: %s]", prefix, valStr, kind, src))
			} else {
				out = append(out, fmt.Sprintf("%s = %s [%s]", prefix, valStr, kind))
			}
			return
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			if prefix == "" && (k == "schema_version" || k == "sources" || k == "freshness") {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			walk(next, m[k])
		}
	}
	walk("", caps)
	return out
}

func formatCapValue(v any) string {
	switch x := v.(type) {
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			parts = append(parts, fmt.Sprint(item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}
