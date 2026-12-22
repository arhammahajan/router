package main

import (
	"slices"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func TestClipModels(t *testing.T) {
	p := config.CLIProxyAPIProviderName
	cfg := &config.Config{Models: []config.Model{
		{Name: "a", Provider: p, Upstream: "x"},
		{Name: "b", Provider: p, Upstream: "x"},
		{Name: "c", Provider: p, Upstream: "off", Disabled: true},
		{Name: "d", Provider: "other", Upstream: "z"},
		{Name: "e", Provider: p, Upstream: "y"},
	}}
	if got := clipModels(cfg); !slices.Equal(got, []string{"x", "y"}) {
		t.Fatalf("clipModels = %v", got)
	}
}
