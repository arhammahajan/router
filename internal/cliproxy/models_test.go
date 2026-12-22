package cliproxy

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startWithModels(t *testing.T, servable func(string) bool, grace time.Duration, models ...string) *Manager {
	t.Helper()
	m := newTestManager(FromFields("http://127.0.0.1:1/v1", "k", "x.yaml"), WithModels(models),
		WithBuilder(func(string) (service, error) { return &fakeService{}, nil }))
	m.servable, m.modelGrace = servable, grace
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	return m
}

// The proxy answers its model endpoint before accounts and plugins load.
func TestStartWaitsForConfiguredModels(t *testing.T) {
	var loaded atomic.Bool
	time.AfterFunc(150*time.Millisecond, func() { loaded.Store(true) })
	startWithModels(t, func(model string) bool { return model == "early" || loaded.Load() }, time.Minute, "early", "late")
	if !loaded.Load() {
		t.Fatal("Start returned before every configured model was servable")
	}
}

func TestStartGivesUpOnMissingModels(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	m := startWithModels(t, func(model string) bool { return model == "ok" }, 60*time.Millisecond, "ok", "gone")
	if !m.Running() {
		t.Fatal("a missing model must not stop the proxy")
	}
	if got := out.String(); !strings.Contains(got, "gone") || strings.Contains(got, "ok,") {
		t.Fatalf("log = %q, want only the missing model named", got)
	}
}

func TestStartModelWaitStopsOnCancel(t *testing.T) {
	m := newTestManager(FromFields("http://127.0.0.1:1/v1", "k", "x.yaml"), WithModels([]string{"gone"}),
		WithBuilder(func(string) (service, error) { return &fakeService{}, nil }))
	m.servable = func(string) bool { return false }
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if err := m.Start(ctx); err == nil {
		t.Fatal("Start succeeded after cancellation")
	}
	if time.Since(begin) > 5*time.Second {
		t.Fatal("cancellation did not end the model wait")
	}
}

func TestModelServableUnknownAndAuto(t *testing.T) {
	m := New(Settings{})
	if m.modelServable("no-such-model-anywhere") || m.modelServable("no-such-model-anywhere(high)") {
		t.Fatal("an unregistered model is not servable")
	}
	if !m.modelServable("auto") || !m.modelServable("auto(high)") {
		t.Fatal("auto resolves to whatever is loaded")
	}
}

func TestModelHookCoalesces(t *testing.T) {
	m := New(Settings{})
	h := modelHook{m.changed}
	for range 5 {
		h.OnModelsRegistered(context.Background(), "p", "c", nil)
		h.OnModelsUnregistered(context.Background(), "p", "c")
	}
	<-m.ModelChanges()
	select {
	case <-m.ModelChanges():
		t.Fatal("signals were queued, want one")
	default:
	}
}
