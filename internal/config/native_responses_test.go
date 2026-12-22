package config

import (
	"strings"
	"testing"
)

func TestNativeResponsesLocalFleets(t *testing.T) {
	for _, fleet := range []string{"llama_cpp", "strata", "llama_swap", "basalt"} {
		for _, tc := range []struct {
			line string
			want bool
		}{{"", fleet == "basalt"}, {"native_responses = true", true}, {"native_responses = false", false}} {
			cfg, err := loadTOMLString(t, "[server]\nauth_mode = \"none\"\n[providers."+fleet+"]\nbase_url = \"http://127.0.0.1:8080\"\n"+tc.line+"\n")
			if err != nil {
				t.Fatalf("%s %q: %v", fleet, tc.line, err)
			}
			for name, p := range cfg.LlamaProviders() {
				if got := p.SupportsDialect(DialectOpenAIResponses); got != tc.want {
					t.Errorf("%s (%s) %q: responses=%v, want %v", fleet, name, tc.line, got, tc.want)
				}
			}
		}
	}
	_, err := loadTOMLString(t, "[server]\nauth_mode = \"none\"\n[providers.llama_swap]\nbase_url = \"http://127.0.0.1:8080\"\nnative_responses = \"yes\"\n")
	if err == nil || !strings.Contains(err.Error(), "'native_responses' must be boolean") {
		t.Fatalf("err = %v", err)
	}
}
