package cliproxy

import (
	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/catalog"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

// modelInfoSource is the registry surface read for observations. The SDK's
// shared registry implements it; the method is not part of the exported
// ModelRegistry interface, so it is reached by assertion.
type modelInfoSource interface {
	GetAvailableModelInfos() []*sdkcliproxy.ModelInfo
}

// registrySource returns the embedded proxy's shared model registry, or nil
// when it does not expose model metadata. Tests replace it.
var registrySource = func() modelInfoSource {
	src, _ := sdkcliproxy.GlobalModelRegistry().(modelInfoSource)
	return src
}

// Observations returns the embedded proxy's currently available models as
// capability observations keyed by catalog-stripped model ID. It reads the
// in-process registry only (no network) and returns nil unless an embedded
// service is running.
func (m *Manager) Observations() map[string]*capability.CLIProxyModelObs {
	if m == nil || !m.Running() {
		return nil
	}
	src := registrySource()
	if src == nil {
		return nil
	}
	return observationsFrom(src.GetAvailableModelInfos())
}

func observationsFrom(infos []*sdkcliproxy.ModelInfo) map[string]*capability.CLIProxyModelObs {
	out := make(map[string]*capability.CLIProxyModelObs, len(infos))
	for _, mi := range infos {
		if mi == nil {
			continue
		}
		id := catalog.StripModelID(mi.ID)
		if id == "" {
			continue
		}
		out[id] = observationFrom(mi)
	}
	return out
}

// observationFrom translates one SDK model record into the plain
// capability input; validation happens in the capability package.
func observationFrom(mi *sdkcliproxy.ModelInfo) *capability.CLIProxyModelObs {
	in := capability.CLIProxyModelInfo{
		ContextLength:       mi.ContextLength,
		InputTokenLimit:     mi.InputTokenLimit,
		MaxCompletionTokens: mi.MaxCompletionTokens,
		InputModalities:     mi.SupportedInputModalities,
		OutputModalities:    mi.SupportedOutputModalities,
		SupportedParameters: mi.SupportedParameters,
	}
	if mi.MaxContextLength > 0 {
		// An explicit per-model override from the proxy's configuration.
		in.ContextLength = mi.MaxContextLength
	}
	if t := mi.Thinking; t != nil {
		in.Thinking = &capability.CLIProxyThinking{
			Min:         t.Min,
			Max:         t.Max,
			ZeroAllowed: t.ZeroAllowed,
			Levels:      t.Levels,
		}
	}
	return capability.NewCLIProxyModelObs(in)
}
