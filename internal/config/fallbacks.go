package config

import (
	"fmt"
	"strings"
)

// Fallback strategy values for [[models]].fallback_strategy.
const (
	FallbackStrategyOrdered = "ordered"
	FallbackStrategyQuota   = "quota"

	// DefaultStickySessionTTL is the default in-memory pin lifetime (30 minutes)
	// when [[models]].sticky_session = true and sticky_session_ttl is omitted.
	DefaultStickySessionTTL = 1800.0
)

// HasFallbackConfig reports whether the route participates in multi-target
// fallback execution (either regular fallbacks, context-window fallbacks, or
// explicit quota strategy).
func (m *Model) HasFallbackConfig() bool {
	if m == nil {
		return false
	}
	return len(m.Fallbacks) > 0 || len(m.ContextWindowFallbacks) > 0 || m.FallbackStrategy == FallbackStrategyQuota
}

// EffectiveFallbackStrategy returns the canonical strategy ("ordered" when unset).
func (m *Model) EffectiveFallbackStrategy() string {
	if m != nil && m.FallbackStrategy == FallbackStrategyQuota {
		return FallbackStrategyQuota
	}
	return FallbackStrategyOrdered
}

// EffectiveStickySessionTTL returns the configured TTL in seconds, or
// DefaultStickySessionTTL when StickySession is enabled without an explicit TTL.
func (m *Model) EffectiveStickySessionTTL() float64 {
	if m == nil || !m.StickySession {
		return 0
	}
	if m.StickySessionTTL > 0 {
		return m.StickySessionTTL
	}
	return DefaultStickySessionTTL
}

// parseModelFallbacks parses per-route fallback fields on a [[models]] table.
// Cross-route checks (self-reference via aliases, disabled targets, cycles, and
// statically knowable unknown names) run in validateModelFallbacks after all
// models, providers, and discovery sources are built.
func parseModelFallbacks(where string, tab map[string]any, model *Model) error {
	if v, ok := tab["fallbacks"]; ok {
		list, err := parseTargetRouteList(where+".fallbacks", v)
		if err != nil {
			return err
		}
		model.Fallbacks = list
	}
	if v, ok := tab["context_window_fallbacks"]; ok {
		list, err := parseTargetRouteList(where+".context_window_fallbacks", v)
		if err != nil {
			return err
		}
		model.ContextWindowFallbacks = list
	}
	if v, ok := tab["fallback_strategy"]; ok {
		s, ok := asString(v)
		if !ok {
			return fmt.Errorf("%s.fallback_strategy: must be a string", where)
		}
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case FallbackStrategyOrdered:
			// Canonicalize default to "" so omitted == "ordered" in snapshots.
			model.FallbackStrategy = ""
		case FallbackStrategyQuota:
			model.FallbackStrategy = FallbackStrategyQuota
		default:
			return fmt.Errorf("%s.fallback_strategy: must be %q or %q", where, FallbackStrategyOrdered, FallbackStrategyQuota)
		}
	}
	if v, ok := tab["sticky_session"]; ok {
		b, ok := asBool(v)
		if !ok {
			return fmt.Errorf("%s.sticky_session: must be boolean", where)
		}
		model.StickySession = b
	}
	if v, ok := tab["sticky_session_ttl"]; ok {
		if !model.StickySession {
			return fmt.Errorf("%s.sticky_session_ttl: requires sticky_session = true", where)
		}
		n, err := finitePositive(v, where, "sticky_session_ttl")
		if err != nil {
			return err
		}
		model.StickySessionTTL = n
	}
	if v, ok := tab["fallback_on_first_byte_timeout"]; ok {
		b, ok := asBool(v)
		if !ok {
			return fmt.Errorf("%s.fallback_on_first_byte_timeout: must be boolean", where)
		}
		model.FallbackOnFirstByteTimeout = b
	}
	return nil
}

func parseTargetRouteList(where string, raw any) ([]string, error) {
	arr, ok := asArray(raw)
	if !ok {
		return nil, fmt.Errorf("%s: must be an array of non-empty route name strings", where)
	}
	seen := make(map[string]bool, len(arr))
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := asString(item)
		if !ok {
			return nil, fmt.Errorf("%s: must be an array of non-empty route name strings", where)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Errorf("%s: route names must be non-empty", where)
		}
		if seen[s] {
			return nil, fmt.Errorf("%s: duplicate fallback target %q", where, s)
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, nil
}

// validateModelFallbacks enforces startup invariants across all configured
// [[models]] fallback declarations:
//   - No self-reference (neither canonical name nor any alias of the route).
//   - No reference to a disabled explicit [[models]] entry (enabled = false).
//   - No reference to a router-level [aliases] name (fallbacks resolve via
//     Snapshot.Resolve, not [aliases]).
//   - No unknown target names when the resolvable route set is statically
//     knowable (no catalog/cliproxyapi/bifrost/llama discovery sources, and
//     not a valid dynamic "provider/model-id" route when allow_dynamic_routes
//     is enabled).
//   - No cycles in the static fallback graph (across both fallbacks and
//     context_window_fallbacks).
func validateModelFallbacks(cfg *Config) error {
	hasDiscovery := cfg.Catalog != nil || cfg.CLIProxyAPI != nil || cfg.Bifrost != nil || cfg.Llama != nil

	// Collect all [aliases] names across all scopes so we can reject alias
	// targets clearly when statically configured.
	aliasNames := map[string]bool{}
	if cfg.Aliases != nil {
		for _, scopeMap := range cfg.Aliases.Scopes {
			for n := range scopeMap {
				aliasNames[n] = true
			}
		}
	}

	// Build adjacency map over explicit canonical model names for cycle check.
	edges := make(map[string][]string, len(cfg.Models))
	for i := range cfg.Models {
		m := &cfg.Models[i]
		where := fmt.Sprintf("models[%d]", i)
		checkList := func(field string, list []string) error {
			for _, target := range list {
				if target == m.Name {
					return fmt.Errorf("%s.%s: route %q cannot fall back to itself", where, field, m.Name)
				}
				if aliasNames[target] {
					return fmt.Errorf("%s.%s: fallback target %q names a [aliases] entry; fallbacks must reference routes directly", where, field, target)
				}
				if resolved, ok := cfg.modelIndex[target]; ok {
					if resolved == m {
						return fmt.Errorf("%s.%s: route %q cannot fall back to its own alias %q", where, field, m.Name, target)
					}
					if resolved.Disabled {
						return fmt.Errorf("%s.%s: fallback target %q refers to disabled route %q", where, field, target, resolved.Name)
					}
					edges[m.Name] = append(edges[m.Name], resolved.Name)
					continue
				}
				// Dynamic "provider/model-id" route when allow_dynamic_routes is enabled.
				if cfg.Server.AllowDynamicRoutes {
					if prov, id, ok := strings.Cut(target, "/"); ok && strings.TrimSpace(id) != "" {
						if _, exists := cfg.Providers[prov]; exists {
							continue
						}
					}
				}
				if !hasDiscovery {
					return fmt.Errorf("%s.%s: unknown fallback target %q", where, field, target)
				}
			}
			return nil
		}
		if err := checkList("fallbacks", m.Fallbacks); err != nil {
			return err
		}
		if err := checkList("context_window_fallbacks", m.ContextWindowFallbacks); err != nil {
			return err
		}
	}

	// 3-color DFS cycle detection over the static fallback graph.
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(cfg.Models))
	var path []string
	var dfs func(node string) error
	dfs = func(node string) error {
		color[node] = visiting
		path = append(path, node)
		for _, next := range edges[node] {
			switch color[next] {
			case visiting:
				// Build human-readable cycle description.
				start := 0
				for idx, p := range path {
					if p == next {
						start = idx
						break
					}
				}
				cycle := append(append([]string(nil), path[start:]...), next)
				return fmt.Errorf("models: fallback cycle detected: %s", strings.Join(cycle, " -> "))
			case unvisited:
				if err := dfs(next); err != nil {
					return err
				}
			}
		}
		path = path[:len(path)-1]
		color[node] = visited
		return nil
	}
	for i := range cfg.Models {
		name := cfg.Models[i].Name
		if color[name] == unvisited && len(edges[name]) > 0 {
			if err := dfs(name); err != nil {
				return err
			}
		}
	}
	return nil
}
