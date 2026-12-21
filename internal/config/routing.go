// Routing rules: ordered request-property rules under [routing] and
// [[routing.rules]] that select a target route name before normal
// Snapshot.Resolve runs.
//
//	[routing]
//	context_window_check = "skip"   # "off" (default) | "skip" | "refuse"
//	allowed_headers = ["x-routing-tier"]
//
//	[[routing.rules]]
//	name = "long-context"
//	models = ["claude-sonnet-4-5", "claude-*"]
//	target = "opencode-go/gemini-2.5-pro"
//	context_window_check = "skip"
//
//	[routing.rules.match]
//	min_estimated_tokens = 100000
//	has_tools = true
//
// Rules run before route resolution and output only a target route name plus
// an explanation; the target then resolves through Snapshot.Resolve at
// request time. Rules are always scoped to explicit model patterns (bare
// wildcards like "*" are rejected) so they can never silently hijack
// unrelated model names.
package config

import (
	"fmt"
	"sort"
	"strings"
)

// Context-window pre-call check actions for routing rules.
const (
	ContextWindowCheckOff    = "off"
	ContextWindowCheckSkip   = "skip"
	ContextWindowCheckRefuse = "refuse"
)

// Routing holds the validated [routing] section.
type Routing struct {
	// ContextWindowCheck is the default pre-call check action inherited by
	// rules that omit context_window_check ("off", "skip", or "refuse").
	ContextWindowCheck string
	// AllowedHeaders is the canonicalized (lowercase, deduplicated, sorted)
	// list of request header names rules are permitted to inspect.
	AllowedHeaders []string
	// Rules is the ordered list of [[routing.rules]] entries; first match wins.
	Rules []RoutingRule
}

// RoutingRule is one ordered [[routing.rules]] entry.
type RoutingRule struct {
	// Name is the unique rule identifier reported in X-Model-Router-Route,
	// telemetry matched_rule, and /diagnostics/explain.
	Name string
	// Models is the required non-empty list of requested model patterns
	// (exact names or * / ? globs containing at least one literal character).
	Models []string
	// Target is the public route name resolved via Snapshot.Resolve on match.
	Target string
	// Disabled mirrors TOML enabled = false; disabled rules are skipped at
	// evaluation time while still validated at startup.
	Disabled bool
	// ContextWindowCheck optionally overrides [routing].context_window_check
	// for this rule ("" means inherit).
	ContextWindowCheck string
	// Match holds the AND-conjunction of request property conditions.
	Match RoutingMatch
}

// RoutingMatch holds the optional conditions inside [routing.rules.match].
// All populated conditions must hold for the rule to match.
type RoutingMatch struct {
	Ingress            []string
	Client             []string
	MinEstimatedTokens *int64
	MaxEstimatedTokens *int64
	MinBodyBytes       *int64
	MaxBodyBytes       *int64
	HasTools           *bool
	HasImages          *bool
	HasThinking        *bool
	Stream             *bool
	ClaudeCodeSubagent *bool
	SystemContains     string
	HeaderPresent      []string
	Header             map[string]string
}

// HasEnabledRules reports whether at least one enabled rule is configured.
func (r *Routing) HasEnabledRules() bool {
	if r == nil {
		return false
	}
	for i := range r.Rules {
		if !r.Rules[i].Disabled {
			return true
		}
	}
	return false
}

// EffectiveContextWindowCheck returns the rule's context-window check mode,
// inheriting [routing].context_window_check when unset on the rule.
func (r *Routing) EffectiveContextWindowCheck(rule *RoutingRule) string {
	if rule != nil && rule.ContextWindowCheck != "" {
		return rule.ContextWindowCheck
	}
	if r != nil && r.ContextWindowCheck != "" {
		return r.ContextWindowCheck
	}
	return ContextWindowCheckOff
}

// Clone deep-copies the routing configuration. A nil receiver returns nil.
func (r *Routing) Clone() *Routing {
	if r == nil {
		return nil
	}
	out := &Routing{
		ContextWindowCheck: r.ContextWindowCheck,
	}
	if r.AllowedHeaders != nil {
		out.AllowedHeaders = append([]string(nil), r.AllowedHeaders...)
	}
	if r.Rules != nil {
		out.Rules = make([]RoutingRule, len(r.Rules))
		for i, rule := range r.Rules {
			out.Rules[i] = rule.clone()
		}
	}
	return out
}

func (r RoutingRule) clone() RoutingRule {
	out := r
	if r.Models != nil {
		out.Models = append([]string(nil), r.Models...)
	}
	out.Match = r.Match.clone()
	return out
}

func (m RoutingMatch) clone() RoutingMatch {
	out := m
	if m.Ingress != nil {
		out.Ingress = append([]string(nil), m.Ingress...)
	}
	if m.Client != nil {
		out.Client = append([]string(nil), m.Client...)
	}
	if m.MinEstimatedTokens != nil {
		v := *m.MinEstimatedTokens
		out.MinEstimatedTokens = &v
	}
	if m.MaxEstimatedTokens != nil {
		v := *m.MaxEstimatedTokens
		out.MaxEstimatedTokens = &v
	}
	if m.MinBodyBytes != nil {
		v := *m.MinBodyBytes
		out.MinBodyBytes = &v
	}
	if m.MaxBodyBytes != nil {
		v := *m.MaxBodyBytes
		out.MaxBodyBytes = &v
	}
	if m.HasTools != nil {
		v := *m.HasTools
		out.HasTools = &v
	}
	if m.HasImages != nil {
		v := *m.HasImages
		out.HasImages = &v
	}
	if m.HasThinking != nil {
		v := *m.HasThinking
		out.HasThinking = &v
	}
	if m.Stream != nil {
		v := *m.Stream
		out.Stream = &v
	}
	if m.ClaudeCodeSubagent != nil {
		v := *m.ClaudeCodeSubagent
		out.ClaudeCodeSubagent = &v
	}
	if m.HeaderPresent != nil {
		out.HeaderPresent = append([]string(nil), m.HeaderPresent...)
	}
	if m.Header != nil {
		out.Header = make(map[string]string, len(m.Header))
		for k, v := range m.Header {
			out.Header[k] = v
		}
	}
	return out
}

// forbiddenRoutingHeaders lists sensitive credential/cookie headers that
// routing rules are never permitted to inspect.
var forbiddenRoutingHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"x-api-key":           true,
	"api-key":             true,
	"x-goog-api-key":      true,
	"cookie":              true,
	"set-cookie":          true,
}

var routingTopKeys = map[string]bool{
	"context_window_check": true,
	"allowed_headers":      true,
	"rules":                true,
}

var routingRuleKeys = map[string]bool{
	"name":                 true,
	"models":               true,
	"target":               true,
	"enabled":              true,
	"context_window_check": true,
	"match":                true,
}

var routingMatchKeys = map[string]bool{
	"ingress":              true,
	"client":               true,
	"min_estimated_tokens": true,
	"max_estimated_tokens": true,
	"min_body_bytes":       true,
	"max_body_bytes":       true,
	"has_tools":            true,
	"has_images":           true,
	"has_thinking":         true,
	"stream":               true,
	"claude_code_subagent": true,
	"system_contains":      true,
	"header_present":       true,
	"header":               true,
}

func validContextWindowCheck(s string) bool {
	return s == ContextWindowCheckOff || s == ContextWindowCheckSkip || s == ContextWindowCheckRefuse
}

func validRuleName(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlphaNum {
				return false
			}
			continue
		}
		if !isAlphaNum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func validRoutingHeaderName(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func hasNonWildcardLiteral(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '*' && pattern[i] != '?' {
			return true
		}
	}
	return false
}

func validRoutingDialect(d string) bool {
	switch d {
	case DialectOpenAIChat, DialectOpenAIResponses, DialectAnthropic, DialectGemini:
		return true
	}
	return false
}

// parseRouting validates the optional [routing] section after providers,
// explicit [[models]], discovery sources, and [aliases] have been parsed.
func parseRouting(doc map[string]any, cfg *Config) (*Routing, error) {
	raw, ok := doc["routing"]
	if !ok {
		return nil, nil
	}
	tab, ok := asTable(raw)
	if !ok {
		return nil, fmt.Errorf("routing: must be a table")
	}
	if err := rejectUnknown(tab, routingTopKeys, "routing",
		" (supported: context_window_check, allowed_headers, rules)"); err != nil {
		return nil, err
	}
	out := &Routing{
		ContextWindowCheck: ContextWindowCheckOff,
	}
	if v, present := tab["context_window_check"]; present {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("routing.context_window_check: must be a string (off, skip, or refuse)")
		}
		s = strings.TrimSpace(s)
		if !validContextWindowCheck(s) {
			return nil, fmt.Errorf("routing.context_window_check: must be 'off', 'skip', or 'refuse'")
		}
		out.ContextWindowCheck = s
	}
	allowedHdrSet := map[string]bool{}
	if v, present := tab["allowed_headers"]; present {
		arr, ok := asArray(v)
		if !ok {
			return nil, fmt.Errorf("routing.allowed_headers: must be an array of header names")
		}
		for i, item := range arr {
			s, ok := asString(item)
			if !ok || strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) {
				return nil, fmt.Errorf("routing.allowed_headers[%d]: must be a non-empty header name without whitespace padding", i)
			}
			lower := strings.ToLower(s)
			if !validRoutingHeaderName(lower) {
				return nil, fmt.Errorf("routing.allowed_headers[%d]: invalid header name %q", i, s)
			}
			if forbiddenRoutingHeaders[lower] {
				return nil, fmt.Errorf("routing.allowed_headers[%d]: header %q is sensitive and cannot be matched by routing rules", i, lower)
			}
			if !allowedHdrSet[lower] {
				allowedHdrSet[lower] = true
				out.AllowedHeaders = append(out.AllowedHeaders, lower)
			}
		}
		sort.Strings(out.AllowedHeaders)
	}
	if v, present := tab["rules"]; present {
		arr, ok := asArray(v)
		if !ok {
			return nil, fmt.Errorf("routing.rules: must be an array of tables")
		}
		seenNames := map[string]bool{}
		// Collect all [aliases] names so we can reject rule targets that point
		// at an alias rather than a route resolvable via Snapshot.Resolve.
		aliasNames := map[string]bool{}
		if cfg.Aliases != nil {
			for _, m := range cfg.Aliases.Scopes {
				for name := range m {
					aliasNames[name] = true
				}
			}
		}
		hasDiscovery := cfg.Catalog != nil || cfg.Llama != nil || cfg.CLIProxyAPI != nil || cfg.Bifrost != nil
		for i, item := range arr {
			rtab, ok := asTable(item)
			if !ok {
				return nil, fmt.Errorf("routing.rules[%d]: must be a table", i)
			}
			rule, err := parseRoutingRule(i, rtab, allowedHdrSet, seenNames, aliasNames, hasDiscovery, cfg)
			if err != nil {
				return nil, err
			}
			seenNames[rule.Name] = true
			out.Rules = append(out.Rules, rule)
		}
	}
	if len(out.Rules) == 0 && len(out.AllowedHeaders) == 0 && out.ContextWindowCheck == ContextWindowCheckOff {
		return nil, nil
	}
	return out, nil
}

func parseRoutingRule(
	i int,
	tab map[string]any,
	allowedHdrSet map[string]bool,
	seenNames map[string]bool,
	aliasNames map[string]bool,
	hasDiscovery bool,
	cfg *Config,
) (RoutingRule, error) {
	where := fmt.Sprintf("routing.rules[%d]", i)
	if err := rejectUnknown(tab, routingRuleKeys, where,
		" (supported: name, models, target, enabled, context_window_check, match)"); err != nil {
		return RoutingRule{}, err
	}
	// name
	rawName, ok := tab["name"]
	if !ok {
		return RoutingRule{}, fmt.Errorf("%s: missing required 'name'", where)
	}
	name, ok := asString(rawName)
	if !ok || strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
		return RoutingRule{}, fmt.Errorf("%s.name: must be a non-empty string without whitespace padding", where)
	}
	if !validRuleName(name) {
		return RoutingRule{}, fmt.Errorf("%s.name: %q must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$", where, name)
	}
	if seenNames[name] {
		return RoutingRule{}, fmt.Errorf("%s.name: duplicate rule name %q", where, name)
	}
	// models
	rawModels, ok := tab["models"]
	if !ok {
		return RoutingRule{}, fmt.Errorf("%s (%q): missing required 'models' scope list", where, name)
	}
	mArr, ok := asArray(rawModels)
	if !ok || len(mArr) == 0 {
		return RoutingRule{}, fmt.Errorf("%s (%q).models: must be a non-empty array of model names or globs", where, name)
	}
	models := make([]string, 0, len(mArr))
	seenModels := map[string]bool{}
	for j, item := range mArr {
		s, ok := asString(item)
		if !ok || strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) {
			return RoutingRule{}, fmt.Errorf("%s (%q).models[%d]: must be a non-empty string without whitespace padding", where, name, j)
		}
		if !hasNonWildcardLiteral(s) {
			return RoutingRule{}, fmt.Errorf("%s (%q).models[%d]: pattern %q must include at least one non-wildcard character so rules cannot silently hijack unrelated models", where, name, j, s)
		}
		if !seenModels[s] {
			seenModels[s] = true
			models = append(models, s)
		}
	}
	// target
	rawTarget, ok := tab["target"]
	if !ok {
		return RoutingRule{}, fmt.Errorf("%s (%q): missing required 'target' route name", where, name)
	}
	target, ok := asString(rawTarget)
	if !ok || strings.TrimSpace(target) == "" || target != strings.TrimSpace(target) {
		return RoutingRule{}, fmt.Errorf("%s (%q).target: must be a non-empty string without whitespace padding", where, name)
	}
	// Static target validation: targets resolve through Snapshot.Resolve at
	// request time, so validate everything statically provable at startup.
	if err := validateRoutingTarget(where, name, target, aliasNames, hasDiscovery, cfg); err != nil {
		return RoutingRule{}, err
	}
	rule := RoutingRule{
		Name:   name,
		Models: models,
		Target: target,
	}
	// enabled
	if v, present := tab["enabled"]; present {
		b, ok := asBool(v)
		if !ok {
			return RoutingRule{}, fmt.Errorf("%s (%q).enabled: must be boolean", where, name)
		}
		rule.Disabled = !b
	}
	// context_window_check
	if v, present := tab["context_window_check"]; present {
		s, ok := asString(v)
		if !ok {
			return RoutingRule{}, fmt.Errorf("%s (%q).context_window_check: must be a string (off, skip, or refuse)", where, name)
		}
		s = strings.TrimSpace(s)
		if !validContextWindowCheck(s) {
			return RoutingRule{}, fmt.Errorf("%s (%q).context_window_check: must be 'off', 'skip', or 'refuse'", where, name)
		}
		rule.ContextWindowCheck = s
	}
	// match
	if v, present := tab["match"]; present {
		mtab, ok := asTable(v)
		if !ok {
			return RoutingRule{}, fmt.Errorf("%s (%q).match: must be a table", where, name)
		}
		match, err := parseRoutingMatch(fmt.Sprintf("%s (%q).match", where, name), mtab, allowedHdrSet)
		if err != nil {
			return RoutingRule{}, err
		}
		rule.Match = match
	}
	return rule, nil
}

func validateRoutingTarget(where, ruleName, target string, aliasNames map[string]bool, hasDiscovery bool, cfg *Config) error {
	// Always reject disabled explicit [[models]] targets — they can never resolve.
	if m, ok := cfg.modelIndex[target]; ok {
		if m.Disabled {
			return fmt.Errorf("%s (%q).target: %q references a disabled [[models]] route", where, ruleName, target)
		}
		return nil
	}
	// Targets resolve through Snapshot.Resolve, not [aliases]. Reject pointing
	// at a static [aliases] name so configs never silently 404 at runtime.
	if aliasNames[target] {
		return fmt.Errorf("%s (%q).target: %q is an [aliases] name; routing rule targets resolve through Snapshot.Resolve and must name a model route directly", where, ruleName, target)
	}
	// If discovery sources are configured, discovered routes appear at runtime.
	if hasDiscovery {
		return nil
	}
	// Without discovery, only explicit [[models]] or dynamic provider/model
	// (when allow_dynamic_routes = true) can ever resolve.
	if cfg.Server.AllowDynamicRoutes {
		if prov, id, ok := strings.Cut(target, "/"); ok && strings.TrimSpace(id) != "" {
			if _, exists := cfg.Providers[prov]; exists {
				return nil
			}
		}
		return fmt.Errorf("%s (%q).target: %q does not match any enabled [[models]] route or configured provider/model dynamic route", where, ruleName, target)
	}
	return fmt.Errorf("%s (%q).target: %q does not match any enabled [[models]] route (dynamic routes and discovery are disabled)", where, ruleName, target)
}

func parseRoutingMatch(where string, tab map[string]any, allowedHdrSet map[string]bool) (RoutingMatch, error) {
	if err := rejectUnknown(tab, routingMatchKeys, where,
		" (supported: ingress, client, min_estimated_tokens, max_estimated_tokens, "+
			"min_body_bytes, max_body_bytes, has_tools, has_images, has_thinking, "+
			"stream, claude_code_subagent, system_contains, header_present, header)"); err != nil {
		return RoutingMatch{}, err
	}
	var m RoutingMatch
	if v, ok := tab["ingress"]; ok {
		list, err := parseStringOrArray(v, where+".ingress")
		if err != nil {
			return RoutingMatch{}, err
		}
		seen := map[string]bool{}
		for _, d := range list {
			if !validRoutingDialect(d) {
				return RoutingMatch{}, fmt.Errorf("%s.ingress: unknown dialect %q (supported: openai-chat, openai-responses, anthropic, gemini)", where, d)
			}
			if !seen[d] {
				seen[d] = true
				m.Ingress = append(m.Ingress, d)
			}
		}
	}
	if v, ok := tab["client"]; ok {
		list, err := parseStringOrArray(v, where+".client")
		if err != nil {
			return RoutingMatch{}, err
		}
		seen := map[string]bool{}
		for _, c := range list {
			lower := strings.ToLower(c)
			if !seen[lower] {
				seen[lower] = true
				m.Client = append(m.Client, lower)
			}
		}
	}
	for _, f := range []struct {
		key string
		dst **int64
	}{
		{"min_estimated_tokens", &m.MinEstimatedTokens},
		{"max_estimated_tokens", &m.MaxEstimatedTokens},
		{"min_body_bytes", &m.MinBodyBytes},
		{"max_body_bytes", &m.MaxBodyBytes},
	} {
		if v, ok := tab[f.key]; ok {
			n, err := positiveInt(v, where, f.key)
			if err != nil {
				return RoutingMatch{}, err
			}
			*f.dst = &n
		}
	}
	if m.MinEstimatedTokens != nil && m.MaxEstimatedTokens != nil && *m.MinEstimatedTokens > *m.MaxEstimatedTokens {
		return RoutingMatch{}, fmt.Errorf("%s: min_estimated_tokens must not exceed max_estimated_tokens", where)
	}
	if m.MinBodyBytes != nil && m.MaxBodyBytes != nil && *m.MinBodyBytes > *m.MaxBodyBytes {
		return RoutingMatch{}, fmt.Errorf("%s: min_body_bytes must not exceed max_body_bytes", where)
	}
	for _, f := range []struct {
		key string
		dst **bool
	}{
		{"has_tools", &m.HasTools},
		{"has_images", &m.HasImages},
		{"has_thinking", &m.HasThinking},
		{"stream", &m.Stream},
		{"claude_code_subagent", &m.ClaudeCodeSubagent},
	} {
		if v, ok := tab[f.key]; ok {
			b, ok := asBool(v)
			if !ok {
				return RoutingMatch{}, fmt.Errorf("%s.%s: must be boolean", where, f.key)
			}
			*f.dst = &b
		}
	}
	if v, ok := tab["system_contains"]; ok {
		s, ok := asString(v)
		if !ok || s == "" {
			return RoutingMatch{}, fmt.Errorf("%s.system_contains: must be a non-empty string", where)
		}
		m.SystemContains = s
	}
	if v, ok := tab["header_present"]; ok {
		list, err := parseStringOrArray(v, where+".header_present")
		if err != nil {
			return RoutingMatch{}, err
		}
		seen := map[string]bool{}
		for _, h := range list {
			lower := strings.ToLower(h)
			if !allowedHdrSet[lower] {
				return RoutingMatch{}, fmt.Errorf("%s.header_present: header %q is not listed in routing.allowed_headers", where, lower)
			}
			if !seen[lower] {
				seen[lower] = true
				m.HeaderPresent = append(m.HeaderPresent, lower)
			}
		}
		sort.Strings(m.HeaderPresent)
	}
	if v, ok := tab["header"]; ok {
		htab, ok := asTable(v)
		if !ok || len(htab) == 0 {
			return RoutingMatch{}, fmt.Errorf("%s.header: must be a non-empty table of header_name = \"exact_value\"", where)
		}
		keys := make([]string, 0, len(htab))
		for k := range htab {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		m.Header = make(map[string]string, len(htab))
		for _, k := range keys {
			lower := strings.ToLower(strings.TrimSpace(k))
			if lower == "" || k != strings.TrimSpace(k) || !validRoutingHeaderName(lower) {
				return RoutingMatch{}, fmt.Errorf("%s.header: invalid header name %q", where, k)
			}
			if !allowedHdrSet[lower] {
				return RoutingMatch{}, fmt.Errorf("%s.header: header %q is not listed in routing.allowed_headers", where, lower)
			}
			if _, dup := m.Header[lower]; dup {
				return RoutingMatch{}, fmt.Errorf("%s.header: duplicate case-insensitive header %q", where, lower)
			}
			val, ok := asString(htab[k])
			if !ok {
				return RoutingMatch{}, fmt.Errorf("%s.header.%s: expected value must be a string", where, k)
			}
			m.Header[lower] = val
		}
	}
	return m, nil
}

func parseStringOrArray(v any, where string) ([]string, error) {
	if s, ok := asString(v); ok {
		if strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) {
			return nil, fmt.Errorf("%s: must be a non-empty string without whitespace padding", where)
		}
		return []string{s}, nil
	}
	arr, ok := asArray(v)
	if !ok || len(arr) == 0 {
		return nil, fmt.Errorf("%s: must be a non-empty string or non-empty array of strings", where)
	}
	out := make([]string, 0, len(arr))
	for i, item := range arr {
		s, ok := asString(item)
		if !ok || strings.TrimSpace(s) == "" || s != strings.TrimSpace(s) {
			return nil, fmt.Errorf("%s[%d]: must be a non-empty string without whitespace padding", where, i)
		}
		out = append(out, s)
	}
	return out, nil
}
