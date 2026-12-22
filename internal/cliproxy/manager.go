package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// defaultStartupGrace bounds the wait for the embedded proxy's model endpoint.
const defaultStartupGrace = 30 * time.Second

// defaultModelGrace bounds the further wait for the configured models. It is
// short because a model can be missing for good, such as after its account
// expired, and must not keep the other routes down.
const defaultModelGrace = 10 * time.Second

// service is the minimal SDK Service surface this package supervises.
// *sdkcliproxy.Service satisfies it; fakes stand in for tests.
type service interface {
	Run(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

// buildFunc constructs the supervised service for an embedded config path.
type buildFunc func(configPath string) (service, error)

// buildWithAuthFunc constructs the supervised service and its optional runtime
// coreauth.Manager (nil for fake/test builders).
type buildWithAuthFunc func(configPath string) (service, *coreauth.Manager, error)

// newRoutingSelector mirrors CLIProxyAPI's default routing selector
// construction from cfg.Routing using only public SDK APIs.
func newRoutingSelector(cfg *sdkconfig.Config) coreauth.Selector {
	var strategy string
	var sessionAffinity bool
	sessionAffinityTTL := time.Hour
	sessionAffinitySubagents := true
	sessionAffinityRebindOn := coreauth.SessionAffinityRebindOnAny
	var sessionAffinityRebindOnModels []string

	if cfg != nil {
		switch strings.ToLower(strings.TrimSpace(cfg.Routing.Strategy)) {
		case "weighted-round-robin", "weightedroundrobin", "wrr":
			strategy = "weighted-round-robin"
		case "fill-first", "fillfirst", "ff":
			strategy = "fill-first"
		}
		sessionAffinity = cfg.Routing.SessionAffinity
		if ttl := strings.TrimSpace(cfg.Routing.SessionAffinityTTL); ttl != "" {
			if parsed, err := time.ParseDuration(ttl); err == nil && parsed > 0 {
				if parsed < time.Second {
					parsed = time.Second
				}
				sessionAffinityTTL = parsed
			}
		}
		if sessionAffinity && cfg.Routing.SessionAffinitySubagents != nil {
			sessionAffinitySubagents = *cfg.Routing.SessionAffinitySubagents
		}
		if sessionAffinity {
			switch strings.ToLower(strings.TrimSpace(cfg.Routing.SessionAffinityRebindOn)) {
			case coreauth.SessionAffinityRebindOnQuota:
				sessionAffinityRebindOn = coreauth.SessionAffinityRebindOnQuota
			case coreauth.SessionAffinityRebindOnNever:
				sessionAffinityRebindOn = coreauth.SessionAffinityRebindOnNever
			}
			sessionAffinityRebindOnModels = coreauth.NormalizeSessionAffinityRebindOnModels(cfg.Routing.SessionAffinityRebindOnModels)
		}
	}

	var selector coreauth.Selector
	switch strategy {
	case "weighted-round-robin":
		selector = &coreauth.WeightedRoundRobinSelector{}
	case "fill-first":
		selector = &coreauth.FillFirstSelector{}
	default:
		selector = &coreauth.RoundRobinSelector{}
	}
	if sessionAffinity {
		subagents := sessionAffinitySubagents
		selector = coreauth.NewSessionAffinitySelectorWithConfig(coreauth.SessionAffinityConfig{
			Fallback:         selector,
			TTL:              sessionAffinityTTL,
			SubagentAffinity: &subagents,
			RebindOn:         sessionAffinityRebindOn,
			RebindOnModels:   sessionAffinityRebindOnModels,
		})
	}
	return selector
}

// buildSDKServiceWithAuth is the production builder: YAML loading via the
// public sdk/config API, coreauth.Manager construction via public sdk/auth and
// sdk/cliproxy/auth APIs, and Service construction via the public sdk/cliproxy
// Builder API. No upstream internal packages are referenced.
func buildSDKServiceWithAuth(configPath string, onUsage func(UsageAttribution)) (service, *coreauth.Manager, error) {
	cfg, err := sdkconfig.LoadConfig(configPath)
	if err != nil {
		return nil, nil, fmt.Errorf("cliproxy: could not load embedded configuration: %w", err)
	}
	tokenStore := sdkAuth.GetTokenStore()
	if dirSetter, ok := tokenStore.(interface{ SetBaseDir(string) }); ok && cfg != nil {
		dirSetter.SetBaseDir(cfg.AuthDir)
	}
	coreMgr := coreauth.NewManager(tokenStore, newRoutingSelector(cfg), nil)

	builder := sdkcliproxy.NewBuilder().
		WithConfig(cfg).
		WithConfigPath(configPath).
		WithCoreAuthManager(coreMgr)
	if provider, ok := tokenStore.(coreauth.CooldownStateStoreProvider); ok {
		builder = builder.WithCooldownStateStore(provider.CooldownStateStore())
	}

	svc, err := builder.Build()
	if err != nil {
		return nil, nil, fmt.Errorf("cliproxy: could not build embedded service: %w", err)
	}
	if onUsage != nil {
		svc.RegisterUsagePlugin(newUsageAttributionPlugin(onUsage))
	}
	return svc, coreMgr, nil
}

// buildSDKService builds the embedded SDK service without returning the auth manager.
func buildSDKService(configPath string) (service, error) {
	svc, _, err := buildSDKServiceWithAuth(configPath, nil)
	return svc, err
}

// Option configures a Manager.
type Option func(*Manager)

// WithBuilder overrides the service constructor (tests).
func WithBuilder(b buildFunc) Option {
	return func(m *Manager) {
		if b == nil {
			m.build = nil
			return
		}
		m.build = func(configPath string) (service, *coreauth.Manager, error) {
			svc, err := b(configPath)
			return svc, nil, err
		}
	}
}

// WithStartupGrace overrides the synchronous startup check bound (tests).
func WithStartupGrace(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.grace = d
		}
	}
}

// WithModels names the upstream models Start waits for. The proxy opens its
// port before it loads account files and plugins, and refuses their models
// with 400 until then.
func WithModels(models []string) Option {
	return func(m *Manager) { m.models = models }
}

// Manager supervises at most one CLIProxyAPI lifecycle. The zero value is
// not usable; build with New. Start is single-shot; Shutdown is idempotent.
// Wait and Shutdown may both observe the Run result: it is recorded once
// and broadcast, never consumed by a single reader.
type Manager struct {
	settings Settings
	build    buildWithAuthFunc
	grace    time.Duration
	ready    func(context.Context) error

	models     []string // upstream models Start waits for
	modelGrace time.Duration
	servable   func(model string) bool
	changed    chan struct{} // see ModelChanges

	mu          sync.Mutex
	started     bool
	startFailed bool
	svc         service
	coreMgr     *coreauth.Manager
	onUsageAttr func(UsageAttribution)
	runCancel   context.CancelFunc
	finished    chan struct{} // closed when Run returns; broadcast to Wait/Shutdown
	runErr      error
	shutdown    chan struct{}
	shutdownErr error
}

// New returns a Manager for s. Validation runs at Start so misconfiguration
// surfaces with the rest of server startup, not at construction.
func New(s Settings, opts ...Option) *Manager {
	m := &Manager{settings: s, grace: defaultStartupGrace, modelGrace: defaultModelGrace,
		changed: make(chan struct{}, 1)}
	m.build = func(configPath string) (service, *coreauth.Manager, error) {
		return buildSDKServiceWithAuth(configPath, m.emitUsageAttribution)
	}
	for _, o := range opts {
		o(m)
	}
	m.ready = m.probeReady
	m.servable = m.modelServable
	return m
}

// OnUsageAttribution registers a callback invoked with secret-free usage
// attribution events emitted by the embedded CLIProxyAPI service. Safe to call
// before or after Start; passing nil clears the callback.
func (m *Manager) OnUsageAttribution(fn func(UsageAttribution)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onUsageAttr = fn
	m.mu.Unlock()
}

func (m *Manager) emitUsageAttribution(attr UsageAttribution) {
	if m == nil {
		return
	}
	m.mu.Lock()
	fn := m.onUsageAttr
	m.mu.Unlock()
	if fn != nil {
		fn(attr)
	}
}

// Mode reports the lifecycle mode of the configured settings.
func (m *Manager) Mode() Mode { return m.settings.Mode() }

// Running reports whether an embedded service is currently supervised:
// started in Embedded mode, not failed, not shut down, and Run has not
// returned yet.
func (m *Manager) Running() bool {
	if m == nil {
		return false
	}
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

// runningCoreManager returns the retained coreauth.Manager if and only if the
// embedded service is currently running.
func (m *Manager) runningCoreManager() *coreauth.Manager {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.svc == nil || m.shutdown != nil || m.startFailed || m.finished == nil || m.coreMgr == nil {
		return nil
	}
	select {
	case <-m.finished:
		return nil
	default:
		return m.coreMgr
	}
}

// Start validates the settings and, in Embedded mode only, builds the SDK
// Service and begins supervising it. Build failures return synchronously.
// Start waits for the authenticated model endpoint, then briefly for the
// models named by WithModels, and reports early Run failures. Disabled and External modes validate only and return nil:
// no process is managed and a separately running proxy (if any) is left
// alone. The service stops when ctx is cancelled or Shutdown is called.
func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return fmt.Errorf("cliproxy: manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.settings.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.started || m.shutdown != nil {
		m.mu.Unlock()
		return errors.New("cliproxy: manager already started or shut down")
	}
	m.started = true
	m.mu.Unlock()
	if m.settings.Mode() != Embedded {
		return nil
	}
	svc, coreMgr, err := m.build(m.settings.ConfigPath)
	if err != nil {
		return err
	}
	if svc == nil {
		return fmt.Errorf("cliproxy: embedded builder returned no service")
	}
	runCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	m.mu.Lock()
	if m.shutdown != nil {
		m.mu.Unlock()
		cancel()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_ = svc.Shutdown(cleanupCtx)
		return errors.New("cliproxy: manager shut down during startup")
	}
	m.svc = svc
	m.coreMgr = coreMgr
	m.runCancel = cancel
	m.finished = finished
	m.mu.Unlock()
	sdkcliproxy.SetGlobalModelRegistryHook(modelHook{m.changed})
	go func() {
		err := svc.Run(runCtx)
		m.mu.Lock()
		m.runErr = err
		m.mu.Unlock()
		close(finished)
	}()
	startupCtx, startupCancel := context.WithTimeout(ctx, m.grace)
	defer startupCancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var lastProbeErr error
	var modelDeadline time.Time // set once the endpoint answers
	for {
		select {
		case <-finished:
			cancel()
			m.mu.Lock()
			m.startFailed = true
			m.coreMgr = nil
			err := m.runErr
			m.mu.Unlock()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				return errors.New("cliproxy: embedded service exited before startup completed")
			}
			return fmt.Errorf("cliproxy: embedded service failed to start: %w", err)
		case <-startupCtx.Done():
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if lastProbeErr != nil {
				return fmt.Errorf("cliproxy: embedded service not ready at %s: %w (last probe: %v)", m.probeURL(), startupCtx.Err(), lastProbeErr)
			}
			return fmt.Errorf("cliproxy: embedded service not ready at %s: %w", m.probeURL(), startupCtx.Err())
		case <-tick.C:
			if modelDeadline.IsZero() {
				if err := m.ready(startupCtx); err != nil {
					if startupCtx.Err() == nil || lastProbeErr == nil {
						lastProbeErr = err
					}
					continue
				}
				modelDeadline = time.Now().Add(m.modelGrace)
				// The endpoint is up: only the model wait bounds startup now.
				startupCtx = ctx
			}
			missing := m.missingModels()
			if len(missing) > 0 && time.Now().Before(modelDeadline) {
				continue
			}
			select {
			case <-finished:
				continue
			default:
			}
			if len(missing) > 0 {
				log.Printf("cliproxy: starting without configured models the proxy has not loaded after %s: %s",
					m.modelGrace, strings.Join(missing, ", "))
			}
			return nil
		}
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
	m.coreMgr = nil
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

// getRunErr returns the recorded terminal Run error, if any.
func (m *Manager) getRunErr() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runErr
}

func (m *Manager) probeURL() string {
	return strings.TrimRight(m.settings.BaseURL, "/") + "/models"
}

// probeReady checks the same authenticated endpoint used by discovery.
func (m *Manager) probeReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.probeURL(), nil)
	if err != nil {
		return err
	}
	req.Close = true
	if m.settings.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.settings.APIKey)
	}
	client := &http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return nil
}
