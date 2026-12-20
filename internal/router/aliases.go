package router

import (
	"sort"

	"github.com/arhammahajan/router/internal/config"
)

// AliasHit describes the [aliases] entry a request name matched. The zero
// value (Matched false) means the name was resolved directly.
type AliasHit struct {
	Matched bool
	// Name is the client-requested alias name.
	Name string
	// Target is the public route name the alias points at.
	Target string
	// Scope is "global" or the ingress dialect whose table matched.
	Scope string
}

// ResolveFor maps a client-requested model name to its route for one
// ingress dialect, applying the router-level [aliases] layer first.
//
// Precedence: the ingress-scoped alias table, then the global alias table,
// then normal Resolve. An alias match resolves its target through Resolve
// exactly as if the client had requested the target (one hop: the target
// is never looked up as an alias again), so the request inherits the
// target's provider, destination dialect, passthrough behavior and
// capability facts. Aliases deliberately take precedence over discovered
// llama/catalog names of the same spelling (startup already rejects
// collisions with explicit [[models]] names), so a discovery refresh can
// never silently change what an alias means. A dangling target yields the
// target's fault; the hit is still returned so callers can name both.
func (s *Snapshot) ResolveFor(ingress, name string) (*config.Model, *config.Provider, ResolveFault, AliasHit) {
	if target, scope, ok := s.aliases.Lookup(ingress, name); ok {
		hit := AliasHit{Matched: true, Name: name, Target: target, Scope: scope}
		m, p, fault := s.Resolve(target)
		return m, p, fault, hit
	}
	m, p, fault := s.Resolve(name)
	return m, p, fault, AliasHit{}
}

// AliasCount reports the configured alias entries across all scopes.
func (s *Snapshot) AliasCount() int {
	return s.aliases.Len()
}

// AliasReport renders the diagnostics view of the [aliases] layer against
// this pinned snapshot: one row per alias, in canonical scope order then
// name order, with its target's current resolution status. It returns nil
// when no aliases are configured so the diagnostics contract is unchanged
// for configs without [aliases].
//
// Status values: "resolved" (target routes now), "dangling" (target is not
// served), "unmapped" (target is a catalog ID without a provider mapping)
// and "disabled" (target is a reserved disabled [[models]] route).
// Shadows is true when the alias name also exists as a discovered llama or
// catalog route that the alias now hides.
func (s *Snapshot) AliasReport() []any {
	if s.aliases.Len() == 0 {
		return nil
	}
	rows := []any{}
	for _, scope := range s.aliases.ScopeNames() {
		m := s.aliases.Scopes[scope]
		names := make([]string, 0, len(m))
		for name := range m {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			target := m[name]
			status := "resolved"
			row := map[string]any{
				"name":    name,
				"scope":   scope,
				"target":  target,
				"shadows": s.shadowsDiscovered(name),
			}
			mod, p, fault := s.Resolve(target)
			switch fault {
			case Found:
				row["provider"] = p.Name
				row["route"] = mod.Name
			case DisabledReserved:
				status = "disabled"
			case UnmappedCatalog:
				status = "unmapped"
			default:
				status = "dangling"
			}
			row["status"] = status
			rows = append(rows, row)
		}
	}
	return rows
}

// shadowsDiscovered reports whether name is also a discovered llama
// (canonical or alias) or catalog route that an alias hides.
func (s *Snapshot) shadowsDiscovered(name string) bool {
	if _, ok := s.llamaIndex[name]; ok {
		return true
	}
	if _, ok := s.catalogIndex[name]; ok {
		return true
	}
	return false
}
