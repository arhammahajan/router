// Model aliases: static, config-defined public names that point at other
// public route names.
//
// [aliases] is a router-level feature, independent of any provider: an
// alias never names a provider, upstream ID or dialect. It names another
// public route (explicit [[models]], llama, catalog or dynamic), and the
// request then resolves that target exactly as if the client had sent it,
// inheriting its provider, destination dialect, passthrough behavior and
// capability facts.
//
//	[aliases.global]             # every ingress
//	sonnet = "opencode-go/claude-sonnet-4-5"
//
//	[aliases.anthropic]          # Anthropic Messages ingress only
//	"claude-haiku-4-5" = "opencode-go/glm-4.6"
//
// Scopes are "global" plus one per ingress dialect (openai-chat,
// openai-responses, anthropic, gemini). An ingress-scoped alias overrides a
// global alias of the same name. Resolution is one hop: a target is never
// itself looked up as an alias, and startup rejects any target that is
// also an alias name so configs cannot rely on chaining. Alias names may
// not collide with explicit [[models]] names or aliases (both are static;
// the collision is always detectable). Targets are not required to exist
// at startup because discovered routes appear at runtime.
package config

import (
	"fmt"
	"sort"
	"strings"
)

// AliasScopeGlobal is the [aliases] scope applied on every ingress.
const AliasScopeGlobal = "global"

// aliasScopes lists the accepted [aliases.<scope>] tables in a fixed order.
var aliasScopes = []string{
	AliasScopeGlobal,
	DialectOpenAIChat,
	DialectOpenAIResponses,
	DialectAnthropic,
	DialectGemini,
}

// Aliases is the validated [aliases] section. Scopes maps a scope name
// ("global" or an ingress dialect) to alias name -> target public name.
// Absent or empty scopes have no entry.
type Aliases struct {
	Scopes map[string]map[string]string
}

// Lookup returns the target for name on the given ingress dialect: the
// ingress-scoped alias first, then the global one. scope reports which
// table matched. A nil receiver never matches.
func (a *Aliases) Lookup(ingress, name string) (target, scope string, ok bool) {
	if a == nil {
		return "", "", false
	}
	if ingress != AliasScopeGlobal {
		if t, hit := a.Scopes[ingress][name]; hit {
			return t, ingress, true
		}
	}
	if t, hit := a.Scopes[AliasScopeGlobal][name]; hit {
		return t, AliasScopeGlobal, true
	}
	return "", "", false
}

// Len reports the total number of alias entries across all scopes.
func (a *Aliases) Len() int {
	if a == nil {
		return 0
	}
	n := 0
	for _, m := range a.Scopes {
		n += len(m)
	}
	return n
}

// Clone deep-copies the alias table. A nil receiver returns nil.
func (a *Aliases) Clone() *Aliases {
	if a == nil {
		return nil
	}
	out := &Aliases{Scopes: make(map[string]map[string]string, len(a.Scopes))}
	for scope, m := range a.Scopes {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		out.Scopes[scope] = cp
	}
	return out
}

// ScopeNames returns the configured non-empty scopes in canonical order.
func (a *Aliases) ScopeNames() []string {
	if a == nil {
		return nil
	}
	out := make([]string, 0, len(a.Scopes))
	for _, s := range aliasScopes {
		if len(a.Scopes[s]) > 0 {
			out = append(out, s)
		}
	}
	return out
}

// parseAliases validates the optional [aliases] section. modelIndex is the
// explicit [[models]] name/alias index; alias names may not collide with it.
// It returns nil when the section is absent or holds no entries.
func parseAliases(doc map[string]any, modelIndex map[string]*Model) (*Aliases, error) {
	raw, ok := doc["aliases"]
	if !ok {
		return nil, nil
	}
	tab, ok := asTable(raw)
	if !ok {
		return nil, fmt.Errorf("aliases: must be a table of scopes (%s)", strings.Join(aliasScopes, ", "))
	}
	allowed := make(map[string]bool, len(aliasScopes))
	for _, s := range aliasScopes {
		allowed[s] = true
	}
	scopeKeys := make([]string, 0, len(tab))
	for k := range tab {
		scopeKeys = append(scopeKeys, k)
	}
	sort.Strings(scopeKeys)
	for _, k := range scopeKeys {
		if !allowed[k] {
			if _, isStr := asString(tab[k]); isStr {
				return nil, fmt.Errorf("aliases.%s: aliases must live under a scope table; "+
					"use [aliases.global] for aliases on every ingress", k)
			}
			return nil, fmt.Errorf("aliases.%s: unknown scope (supported: %s)", k, strings.Join(aliasScopes, ", "))
		}
	}
	out := &Aliases{Scopes: map[string]map[string]string{}}
	for _, scope := range aliasScopes {
		rawScope, present := tab[scope]
		if !present {
			continue
		}
		entries, ok := asTable(rawScope)
		if !ok {
			return nil, fmt.Errorf("aliases.%s: must be a table of alias = \"target\" strings", scope)
		}
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		sort.Strings(names)
		m := make(map[string]string, len(entries))
		for _, name := range names {
			where := fmt.Sprintf("aliases.%s.%q", scope, name)
			if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
				return nil, fmt.Errorf("aliases.%s: alias names must be non-empty without whitespace padding", scope)
			}
			s, ok := asString(entries[name])
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("%s: target must be a non-empty string naming a public model", where)
			}
			target := strings.TrimSpace(s)
			if target == name {
				return nil, fmt.Errorf("%s: alias must not target itself", where)
			}
			if _, clash := modelIndex[name]; clash {
				return nil, fmt.Errorf("%s: alias name collides with an explicit [[models]] name or alias", where)
			}
			m[name] = target
		}
		if len(m) > 0 {
			out.Scopes[scope] = m
		}
	}
	// One-hop rule: no target may also be an alias name in any scope, so
	// a config can never depend on (or be surprised by) chaining.
	every := map[string]bool{}
	for _, m := range out.Scopes {
		for name := range m {
			every[name] = true
		}
	}
	for _, scope := range aliasScopes {
		m := out.Scopes[scope]
		names := make([]string, 0, len(m))
		for name := range m {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if every[m[name]] {
				return nil, fmt.Errorf("aliases.%s.%q: target %q is itself an alias; "+
					"aliases resolve one hop, so point it at a model route directly", scope, name, m[name])
			}
		}
	}
	if len(out.Scopes) == 0 {
		return nil, nil
	}
	return out, nil
}
