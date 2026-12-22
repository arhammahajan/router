package router

import (
	"slices"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

func TestNativeResponsesLocalDialects(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		native bool
		rt     capability.LocalRuntime
		want   bool
	}{
		{provider.KindLlamaSwap, false, capability.RuntimeLlamaCpp, false},
		{provider.KindLlamaSwap, true, capability.RuntimeLlamaCpp, true},
		{provider.KindStrata, false, capability.RuntimeStrata, false},
		{provider.KindStrata, true, capability.RuntimeStrata, true},
		{provider.KindLlamaCpp, false, capability.RuntimeLlamaCpp, false},
		{provider.KindLlamaCpp, true, capability.RuntimeLlamaCpp, true},
		// Nothing is known about a server that has not been probed yet.
		{provider.KindLlamaCpp, true, capability.RuntimeUnobserved, false},
		{provider.KindLlamaCpp, false, capability.RuntimeBasalt, true},
	} {
		_, _, dialects := resolveLocalProvider(&config.Provider{Kind: tc.kind, NativeResponses: tc.native}, tc.rt)
		if got := slices.Contains(dialects, config.DialectOpenAIResponses); got != tc.want {
			t.Errorf("%s native=%v runtime=%v: responses=%v, want %v", tc.kind, tc.native, tc.rt, got, tc.want)
		}
	}
}
