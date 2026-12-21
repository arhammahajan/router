// Opt-in lossy vision fallback configuration ([vision_fallback] and
// [[models]].vision_fallback).
//
// Replacing images with text descriptions from a configured descriptor model
// is inherently lossy:
//   - Disabled by default ("off" / omitted), with zero runtime overhead.
//   - Allowed ONLY on routes whose provider sets compatibility = "lossy".
//   - Unknown keys in [vision_fallback] fail startup strictly.
package config

import (
	"fmt"
	"math"
	"strings"
)

// Vision fallback modes for [[models]].vision_fallback.
const (
	VisionFallbackOff    = "off"
	VisionFallbackAuto   = "auto"
	VisionFallbackAlways = "always"

	DefaultVisionFallbackPrompt    = "Describe this image concisely and accurately. Include all visible text, code, error messages, UI elements, diagrams, charts, and relevant visual details verbatim where possible."
	DefaultVisionFallbackCacheSize = 500
	DefaultVisionFallbackMaxImages = 16
	DefaultVisionFallbackTimeout   = 60.0
)

// VisionFallbackConfig holds the top-level [vision_fallback] table.
// Nil when [vision_fallback] is absent.
type VisionFallbackConfig struct {
	DescriptorModel string
	Prompt          string
	CacheSize       int
	MaxImages       int
	Timeout         float64
}

// EffectivePrompt returns the configured prompt or the default prompt.
func (c *VisionFallbackConfig) EffectivePrompt() string {
	if c != nil && strings.TrimSpace(c.Prompt) != "" {
		return c.Prompt
	}
	return DefaultVisionFallbackPrompt
}

// EffectiveMaxImages returns the configured per-request image cap or default.
func (c *VisionFallbackConfig) EffectiveMaxImages() int {
	if c != nil && c.MaxImages > 0 {
		return c.MaxImages
	}
	return DefaultVisionFallbackMaxImages
}

// EffectiveTimeout returns the configured descriptor timeout in seconds or default.
func (c *VisionFallbackConfig) EffectiveTimeout() float64 {
	if c != nil && c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultVisionFallbackTimeout
}

// EffectiveVisionFallback returns the canonical per-route mode ("off" when unset).
func (m *Model) EffectiveVisionFallback() string {
	if m == nil {
		return VisionFallbackOff
	}
	switch m.VisionFallback {
	case VisionFallbackAuto, VisionFallbackAlways:
		return m.VisionFallback
	default:
		return VisionFallbackOff
	}
}

// HasVisionFallback reports whether this route enables vision fallback ("auto" or "always").
func (m *Model) HasVisionFallback() bool {
	if m == nil {
		return false
	}
	return m.VisionFallback == VisionFallbackAuto || m.VisionFallback == VisionFallbackAlways
}

var visionFallbackKeys = map[string]bool{
	"descriptor_model": true,
	"prompt":           true,
	"cache_size":       true,
	"max_images":       true,
	"timeout":          true,
}

func fillVisionFallback(tab map[string]any) (*VisionFallbackConfig, error) {
	if err := rejectUnknown(tab, visionFallbackKeys, "vision_fallback",
		" (supported: descriptor_model, prompt, cache_size, max_images, timeout)"); err != nil {
		return nil, err
	}
	rawModel, ok := tab["descriptor_model"]
	if !ok {
		return nil, fmt.Errorf("vision_fallback: missing required 'descriptor_model'")
	}
	descModel, ok := asString(rawModel)
	if !ok || strings.TrimSpace(descModel) == "" {
		return nil, fmt.Errorf("vision_fallback.descriptor_model: must be a non-empty string")
	}
	out := &VisionFallbackConfig{
		DescriptorModel: strings.TrimSpace(descModel),
		Prompt:          DefaultVisionFallbackPrompt,
		CacheSize:       DefaultVisionFallbackCacheSize,
		MaxImages:       DefaultVisionFallbackMaxImages,
		Timeout:         DefaultVisionFallbackTimeout,
	}
	if v, ok := tab["prompt"]; ok {
		s, ok := asString(v)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("vision_fallback.prompt: must be a non-empty string")
		}
		out.Prompt = strings.TrimSpace(s)
	}
	if v, ok := tab["cache_size"]; ok {
		n, ok := asInt(v)
		if !ok || n < 0 || n > int64(math.MaxInt) {
			return nil, fmt.Errorf("vision_fallback.cache_size: must be an integer >= 0")
		}
		out.CacheSize = int(n)
	}
	if v, ok := tab["max_images"]; ok {
		n, err := positiveInt(v, "vision_fallback", "max_images")
		if err != nil {
			return nil, err
		}
		if n > int64(math.MaxInt) {
			return nil, fmt.Errorf("vision_fallback.max_images: exceeds platform integer limit")
		}
		out.MaxImages = int(n)
	}
	if v, ok := tab["timeout"]; ok {
		n, err := finitePositive(v, "vision_fallback", "timeout")
		if err != nil {
			return nil, err
		}
		out.Timeout = n
	}
	return out, nil
}

func parseModelVisionFallback(where string, tab map[string]any, model *Model, prov *Provider) error {
	raw, ok := tab["vision_fallback"]
	if !ok {
		return nil
	}
	s, ok := asString(raw)
	if !ok {
		return fmt.Errorf("%s.vision_fallback: must be a string", where)
	}
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case VisionFallbackOff:
		// Canonicalize default "off" to "" so omitted == "off" in snapshots.
		model.VisionFallback = ""
		return nil
	case VisionFallbackAuto, VisionFallbackAlways:
		if prov == nil || !prov.IsLossy() {
			return fmt.Errorf("%s.vision_fallback: %q requires provider %q to set compatibility = \"lossy\" (replacing images with text descriptions is lossy)", where, s, model.Provider)
		}
		model.VisionFallback = s
		return nil
	default:
		return fmt.Errorf("%s.vision_fallback: must be %q, %q, or %q", where, VisionFallbackOff, VisionFallbackAuto, VisionFallbackAlways)
	}
}

func validateVisionFallback(cfg *Config) error {
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if !m.HasVisionFallback() {
			continue
		}
		prov := cfg.Providers[m.Provider]
		if prov == nil || !prov.IsLossy() {
			return fmt.Errorf("models[%d].vision_fallback: %q requires provider %q to set compatibility = \"lossy\" (replacing images with text descriptions is lossy)", i, m.VisionFallback, m.Provider)
		}
		if cfg.VisionFallback == nil || strings.TrimSpace(cfg.VisionFallback.DescriptorModel) == "" {
			return fmt.Errorf("models[%d].vision_fallback: %q requires [vision_fallback] with a non-empty descriptor_model", i, m.VisionFallback)
		}
	}
	return nil
}
