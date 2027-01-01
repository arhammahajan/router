package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// installRun runs install.sh in an empty home against a local release whose
// binaries are shell scripts.
type installRun struct {
	t       *testing.T
	home    string
	release string
	url     string
}

func newInstallRun(t *testing.T, routerd string) *installRun {
	t.Helper()
	r := &installRun{t: t, home: t.TempDir(), release: t.TempDir()}
	srv := httptest.NewServer(http.FileServer(http.Dir(r.release)))
	t.Cleanup(srv.Close)
	r.url = srv.URL

	prefix := fmt.Sprintf("routerd-9.9.9-%s-%s", runtime.GOOS, runtime.GOARCH)
	archive := filepath.Join(r.release, prefix+".tar.gz")
	err := writeDeterministicTarGz(archive, prefix, map[string]archiveEntry{
		"routerd":             {Data: []byte(routerd), Mode: 0o755},
		"router":              {Data: []byte("#!/bin/sh\necho router 9.9.9\n"), Mode: 0o755},
		"config.example.toml": {Data: []byte("example"), Mode: 0o600},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.release, "SHA256SUMS"), fmt.Sprintf("%x  %s\n%x  routerd-9.9.9-plan9-mips.tar.gz\n",
		sha256.Sum256(data), filepath.Base(archive), sha256.Sum256(nil)))
	return r
}

func (r *installRun) write(path, data string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *installRun) install() (string, error) {
	cmd := exec.Command("sh", "../../install.sh")
	cmd.Env = []string{"HOME=" + r.home, "PATH=" + os.Getenv("PATH"), "ROUTER_DOWNLOAD_URL=" + r.url}
	out, err := cmd.CombinedOutput()
	// No run may leave its working directory behind.
	if left, _ := filepath.Glob(filepath.Join(r.home, ".local/bin/.router-install.*")); len(left) != 0 {
		r.t.Errorf("left behind: %v", left)
	}
	return string(out), err
}

func (r *installRun) want(path, data string) {
	r.t.Helper()
	got, err := os.ReadFile(filepath.Join(r.home, path))
	if err != nil || string(got) != data {
		r.t.Errorf("%s = %q, %v; want %q", path, got, err, data)
	}
}

const fakeRouterd = "#!/bin/sh\necho routerd 9.9.9\n"

func TestInstallScript(t *testing.T) {
	r := newInstallRun(t, fakeRouterd)
	out, err := r.install()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r.want(".local/bin/routerd", fakeRouterd)
	r.want(".local/share/router/config.example.toml", "example")
	for _, want := range []string{"Installed routerd 9.9.9", "is not in your PATH", "router setup"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	// A second run upgrades and leaves the config alone.
	r.write(filepath.Join(r.home, ".local/bin/routerd"), "old")
	r.write(filepath.Join(r.home, ".config/router/router.toml"), "mine")
	if out, err = r.install(); err != nil || !strings.Contains(out, "router restart") {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	r.want(".local/bin/routerd", fakeRouterd)
	r.want(".config/router/router.toml", "mine")
}

func TestInstallScriptFailuresChangeNothing(t *testing.T) {
	for _, tc := range []struct {
		name, routerd, want string
		breakRelease        func(r *installRun)
	}{
		{"bad checksum", fakeRouterd, "does not match its checksum", func(r *installRun) {
			sums := filepath.Join(r.release, "SHA256SUMS")
			data, err := os.ReadFile(sums)
			if err != nil {
				t.Fatal(err)
			}
			r.write(sums, strings.Repeat("0", 64)+string(data[64:]))
		}},
		{"binary does not run", "#!/bin/sh\nexit 127\n", "does not run here", func(*installRun) {}},
		{"no build for this system", fakeRouterd, "no build for", func(r *installRun) {
			r.write(filepath.Join(r.release, "SHA256SUMS"), strings.Repeat("0", 64)+"  routerd-9.9.9-plan9-mips.tar.gz\n")
		}},
		{"no release", fakeRouterd, "no release found", func(r *installRun) {
			if err := os.Remove(filepath.Join(r.release, "SHA256SUMS")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t, tc.routerd)
			r.write(filepath.Join(r.home, ".local/bin/routerd"), "old")
			tc.breakRelease(r)
			if out, err := r.install(); err == nil || !strings.Contains(out, tc.want) {
				t.Errorf("err = %v, want %q in:\n%s", err, tc.want, out)
			}
			r.want(".local/bin/routerd", "old")
			if _, err := os.Stat(filepath.Join(r.home, ".local/share/router")); !os.IsNotExist(err) {
				t.Errorf("files were installed: %v", err)
			}
		})
	}
}
