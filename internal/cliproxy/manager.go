package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// defaultStartupGrace bounds the synchronous startup check in Start: an
// embedded Service whose Run fails immediately (for example a listen-bind
// conflict from the YAML) surfaces as a Start error instead of a silent
// background failure. Only Embedded mode pays this bound, and only once.
const defaultStartupGrace = 500 * time.Millisecond

// service is the minimal SDK Service surface this package supervises.
// *sdkcliproxy.Service satisfies it; fakes stand in for tests.
type service interface {
	Run(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// buildFunc constructs the supervised service for an embedded config path.
type buildFunc func(configPath string) (service, error)

// buildSDKService is the production builder: YAML loading via the public
// sdk/config API and Service construction via the public sdk/cliproxy
// Builder API. No upstream internal packages are referenced.
func buildSDKService(configPath string) (service, error) {
	cfg, err := sdkconfig.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("cliproxy: load embedded config: %w", err)
	}
	svc, err := sdkcliproxy.NewBuilder().
		WithConfig(cfg).
		WithConfigPath(configPath).
		Build()
	if err != nil {
		return nil, fmt.Errorf("cliproxy: build embedded service: %w", err)
	}
	return svc, nil
}

// Option tunes a Manager. The zero Manager from New is production-ready.
type Option func(*Manager)

// WithBuilder overrides the service constructor (tests).
func WithBuilder(b buildFunc) Option {
	return func(m *Manager) { m.build = b }
}

// WithStartupGrace overrides the synchronous startup check bound (tests).
func WithStartupGrace(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.grace = d
		}
	}
}

// Manager supervises at most one CLIProxyAPI lifecycle. The zero value is
// not usable; build with New. Start is single-shot; Shutdown is idempotent.
// Wait and Shutdown may both observe the Run result: it is recorded once
// and broadcast, never consumed by a single reader.
type Manager struct {
	settings Settings
	build    buildFunc
	grace    time.Duration

	mu          sync.Mutex
	started     bool
	startFailed bool
	svc         service
	runCancel   context.CancelFunc
	early       chan error    // buffered(1): first Run result for the startup grace
	finished    chan struct{} // closed when Run returns; broadcast to Wait/Shutdown
	runErr      error
	shutdown    chan struct{}
	shutdownErr error
}

// New returns a Manager for s. Validation runs at Start so misconfiguration
// surfaces with the rest of server startup, not at construction.
func New(s Settings, opts ...Option) *Manager {
	m := &Manager{settings: s, build: buildSDKService, grace: defaultStartupGrace}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Settings returns the configured settings.
func (m *Manager) Settings() Settings { return m.settings }

// Mode reports the lifecycle mode of the configured settings.
func (m *Manager) Mode() Mode { return m.settings.Mode() }

// Running reports whether an embedded service is currently supervised:
// started in Embedded mode, not failed, not shut down, and Run has not
// returned yet.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.svc == nil || m.shutdown != nil || m.startFailed || m.finished == nil {
		return false
	}
	select {
	case <-m.finished:
		return false
	default:
		return true
	}
}

// Start validates the settings and, in Embedded mode only, builds the SDK
// Service and begins supervising it. Build failures return synchronously.
// Immediate Run failures within the startup grace also return
// synchronously. Disabled and External modes validate only and return nil:
// no process is managed and a separately running proxy (if any) is left
// alone. The service stops when ctx is cancelled or Shutdown is called.
func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return fmt.Errorf("cliproxy: manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return fmt.Errorf("cliproxy: manager already started")
	}
	m.started = true
	m.mu.Unlock()

	if err := m.settings.Validate(); err != nil {
		return err
	}
	if m.settings.Mode() != Embedded {
		return nil
	}
	svc, err := m.build(m.settings.ConfigPath)
	if err != nil {
		return err
	}
	if svc == nil {
		return fmt.Errorf("cliproxy: embedded builder returned no service")
	}
	runCtx, cancel := context.WithCancel(ctx)
	early := make(chan error, 1)
	finished := make(chan struct{})
	m.mu.Lock()
	m.svc = svc
	m.runCancel = cancel
	m.early = early
	m.finished = finished
	m.mu.Unlock()
	go func() {
		err := svc.Run(runCtx)
		m.finishRun(err)
		select {
		case early <- err:
		default:
		}
		close(finished)
	}()
	// Synchronous startup check: fail fast on immediate Run errors (for
	// example YAML listen conflicts) while letting a healthy service run.
	// Upstream may invoke hooks before surfacing a bind failure through
	// Run, so the grace bound covers that delay.
	timer := time.NewTimer(m.grace)
	defer timer.Stop()
	markFailed := func() {
		m.mu.Lock()
		m.startFailed = true
		m.mu.Unlock()
		cancel()
	}
	select {
	case err := <-early:
		markFailed()
		if err == nil {
			return fmt.Errorf("cliproxy: embedded service exited before startup completed")
		}
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			// Cancelled while starting: the caller observes ctx.
			return nil
		}
		return fmt.Errorf("cliproxy: embedded service failed to start: %w", err)
	case <-timer.C:
		return nil
	case <-ctx.Done():
		// Parent cancelled during the grace window: Run is unwinding via
		// runCtx; wait briefly so Shutdown observes the final state.
		select {
		case <-finished:
		case <-timer.C:
		}
		return nil
	}
}

// Wait blocks until the supervised service exits and returns its Run
// result (nil for Disabled/External modes, or context.Canceled after a
// cancellation-driven stop). It never blocks Shutdown.
func (m *Manager) Wait() error {
	m.mu.Lock()
	finished := m.finished
	m.mu.Unlock()
	if finished == nil {
		return nil
	}
	<-finished
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runErr
}

// Shutdown stops the supervised service. It is idempotent: concurrent and
// repeated calls share one shutdown sequence and return its result.
// Disabled/External managers return nil. context.Canceled from a
// cancellation-driven Run is absorbed so normal signal shutdown is quiet.
func (m *Manager) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.shutdown != nil {
		done := m.shutdown
		m.mu.Unlock()
		<-done
		m.mu.Lock()
		err := m.shutdownErr
		m.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	m.shutdown = done
	svc := m.svc
	cancel := m.runCancel
	finished := m.finished
	failed := m.startFailed
	m.mu.Unlock()

	defer close(done)
	var err error
	if cancel != nil {
		cancel()
	}
	// A failed Start owns its Run result already: Run has returned, so
	// there is nothing to stop or await and Shutdown stays quiet.
	if failed {
		m.mu.Lock()
		m.shutdownErr = nil
		m.mu.Unlock()
		return nil
	}
	if svc != nil {
		if shutErr := svc.Shutdown(ctx); shutErr != nil && !errors.Is(shutErr, context.Canceled) {
			err = shutErr
		}
	}
	if finished != nil {
		select {
		case <-finished:
			if runErr := m.getRunErr(); runErr != nil && !errors.Is(runErr, context.Canceled) {
				err = errors.Join(err, runErr)
			}
		case <-ctx.Done():
			if ctx.Err() != nil && !errors.Is(ctx.Err(), context.Canceled) {
				err = errors.Join(err, ctx.Err())
			}
		}
	}
	m.mu.Lock()
	m.shutdownErr = err
	m.mu.Unlock()
	return err
}

// finishRun records the terminal Run error once.
func (m *Manager) finishRun(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runErr == nil {
		m.runErr = err
	}
}

// getRunErr returns the recorded terminal Run error, if any.
func (m *Manager) getRunErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runErr
}
