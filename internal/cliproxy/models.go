package cliproxy

import (
	"context"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

// missingModels returns the configured models the proxy cannot serve yet.
func (m *Manager) missingModels() []string {
	var missing []string
	for _, model := range m.models {
		if !m.servable(model) {
			missing = append(missing, model)
		}
	}
	return missing
}

// modelServable applies the proxy's own routing test: some provider has
// registered the model. It also wants that provider's executor, which plugins
// install just after their models. Quota cooldowns do not count as missing.
func (m *Manager) modelServable(model string) bool {
	base := model
	if i := strings.LastIndexByte(model, '('); i > 0 && strings.HasSuffix(model, ")") {
		base = model[:i] // thinking suffix, as in "gpt-5(high)"
	}
	if base == "auto" {
		return true // the proxy picks any available model
	}
	core := m.runningCoreManager()
	for _, provider := range handlers.RegisteredModelProviders(model, base) {
		if _, ok := core.Executor(provider); ok {
			return true
		}
	}
	return false
}

// ModelChanges signals that the embedded proxy registered or removed models.
// Signals are coalesced: one pending signal may stand for many changes.
func (m *Manager) ModelChanges() <-chan struct{} { return m.changed }

// modelHook forwards registry events. The SDK calls it on its own goroutines.
type modelHook struct{ changed chan<- struct{} }

func (h modelHook) signal() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h modelHook) OnModelsRegistered(context.Context, string, string, []*sdkcliproxy.ModelInfo) {
	h.signal()
}

func (h modelHook) OnModelsUnregistered(context.Context, string, string) { h.signal() }
