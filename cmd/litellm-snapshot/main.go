// Command litellm-snapshot rebuilds the checked-in, trimmed LiteLLM model
// catalog snapshot (internal/litellm/snapshot.json.gz) and provenance manifest
// (internal/litellm/provenance.json) from a local copy of LiteLLM's
// model_prices_and_context_window.json.
//
// This tool never performs network fetches: always pass a reviewed local copy.
//
// Example:
//
//	go run ./cmd/litellm-snapshot \
//	  -in /path/to/litellm/model_prices_and_context_window.json \
//	  -out-dir internal/litellm
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/litellm"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "litellm-snapshot: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("litellm-snapshot", flag.ContinueOnError)
	inPath := fs.String("in", "", "path to local LiteLLM model_prices_and_context_window.json (required)")
	outDir := fs.String("out-dir", "internal/litellm", "output directory for snapshot.json.gz and provenance.json")
	commit := fs.String("commit", "", "LiteLLM git commit SHA (auto-detected from git repo containing -in when omitted)")
	sourceURL := fs.String("source-url", litellm.DefaultSourceURL, "upstream source URL recorded in provenance")
	retrievedDate := fs.String("retrieved-date", time.Now().UTC().Format("2006-01-02"), "retrieval date (YYYY-MM-DD, UTC)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*inPath) == "" {
		return fmt.Errorf("-in is required")
	}
	if _, err := time.Parse("2006-01-02", *retrievedDate); err != nil {
		return fmt.Errorf("invalid -retrieved-date %q (expected YYYY-MM-DD): %w", *retrievedDate, err)
	}
	rev := strings.TrimSpace(*commit)
	if rev == "" {
		cmd := exec.Command("git", "-C", filepath.Dir(*inPath), "rev-parse", "HEAD")
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("could not determine LiteLLM git commit (pass -commit explicitly): %w", err)
		}
		rev = strings.TrimSpace(string(out))
	}
	if rev == "" {
		return fmt.Errorf("LiteLLM commit hash is empty")
	}

	f, err := os.Open(*inPath)
	if err != nil {
		return fmt.Errorf("open input: %w", err)
	}
	defer f.Close()

	models, err := litellm.ParseRaw(f)
	if err != nil {
		return err
	}
	jsonBytes, gzBytes, err := litellm.EncodeTrimmed(models)
	if err != nil {
		return err
	}
	prov := litellm.Provenance{
		SchemaVersion:    1,
		SourceURL:        strings.TrimSpace(*sourceURL),
		LiteLLMCommit:    rev,
		RetrievedDate:    *retrievedDate,
		RetrievedAt:      *retrievedDate + "T00:00:00Z",
		TrimmedSHA256:    litellm.SHA256Hex(jsonBytes),
		CompressedSHA256: litellm.SHA256Hex(gzBytes),
		EntryCount:       len(models),
	}
	provBytes, err := json.MarshalIndent(prov, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal provenance: %w", err)
	}
	provBytes = append(provBytes, '\n')

	// Self-verify round-trip before writing.
	if _, err := litellm.LoadTrimmedGZ(gzBytes, provBytes); err != nil {
		return fmt.Errorf("self-verify failed: %w", err)
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", *outDir, err)
	}
	snapPath := filepath.Join(*outDir, "snapshot.json.gz")
	provPath := filepath.Join(*outDir, "provenance.json")
	if err := os.WriteFile(snapPath, gzBytes, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", snapPath, err)
	}
	if err := os.WriteFile(provPath, provBytes, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", provPath, err)
	}
	fmt.Printf("wrote %s (%d bytes, %d entries) and %s (commit %s, trimmed sha256 %s)\n",
		snapPath, len(gzBytes), len(models), provPath, rev, prov.TrimmedSHA256)
	return nil
}
