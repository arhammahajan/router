package config

import (
	"strings"
	"testing"
)

func TestVisionFallbackConfigValid(t *testing.T) {
	toml := `
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "vision-helper"

[providers.strict_p]
dialect = "openai-chat"
base_url = "https://strict.example.invalid/v1"
api_key = "k-s"

[providers.lossy_p]
dialect = "openai-chat"
base_url = "https://lossy.example.invalid/v1"
api_key = "k-l"
compatibility = "lossy"

[[models]]
name = "vision-helper"
provider = "strict_p"
model = "gpt-4o-mini"
vision_fallback = "off"

[[models]]
name = "text-auto"
provider = "lossy_p"
model = "text-1"
vision_fallback = "auto"

[[models]]
name = "text-always"
provider = "lossy_p"
model = "text-2"
vision_fallback = "always"
`
	cfg, err := loadTestTOML(t, toml)
	if err != nil {
		t.Fatalf("unexpected load error: %v", err)
	}
	if cfg.VisionFallback == nil {
		t.Fatalf("expected VisionFallback config")
	}
	if cfg.VisionFallback.DescriptorModel != "vision-helper" {
		t.Fatalf("descriptor_model = %q, want vision-helper", cfg.VisionFallback.DescriptorModel)
	}
	if cfg.VisionFallback.Prompt != DefaultVisionFallbackPrompt {
		t.Fatalf("prompt = %q, want default", cfg.VisionFallback.Prompt)
	}
	if cfg.VisionFallback.CacheSize != DefaultVisionFallbackCacheSize {
		t.Fatalf("cache_size = %d, want %d", cfg.VisionFallback.CacheSize, DefaultVisionFallbackCacheSize)
	}
	if cfg.VisionFallback.MaxImages != DefaultVisionFallbackMaxImages {
		t.Fatalf("max_images = %d, want %d", cfg.VisionFallback.MaxImages, DefaultVisionFallbackMaxImages)
	}
	if cfg.VisionFallback.Timeout != DefaultVisionFallbackTimeout {
		t.Fatalf("timeout = %v, want %v", cfg.VisionFallback.Timeout, DefaultVisionFallbackTimeout)
	}

	mOff, _, ok := cfg.LookupModel("vision-helper")
	if !ok || mOff.VisionFallback != "" || mOff.EffectiveVisionFallback() != VisionFallbackOff || mOff.HasVisionFallback() {
		t.Fatalf("off should canonicalize to empty, got %+v", mOff)
	}
	mAuto, _, ok := cfg.LookupModel("text-auto")
	if !ok || mAuto.VisionFallback != VisionFallbackAuto || !mAuto.HasVisionFallback() {
		t.Fatalf("auto mismatch: %+v", mAuto)
	}
	mAlways, _, ok := cfg.LookupModel("text-always")
	if !ok || mAlways.VisionFallback != VisionFallbackAlways || !mAlways.HasVisionFallback() {
		t.Fatalf("always mismatch: %+v", mAlways)
	}
}

func TestVisionFallbackConfigCustomValues(t *testing.T) {
	toml := `
[server]
auth_mode = "none"

[vision_fallback]
descriptor_model = "cliproxyapi/gemini-2.5-flash"
prompt = "Describe concisely."
cache_size = 0
max_images = 4
timeout = 12.5
`
	cfg, err := loadTestTOML(t, toml)
	if err != nil {
		t.Fatalf("unexpected load error: %v", err)
	}
	vf := cfg.VisionFallback
	if vf == nil {
		t.Fatalf("expected VisionFallback config")
	}
	if vf.DescriptorModel != "cliproxyapi/gemini-2.5-flash" {
		t.Fatalf("descriptor_model = %q", vf.DescriptorModel)
	}
	if vf.Prompt != "Describe concisely." {
		t.Fatalf("prompt = %q", vf.Prompt)
	}
	if vf.CacheSize != 0 {
		t.Fatalf("cache_size = %d, want 0", vf.CacheSize)
	}
	if vf.MaxImages != 4 {
		t.Fatalf("max_images = %d, want 4", vf.MaxImages)
	}
	if vf.Timeout != 12.5 {
		t.Fatalf("timeout = %v, want 12.5", vf.Timeout)
	}
}

func TestVisionFallbackConfigRejectsInvalid(t *testing.T) {
	base := `
[server]
auth_mode = "none"

[providers.strict_p]
dialect = "openai-chat"
base_url = "https://strict.example.invalid/v1"
api_key = "k-s"

[providers.lossy_p]
dialect = "openai-chat"
base_url = "https://lossy.example.invalid/v1"
api_key = "k-l"
compatibility = "lossy"
`
	cases := []struct {
		name    string
		extra   string
		wantSub string
	}{
		{
			name: "unknown key in vision_fallback",
			extra: `
[vision_fallback]
descriptor_model = "m"
bogus_key = true
`,
			wantSub: "unsupported setting",
		},
		{
			name: "missing descriptor_model",
			extra: `
[vision_fallback]
cache_size = 10
`,
			wantSub: "missing required 'descriptor_model'",
		},
		{
			name: "empty descriptor_model",
			extra: `
[vision_fallback]
descriptor_model = "   "
`,
			wantSub: "descriptor_model",
		},
		{
			name: "non-string descriptor_model",
			extra: `
[vision_fallback]
descriptor_model = 123
`,
			wantSub: "descriptor_model",
		},
		{
			name: "empty prompt",
			extra: `
[vision_fallback]
descriptor_model = "m"
prompt = "   "
`,
			wantSub: "prompt",
		},
		{
			name: "negative cache_size",
			extra: `
[vision_fallback]
descriptor_model = "m"
cache_size = -1
`,
			wantSub: "cache_size",
		},
		{
			name: "float cache_size",
			extra: `
[vision_fallback]
descriptor_model = "m"
cache_size = 10.5
`,
			wantSub: "cache_size",
		},
		{
			name: "zero max_images",
			extra: `
[vision_fallback]
descriptor_model = "m"
max_images = 0
`,
			wantSub: "max_images",
		},
		{
			name: "negative max_images",
			extra: `
[vision_fallback]
descriptor_model = "m"
max_images = -2
`,
			wantSub: "max_images",
		},
		{
			name: "zero timeout",
			extra: `
[vision_fallback]
descriptor_model = "m"
timeout = 0
`,
			wantSub: "timeout",
		},
		{
			name: "negative timeout",
			extra: `
[vision_fallback]
descriptor_model = "m"
timeout = -5.0
`,
			wantSub: "timeout",
		},
		{
			name: "excessive timeout",
			extra: `
[vision_fallback]
descriptor_model = "m"
timeout = 1e15
`,
			wantSub: "timeout",
		},
		{
			name: "invalid model vision_fallback mode",
			extra: `
[vision_fallback]
descriptor_model = "m"

[[models]]
name = "r1"
provider = "lossy_p"
model = "m1"
vision_fallback = "sometimes"
`,
			wantSub: "vision_fallback",
		},
		{
			name: "non-string model vision_fallback",
			extra: `
[vision_fallback]
descriptor_model = "m"

[[models]]
name = "r1"
provider = "lossy_p"
model = "m1"
vision_fallback = true
`,
			wantSub: "vision_fallback",
		},
		{
			name: "strict provider rejected for auto",
			extra: `
[vision_fallback]
descriptor_model = "m"

[[models]]
name = "r1"
provider = "strict_p"
model = "m1"
vision_fallback = "auto"
`,
			wantSub: `compatibility = "lossy"`,
		},
		{
			name: "strict provider rejected for always",
			extra: `
[vision_fallback]
descriptor_model = "m"

[[models]]
name = "r1"
provider = "strict_p"
model = "m1"
vision_fallback = "always"
`,
			wantSub: `compatibility = "lossy"`,
		},
		{
			name: "lossy route enabled without top-level vision_fallback table",
			extra: `
[[models]]
name = "r1"
provider = "lossy_p"
model = "m1"
vision_fallback = "always"
`,
			wantSub: "requires [vision_fallback]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadTestTOML(t, base+tc.extra)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}

	t.Run("non-table top-level vision_fallback", func(t *testing.T) {
		_, err := loadTestTOML(t, `vision_fallback = "nope"`+"\n"+base)
		if err == nil || !strings.Contains(err.Error(), "must be a table") {
			t.Fatalf("expected table error, got: %v", err)
		}
	})
}
