// Destination profiles: what each upstream dialect can carry.
//
// Request decoders validate their own wire shape and then ask the profile of
// the upstream dialect whether a setting survives. They never name another
// dialect, so adding one means adding a profile here and a Codec (codec.go),
// not touching the existing decoders.
package protocol

import (
	"fmt"
	"math"
	"slices"
)

type loseFunc = func(field, reason string, approx bool)

// schemaRules says which JSON-schema contract a destination enforces.
type schemaRules int

const (
	// schemaOpenAI needs a format name and has OpenAI's strict mode.
	schemaOpenAI schemaRules = iota
	// schemaAnthropic enforces a schema subset and has no schema-free JSON.
	schemaAnthropic
	// schemaGuided takes any schema for answers but has no strict tools.
	schemaGuided
)

// fileNameRule says what happens to the name of an inline file.
type fileNameRule int

const (
	fileNameRequired fileNameRule = iota
	fileNameOptional
	fileNameUnsupported
)

// destination is the request profile of one upstream dialect. The zero value
// of a capability means the dialect cannot carry it.
type destination struct {
	dialect Dialect
	// name is the dialect's name in errors and loss reports.
	name string

	// Sampling and output settings.
	maxTemperature float64
	maxStops       int // 0: no stop sequences
	topK           bool
	seedMin        int64 // seedMin == seedMax: no seed
	seedMax        int64
	penalties      bool
	verbosity      bool
	schema         schemaRules
	promptCacheKey bool

	// Instructions, reasoning and tools.
	developerRole bool
	// thinkingOff: an explicit "thinking disabled" can be planned.
	thinkingOff bool
	// parallelControl: parallel tool calls can be switched off.
	parallelControl bool
	// nativeCustomTools: freeform tools exist; elsewhere they are emulated
	// as functions with one string argument.
	nativeCustomTools bool
	// strictByDefault: a tool without a strict flag is treated as strict.
	strictByDefault bool
	toolErrors      bool

	// Content.
	imageURL     bool
	imageDetails []string // besides "auto", which every dialect implies
	audioInput   bool
	fileURL      bool
	fileNames    fileNameRule
	// resultMedia: tool results can hold media. Elsewhere it follows the
	// result as user content.
	resultMedia bool
}

var destinations = map[Dialect]*destination{
	DialectChat: {
		dialect: DialectChat, name: "Chat",
		maxTemperature: 2, maxStops: 4,
		seedMin: math.MinInt64, seedMax: math.MaxInt64,
		penalties: true, verbosity: true,
		schema: schemaOpenAI, promptCacheKey: true,
		thinkingOff: true, parallelControl: true,
		imageURL: true, imageDetails: []string{"low", "high"},
		audioInput: true, fileNames: fileNameRequired,
	},
	DialectResponses: {
		dialect: DialectResponses, name: "Responses",
		maxTemperature: 2, verbosity: true,
		schema: schemaOpenAI, promptCacheKey: true,
		developerRole: true, thinkingOff: true, parallelControl: true,
		nativeCustomTools: true, strictByDefault: true,
		imageURL: true, imageDetails: []string{"low", "high", "original"},
		fileURL: true, fileNames: fileNameRequired, resultMedia: true,
	},
	DialectAnthropic: {
		dialect: DialectAnthropic, name: "Anthropic",
		maxTemperature: 1, maxStops: math.MaxInt, topK: true,
		schema:      schemaAnthropic,
		thinkingOff: true, parallelControl: true, toolErrors: true,
		imageURL: true, fileURL: true, fileNames: fileNameOptional,
		resultMedia: true,
	},
	DialectGemini: {
		dialect: DialectGemini, name: "Gemini",
		maxTemperature: 2, maxStops: 5, topK: true,
		seedMin: math.MinInt32, seedMax: math.MaxInt32, penalties: true,
		schema: schemaGuided, toolErrors: true,
		audioInput: true, fileNames: fileNameUnsupported,
	},
}

// destinationFor returns the profile of a registered dialect. An unknown one
// is a programming error: routes are checked before decoding.
func destinationFor(d Dialect) *destination {
	dest, ok := destinations[d]
	if !ok {
		panic(fmt.Sprintf("protocol: no destination profile for dialect %q", d))
	}
	return dest
}

// carryTemperature stores a temperature that is valid for its source. One
// above the destination's range is dropped, never clamped.
func (g *Generation) carryTemperature(v *float64, field string, dest *destination, lose loseFunc) {
	if v != nil && *v > dest.maxTemperature {
		lose(field, fmt.Sprintf("temperature above %g has no %s representation", dest.maxTemperature, dest.name), false)
		v = nil
	}
	g.Temperature = v
}

// carryStops stores stop sequences up to the number the destination takes.
func (g *Generation) carryStops(stops []string, field string, dest *destination, lose loseFunc) {
	switch {
	case len(stops) == 0:
	case dest.maxStops == 0:
		lose(field, dest.name+" has no stop-sequence contract", false)
	case len(stops) > dest.maxStops:
		lose(field, fmt.Sprintf("%s supports at most %d stop sequences", dest.name, dest.maxStops), true)
		g.Stop = stops[:dest.maxStops]
	default:
		g.Stop = stops
	}
}

func (d *destination) carriesImageDetail(detail string) bool {
	return slices.Contains(d.imageDetails, detail)
}
