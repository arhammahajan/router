package main

import (
	"debug/elf"
	"debug/macho"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// The oldest systems the archives run on. README.md and install.sh name them
// too. CGO ties a binary to the system it was built on, so a runner update
// could raise them unnoticed.
var (
	minGlibc = osVersion{2, 34}
	minMacOS = osVersion{13, 0}
)

type osVersion struct{ major, minor int }

func (v osVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

func (v osVersion) newerThan(w osVersion) bool {
	return v.major > w.major || v.major == w.major && v.minor > w.minor
}

// checkPlatformFloor fails when a binary needs a newer glibc or macOS than
// the archives promise.
func checkPlatformFloor(path string) error {
	name := filepath.Base(path)
	if f, err := elf.Open(path); err == nil {
		defer f.Close()
		need, err := neededGlibc(f)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if need.newerThan(minGlibc) {
			return fmt.Errorf("%s needs glibc %s, newer than the supported %s", name, need, minGlibc)
		}
		return nil
	}
	f, err := macho.Open(path)
	if err != nil {
		return fmt.Errorf("%s is neither an ELF nor a Mach-O binary: %w", name, err)
	}
	defer f.Close()
	need, err := neededMacOS(f)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if need.newerThan(minMacOS) {
		return fmt.Errorf("%s needs macOS %s, newer than the supported %s", name, need, minMacOS)
	}
	return nil
}

func neededGlibc(f *elf.File) (osVersion, error) {
	var need osVersion
	symbols, err := f.ImportedSymbols()
	if errors.Is(err, elf.ErrNoSymbols) {
		return need, nil // static
	}
	if err != nil {
		return need, err
	}
	for _, s := range symbols {
		var v osVersion
		version, ok := strings.CutPrefix(s.Version, "GLIBC_")
		if !ok {
			continue
		}
		if _, err := fmt.Sscanf(version, "%d.%d", &v.major, &v.minor); err != nil {
			return need, fmt.Errorf("symbol %s has glibc version %q", s.Name, s.Version)
		}
		if v.newerThan(need) {
			need = v
		}
	}
	return need, nil
}

func neededMacOS(f *macho.File) (osVersion, error) {
	const lcVersionMinMacOSX, lcBuildVersion = 0x24, 0x32
	for _, load := range f.Loads {
		raw := load.Raw()
		if len(raw) < 16 {
			continue
		}
		var packed uint32
		switch f.ByteOrder.Uint32(raw) {
		case lcBuildVersion:
			packed = f.ByteOrder.Uint32(raw[12:])
		case lcVersionMinMacOSX:
			packed = f.ByteOrder.Uint32(raw[8:])
		default:
			continue
		}
		return osVersion{int(packed >> 16), int(packed >> 8 & 0xff)}, nil
	}
	return osVersion{}, errors.New("no minimum macOS version recorded")
}
