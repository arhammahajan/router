// Router-level [aliases] resolution: scoping, precedence, one-hop target
// resolution against every route source, and diagnostics rendering.
package router

import (
	"sync"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func aliasCfg() *config.Config {
	cfg := catalogCfg()
	cfg.Server.AllowDynamicRoutes = false
	cfg.Aliases = &config.Aliases{Scopes: map[string]map[string]string{
		config.AliasScopeGlobal: {
			"fast":      "a",              // explicit route
			"sonnet":    "acme/sonnet-4",  // catalog route
			"ghost":     "acme/not-there", // dangling
			"off":       "b",              // disabled explicit route
			"unmapped":  "ghost-model",    // catalog-unmapped
			"acme/glm":  "a",              // shadows a catalog name
			"via-alias": "a-alias",        // target is an explicit [[models]] alias
		},
		config.DialectAnthropic: {
			"claude-sonnet-4-5": "acme/sonnet-4",
			"fast":              "acme/sonnet-4", // overrides global on Anthropic
		},
	}}
	return cfg
}

func aliasRegistry(t *testing.T) *Registry {
	t.Helper()
	reg := NewRegistry(aliasCfg())
	publish(t, reg, []CatalogEntry{
		{Name: "acme/sonnet-4", Provider: "up", Upstream: "sonnet-4-upstream"},
		{Name: "acme/glm", Provider: "up", Upstream: "glm"},
	}, []string{"ghost-model"}, 1000)
	return reg
}

func TestResolveForAliasTargets(t *testing.T) {
	snap := aliasRegistry(t).Current()
	cases := []struct {
		ingress, name     string
		fault             ResolveFault
		route, upstream   string
		matched           bool
		target, scopeName string
	}{
		{config.DialectOpenAIChat, "fast", Found, "a", "x", true, "a", config.AliasScopeGlobal},
		{config.DialectAnthropic, "fast", Found, "acme/sonnet-4", "sonnet-4-upstream", true, "acme/sonnet-4", config.DialectAnthropic},
		{config.DialectGemini, "sonnet", Found, "acme/sonnet-4", "sonnet-4-upstream", true, "acme/sonnet-4", config.AliasScopeGlobal},
		{config.DialectAnthropic, "claude-sonnet-4-5", Found, "acme/sonnet-4", "sonnet-4-upstream", true, "acme/sonnet-4", config.DialectAnthropic},
		// Scoped aliases never apply on other ingresses.
		{config.DialectOpenAIChat, "claude-sonnet-4-5", NotFound, "", "", false, "", ""},
		{config.DialectOpenAIResponses, "claude-sonnet-4-5", NotFound, "", "", false, "", ""},
		// Alias wins over a discovered catalog name of the same spelling.
		{config.DialectOpenAIChat, "acme/glm", Found, "a", "x", true, "a", config.AliasScopeGlobal},
		// The target resolves through normal routing, including [[models]] aliases.
		{config.DialectOpenAIChat, "via-alias", Found, "a", "x", true, "a-alias", config.AliasScopeGlobal},
		{config.DialectOpenAIChat, "ghost", NotFound, "", "", true, "acme/not-there", config.AliasScopeGlobal},
		{config.DialectOpenAIChat, "off", DisabledReserved, "", "", true, "b", config.AliasScopeGlobal},
		{config.DialectOpenAIChat, "unmapped", UnmappedCatalog, "", "", true, "ghost-model", config.AliasScopeGlobal},
		// Non-alias names resolve exactly as before.
		{config.DialectOpenAIChat, "acme/sonnet-4", Found, "acme/sonnet-4", "sonnet-4-upstream", false, "", ""},
		{config.DialectOpenAIChat, "a-alias", Found, "a", "x", false, "", ""},
	}
	for _, c := range cases {
		m, p, fault, hit := snap.ResolveFor(c.ingress, c.name)
		if fault != c.fault {
			t.Errorf("%s %q: fault %v, want %v", c.ingress, c.name, fault, c.fault)
			continue
		}
		if hit.Matched != c.matched || hit.Target != c.target || hit.Scope != c.scopeName {
			t.Errorf("%s %q: hit %+v, want matched=%v target=%q scope=%q", c.ingress, c.name, hit, c.matched, c.target, c.scopeName)
		}
		if c.fault != Found {
			if m != nil || p != nil {
				t.Errorf("%s %q: faulted resolve must return nil route", c.ingress, c.name)
			}
			continue
		}
		if m.Name != c.route || m.Upstream != c.upstream || p.Name != "up" {
			t.Errorf("%s %q: got route %q upstream %q provider %q", c.ingress, c.name, m.Name, m.Upstream, p.Name)
		}
	}
}

// Aliases add no routes: plain Resolve ignores them and readiness counts
// are unchanged by configuring aliases.
func TestAliasesAddNoRoutes(t *testing.T) {
	with := aliasRegistry(t).Current()
	if _, _, fault := with.Resolve("sonnet"); fault != NotFound {
		t.Fatalf("plain Resolve must not apply aliases, got %v", fault)
	}
	cfg := catalogCfg()
	cfg.Server.AllowDynamicRoutes = false
	without := NewRegistry(cfg)
	publish(t, without, []CatalogEntry{
		{Name: "acme/sonnet-4", Provider: "up", Upstream: "sonnet-4-upstream"},
		{Name: "acme/glm", Provider: "up", Upstream: "glm"},
	}, []string{"ghost-model"}, 1000)
	if with.UsableRoutes() != without.Current().UsableRoutes() ||
		with.EnabledRoutes() != without.Current().EnabledRoutes() {
		t.Fatalf("aliases must not change route counts: %d/%d vs %d/%d",
			with.UsableRoutes(), with.EnabledRoutes(), without.Current().UsableRoutes(), without.Current().EnabledRoutes())
	}
	if len(with.Models()) != len(without.Current().Models()) {
		t.Fatal("aliases must not add model rows")
	}
}

// A dangling alias starts resolving once discovery publishes its target,
// and every rebuilt snapshot keeps the alias table.
func TestAliasTargetAppearsAfterDiscovery(t *testing.T) {
	reg := NewRegistry(aliasCfg())
	if _, _, fault, hit := reg.Current().ResolveFor(config.DialectOpenAIChat, "sonnet"); fault != NotFound || !hit.Matched {
		t.Fatalf("before discovery: fault %v hit %+v", fault, hit)
	}
	publish(t, reg, []CatalogEntry{{Name: "acme/sonnet-4", Provider: "up", Upstream: "u"}}, nil, 1000)
	m, _, fault, _ := reg.Current().ResolveFor(config.DialectOpenAIChat, "sonnet")
	if fault != Found || m.Upstream != "u" {
		t.Fatalf("after discovery: %+v %v", m, fault)
	}
	publish(t, reg, nil, nil, 2000)
	if _, _, fault, _ := reg.Current().ResolveFor(config.DialectOpenAIChat, "sonnet"); fault != NotFound {
		t.Fatalf("after target removal: %v", fault)
	}
}

func TestAliasSnapshotIgnoresConfigMutation(t *testing.T) {
	cfg := aliasCfg()
	reg := NewRegistry(cfg)
	cfg.Aliases.Scopes[config.AliasScopeGlobal]["fast"] = "acme/sonnet-4"
	cfg.Aliases.Scopes[config.DialectOpenAIChat] = map[string]string{"new": "a"}
	snap := reg.Current()
	if m, _, fault, _ := snap.ResolveFor(config.DialectOpenAIChat, "fast"); fault != Found || m.Name != "a" {
		t.Fatalf("snapshot must keep the config-time target: %+v %v", m, fault)
	}
	if _, _, _, hit := snap.ResolveFor(config.DialectOpenAIChat, "new"); hit.Matched {
		t.Fatal("snapshot must not observe aliases added after New")
	}
}

func TestAliasReport(t *testing.T) {
	cfg := catalogCfg()
	if NewRegistry(cfg).Current().AliasReport() != nil {
		t.Fatal("no aliases must render nil")
	}
	rows := aliasRegistry(t).Current().AliasReport()
	if len(rows) != 9 {
		t.Fatalf("want 9 rows, got %d: %v", len(rows), rows)
	}
	byKey := map[string]map[string]any{}
	order := []string{}
	for _, r := range rows {
		row := r.(map[string]any)
		key := row["scope"].(string) + ":" + row["name"].(string)
		byKey[key] = row
		order = append(order, key)
	}
	// Canonical scope order (global first), then name order.
	if order[0] != "global:acme/glm" || order[len(order)-1] != "anthropic:fast" {
		t.Fatalf("row order: %v", order)
	}
	want := map[string]string{
		"global:fast":                 "resolved",
		"global:sonnet":               "resolved",
		"global:ghost":                "dangling",
		"global:off":                  "disabled",
		"global:unmapped":             "unmapped",
		"anthropic:fast":              "resolved",
		"global:acme/glm":             "resolved",
		"anthropic:claude-sonnet-4-5": "resolved",
	}
	for key, status := range want {
		if got := byKey[key]["status"]; got != status {
			t.Errorf("%s: status %v, want %s", key, got, status)
		}
	}
	if byKey["global:acme/glm"]["shadows"] != true || byKey["global:fast"]["shadows"] != false {
		t.Fatalf("shadows flags wrong: %v / %v", byKey["global:acme/glm"], byKey["global:fast"])
	}
	if r := byKey["global:sonnet"]; r["route"] != "acme/sonnet-4" || r["provider"] != "up" {
		t.Fatalf("resolved row must name route and provider: %v", r)
	}
	if _, has := byKey["global:ghost"]["route"]; has {
		t.Fatal("dangling row must not carry a route")
	}
}

func TestAliasResolveRace(t *testing.T) {
	reg := aliasRegistry(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				snap := reg.Current()
				snap.ResolveFor(config.DialectAnthropic, "fast")
				snap.AliasReport()
			}
		}()
	}
	for j := 0; j < 50; j++ {
		publish(t, reg, []CatalogEntry{{Name: "acme/sonnet-4", Provider: "up", Upstream: "u"}}, nil, float64(2000+j))
	}
	wg.Wait()
}
