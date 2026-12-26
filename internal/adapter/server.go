package adapter

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"goodkind.io/clyde/internal/adapter/anthropic"
	anthropicbackend "goodkind.io/clyde/internal/adapter/anthropic/backend"
	"goodkind.io/clyde/internal/adapter/clitransport"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adaptercompat "goodkind.io/clyde/internal/adapter/compat"
	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	adapterruntime "goodkind.io/clyde/internal/adapter/runtime"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/clyde/internal/logevent"
	"goodkind.io/clyde/internal/logpolicy"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/clyde/internal/slogger"
)

// boolPointer returns a heap-allocated copy of value so callers can
// hand off a *bool without exposing addresses of stack locals.
func boolPointer(value bool) *bool {
	copied := value
	return &copied
}

// DefaultPort is the loopback port the adapter listens on when
// AdapterConfig.Port is zero. The value matches the Ollama default
// so OPENAI_BASE_URL=http://localhost:11434/v1 flows work unchanged.
const DefaultPort = 11434

// DefaultHost is the loopback bind. The adapter never binds a public
// interface unless the user explicitly sets AdapterConfig.Host.
const DefaultHost = "::1"

// DefaultMaxConcurrent caps the number of in-flight adapter requests when the
// config omits a value.
const DefaultMaxConcurrent = 4

// systemFingerprint is the value the adapter reports in the OpenAI
// response field of the same name. It changes when the binary is
// rebuilt so clients can detect a behavioral change. Kept stable
// across requests within one daemon run.
var systemFingerprint = "fp_clyde_" + clock.Now().UTC().Format("20060102")

// Server is the HTTP facade. The daemon process creates one and
// either calls Start in a goroutine (production) or hands the
// handler to [httptest.Server] (tests).
type Server struct {
	cfg            config.AdapterConfig
	logprobs       config.AdapterLogprobs
	deps           Deps
	log            *slog.Logger
	errorLog       *slog.Logger
	dispatchLog    *slog.Logger
	requestLog     *logevent.Emitter
	logging        config.LoggingConfig
	runtimeLogging *RuntimeLogging
	// registry is the config-derived model registry, held behind an atomic
	// pointer so an in-process config apply can swap it for the next request
	// while in-flight requests keep the registry they loaded. Read via
	// modelRegistry; swapped by ApplyConfig and SetDiscoveredModels.
	registry atomic.Pointer[Registry]
	catalog  *modelCatalog
	// egressRegistry tracks every in-flight outbound provider call
	// (Anthropic Messages HTTP, Codex Responses websocket, retry
	// attempts) so Shutdown can drain or force-close them under the
	// reload deadline.
	egressRegistry   *livetrack.Registry[EgressMeta]
	sem              chan struct{}
	token            string
	mux              *http.ServeMux
	httpSrvMu        sync.RWMutex
	httpSrv          *http.Server
	requests         *livetrack.Registry[IngressMeta]
	anthr            *anthropic.Client
	messages         nativeMessages
	httpClient       *http.Client
	ctxUsage         *contextUsageTracker
	usageNoticeGate  *adapterruntime.UsageNoticeGate
	providerRegistry *adapterprovider.Registry
	cliGroup         *livetrack.Group
	cliSupervisor    *clitransport.Supervisor

	errorRenderers       map[adapterRouteFamily]errcontract.ErrorRenderer
	streamErrorRenderers map[adapterRouteFamily]errcontract.StreamErrorRenderer
	// ingress is this Server's own ingress contract. It owns a
	// per-Server ChatIdentityResolver so branch/fork state is isolated
	// per Server rather than shared through the package-level registry.
	ingress          ingresscontract.IngressContract
	portPolicies     map[int]listenerPolicy
	compactionV2     *adaptercodex.RawResponsesCompactionV2Registry
	anthropicLineage anthropicLineageTracker
}

// New constructs a Server from the given adapter config. The deps
// hooks come from the daemon process so the adapter reuses existing
// binary resolution and scratch dir wiring. Returns an error when
// the registry cannot be built because the catalog, default model, or
// required client_identity fields are invalid; the daemon refuses to start
// the listener in that case.
func New(
	ctx context.Context,
	cfg config.AdapterConfig,
	logging config.LoggingConfig,
	deps Deps,
	log *slog.Logger,
) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}

	baseLog := log
	log = slogger.WithConcern(log, slogger.ConcernAdapterHTTPIngress)
	errorLog := slogger.WithConcern(
		baseLog.With("subcomponent", "adapter"),
		slogger.ConcernAdapterHTTPErrors,
	)
	dispatchLog := slogger.WithConcern(
		baseLog.With("subcomponent", "adapter"),
		slogger.ConcernAdapterChatDispatch,
	)
	runtimeLogging := adapterRuntimeLogging(deps, logging)
	maxConcurrent := adapterMaxConcurrent(cfg)

	token, err := resolveServerToken(cfg)
	if err != nil {
		log.ErrorContext(ctx, "adapter.auth.configure_failed", "err", err)

		return nil, fmt.Errorf("configure adapter authentication: %w", err)
	}

	registry, err := NewRegistry(cfg)
	if err != nil {
		return nil, err
	}

	adapterLog := log.With("subcomponent", "adapter")
	// The daemon supplies the real lifecycle group; isolated adapter tests pass
	// a nil Group, so fall back to a throwaway group here. This keeps Attach the
	// only registry-construction path while leaving test wiring untouched.
	group := deps.Group
	if group == nil {
		group = livetrack.NewGroup(livetrack.GroupOptions{Log: adapterLog})
	}

	egressReg := newEgressRegistry(group)
	wsReg := adaptercodex.NewWsSessionRegistry(group)
	s := &Server{
		cfg:         cfg,
		logprobs:    cfg.Logprobs,
		deps:        deps,
		log:         adapterLog,
		errorLog:    errorLog,
		dispatchLog: dispatchLog,
		requestLog: logevent.NewEmitter(
			dispatchLog,
			logevent.RequiredLegsFromStrings(logging.Request.RequiredLegs),
			adapterEmitterOptions(logging.Request)...,
		),
		logging:        logging,
		runtimeLogging: runtimeLogging,
		registry:       atomic.Pointer[Registry]{},
		catalog:        newModelCatalog(),
		egressRegistry: egressReg,
		sem:            make(chan struct{}, maxConcurrent),
		token:          token,
		mux:            nil,
		httpSrvMu:      sync.RWMutex{},
		httpSrv:        nil,
		requests:       newAdapterIngressRegistry(group, adapterLog),
		anthr:          nil,
		messages:       nil,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
		ctxUsage:         newContextUsageTracker(),
		usageNoticeGate:  adapterruntime.NewUsageNoticeGateWithLogger(log),
		providerRegistry: adapterprovider.NewRegistry(),
		cliGroup:         group,
		cliSupervisor:    clitransport.NewSupervisor(group, adapterLog),

		errorRenderers:       defaultBoundaryRegistry.snapshotRenderers(),
		streamErrorRenderers: defaultBoundaryRegistry.snapshotStreamErrorRenderers(),
		ingress:              newServerIngress(),
		portPolicies:         buildListenerPolicies(cfg.Listeners),
		compactionV2:         adaptercodex.NewRawResponsesCompactionV2Registry(nil),
		anthropicLineage:     anthropicLineageTracker{mu: sync.Mutex{}, entries: nil, order: nil},
	}
	s.setConfigRegistry(registry)
	policies, err := resolveAdapterLogPolicies(ctx, log, logging)
	if err != nil {
		return nil, err
	}

	if err := s.registerProviders(ctx, cfg, deps, log, maxConcurrent, wsReg, policies); err != nil {
		return nil, err
	}

	s.mux = s.routes()

	return s, nil
}

func resolveAdapterLogPolicies(
	ctx context.Context,
	log *slog.Logger,
	logging config.LoggingConfig,
) (logpolicy.PolicySet, error) {
	probeCfg := config.NewConfigWithDefaults()
	probeCfg.Logging = logging
	policies, err := logpolicy.Resolve(*probeCfg)
	if err != nil {
		log.LogAttrs(
			ctx,
			slog.LevelError,
			"adapter.logpolicy.resolve_failed",
			slog.String("concern", "adapter.http.errors"),
			slog.String("err", err.Error()),
		)

		return logpolicy.PolicySet{}, fmt.Errorf("adapter: resolve logging policy: %w", err)
	}

	return policies, nil
}

// ApplyConfig rebuilds the model registry from newCfg and swaps it in for
// subsequent requests, with no server restart. In-flight requests keep the
// registry they loaded at dispatch, so nothing is severed. It returns an error
// without swapping if the new config fails to build, so a bad apply leaves the
// running registry intact. Only the model-registry inputs (Models,
// ModelProfiles, ModelRoutes, DefaultModel, and passthroughs) are hot-appliable
// here; the daemon's change classifier routes any other adapter change to
// reload, so the fields this Server reads directly off the fixed cfg stay
// consistent.
func (s *Server) ApplyConfig(newCfg config.AdapterConfig) error {
	if err := newCfg.ValidateSecrets(); err != nil {
		return fmt.Errorf("adapter apply config: %w", err)
	}

	registry, err := NewRegistry(newCfg)
	if err != nil {
		s.log.Warn(
			"adapter.config.apply_failed",
			"concern",
			"adapter.http.ingress",
			"component",
			"adapter",
			"subcomponent",
			"adapter",
			"err",
			err,
		)

		return fmt.Errorf("adapter apply config: %w", err)
	}

	s.setConfigRegistry(registry)
	s.log.Info(
		"adapter.config.applied",
		"concern",
		"adapter.http.ingress",
		"component",
		"adapter",
		"subcomponent",
		"adapter",
	)

	return nil
}

func adapterRuntimeLogging(deps Deps, logging config.LoggingConfig) *RuntimeLogging {
	if deps.RuntimeLogging != nil {
		return deps.RuntimeLogging
	}

	return NewRuntimeLogging(logging)
}

func adapterMaxConcurrent(cfg config.AdapterConfig) int {
	if cfg.MaxConcurrent > 0 {
		return cfg.MaxConcurrent
	}

	return DefaultMaxConcurrent
}

func resolveServerToken(cfg config.AdapterConfig) (string, error) {
	if err := cfg.ValidateSecrets(); err != nil {
		slog.Warn("adapter.credentials.invalid", "component", "adapter", "err", err)

		return "", fmt.Errorf("validate adapter credentials: %w", err)
	}

	token, err := cfg.ResolveRequireToken()
	if err != nil {
		return "", fmt.Errorf("resolve adapter inbound token: %w", err)
	}

	if override := os.Getenv("CLYDE_ADAPTER_TOKEN"); override != "" {
		return override, nil
	}

	return token, nil
}

// registerProviders wires the optional providers
// into the server's provider registry. Extracted from [New] so that
// function stays under the funlen limit.
func (s *Server) registerProviders(
	ctx context.Context,
	cfg config.AdapterConfig,
	deps Deps,
	log *slog.Logger,
	maxConcurrent int,
	wsReg *livetrack.Registry[adaptercodex.WsSessionMeta],
	policies logpolicy.PolicySet,
) error {
	messages := anthropicbackend.Messages{
		CountOAuth:  nil,
		Client:      s.httpClient,
		MessagesURL: cfg.Anthropic.OAuth.MessagesURL,
		Version:     cfg.Anthropic.OAuth.AnthropicVersion,
	}

	if cfg.Codex.Enabled {
		if err := s.registerCodexProvider(ctx, cfg, deps, log, wsReg, policies); err != nil {
			return err
		}
	}

	if cfg.Anthropic.Enabled || cfg.DirectOAuth {
		s.registerAnthropicProvider(ctx, cfg, deps, log, maxConcurrent, policies)
		messages.CountOAuth = s.countTokensViaOAuth
	}

	s.messages = messages

	if cfg.Antigravity.Enabled {
		return s.registerAntigravityProvider(ctx)
	}

	return nil
}

// registerAnthropicProvider wires the Anthropic OAuth provider into
// the server's provider registry. Extracted from registerProviders to
// keep each helper under the funlen limit.
func (s *Server) registerAnthropicProvider(
	ctx context.Context,
	cfg config.AdapterConfig,
	deps Deps,
	log *slog.Logger,
	maxConcurrent int,
	policies logpolicy.PolicySet,
) {
	claudeAuth := deps.authForProvider(adapterresolver.ProviderAnthropic)
	if claudeAuth == nil {
		claudeAuth = anthropic.NewAuthManager(cfg.Anthropic.OAuth, "")
	}

	id := cfg.ClientIdentity
	messagesURL := cfg.Anthropic.OAuth.MessagesURL
	s.anthr = anthropic.New(
		nil,
		claudeAuth,
		anthropic.Config{
			MessagesURL:             messagesURL,
			OAuthAnthropicVersion:   cfg.Anthropic.OAuth.AnthropicVersion,
			BetaHeader:              id.BetaHeader,
			UserAgent:               id.UserAgent,
			SystemPromptPrefix:      id.SystemPromptPrefix,
			StainlessPackageVersion: id.StainlessPackageVersion,
			StainlessRuntime:        id.StainlessRuntime,
			StainlessRuntimeVersion: id.StainlessRuntimeVersion,
			CCVersion:               id.CCVersion,
			CCEntrypoint:            id.CCEntrypoint,
			CaptureStore:            deps.CaptureStore,
			StripWireFlags:          cfg.StripWireFlags,
		},
	)
	anthropicSidecarRotation := policies.Sinks[logpolicy.SinkAnthropicSidecar].Rotation
	executor := anthropic.RequestExecutor{
		Send:      s.anthr.Do,
		Acquire:   s.acquire,
		Release:   s.release,
		Projected: s.executeAnthropicPreparedRequest,
	}
	backend := anthropic.NewProvider(
		adapterprovider.Deps{
			Config: cfg,
			Auth:   claudeAuth,
			Logger: slogger.WithConcern(
				log.With("subcomponent", "anthropic_provider"),
				slogger.ConcernAdapterProviderAnthReq,
			),
			HTTPClient: s.httpClient,
			Telemetry:  nil,
			Now:        nil,
		},
		anthropic.ProviderOptions{
			CaptureStore:    deps.CaptureStore,
			Client:          s.anthr,
			KeepAliveGroup:  s.cliGroup,
			KeepAliveConfig: cfg.Anthropic.PromptCacheKeepAlive,
			Prepare:         s.prepareAnthropicProviderRequest,
			ExecutePrepared: executor.Execute,
			FileLog: anthropic.FileLogRotationConfig{
				MaxSizeMB:  anthropicSidecarRotation.MaxSizeMB,
				MaxBackups: anthropicSidecarRotation.MaxBackups,
				MaxAgeDays: anthropicSidecarRotation.MaxAgeDays,
				Compress:   boolPointer(anthropicSidecarRotation.Compress),
			},
		},
	)
	s.registerBackend(
		ctx,
		backend,
		providerDispatch{
			chat:     s.dispatchAnthropicProvider,
			classify: anthropicProviderAdapterError,
			path:     "oauth",
		},
	)
	s.log.LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.oauth.enabled",
		slog.String("concern", "adapter.providers.anthropic.oauth"),
		slog.Int("max_concurrent", maxConcurrent),
	)

	s.registerAnthropicModelLister(ctx)
}

// codexProviderOptionsWithRegistry builds the codex provider's startup
// options from the daemon's logging config snapshots and the per-daemon
// ws-session registry. Extracted so [New] stays under the funlen budget.
func codexProviderOptionsWithRegistry(
	wsReg *livetrack.Registry[adaptercodex.WsSessionMeta],
	policies logpolicy.PolicySet,
	captureStore *capture.Store,
) adaptercodex.ProviderOptions {
	codexSidecarRotation := policies.Sinks[logpolicy.SinkCodexSidecar].Rotation

	return adaptercodex.ProviderOptions{
		AccountID: "",
		FileLog: adaptercodex.FileLogRotationConfig{
			MaxSizeMB:  codexSidecarRotation.MaxSizeMB,
			MaxBackups: codexSidecarRotation.MaxBackups,
			MaxAgeDays: codexSidecarRotation.MaxAgeDays,
			Compress:   boolPointer(codexSidecarRotation.Compress),
		},
		WsSessionIdleTTL:  0,
		WsSessionRegistry: wsReg,
		CaptureStore:      captureStore,
	}
}

func (s *Server) codexWebsocketEnabled() bool {
	return s.cfg.Codex.WebsocketEnabled
}

// adapterEmitterOptions converts the typed [config.LoggingRequest] into the
// [logevent.EmitterOption] set the adapter's request emitter uses.
//
// The production server passes a nil handler to [logevent.WithTestingTB]; only
// tests wire a non-nil handler to fail the active test under
// [logevent.IncompletePolicyFailTest]. The nil handler is intentional and keeps
// the test-fail integration option reachable from production callers.
func adapterEmitterOptions(request config.LoggingRequest) []logevent.EmitterOption {
	policy, ok := logevent.ParseIncompletePolicy(request.IncompletePolicy)
	if !ok {
		policy = logevent.IncompletePolicyWarn
	}

	return []logevent.EmitterOption{
		logevent.WithIncompletePolicy(policy),
		logevent.WithTestingTB(nil),
	}
}

// Addr returns the host:port the adapter will bind when Start is
// called.
func (s *Server) Addr() string {
	host := s.cfg.Host
	if host == "" {
		host = DefaultHost
	}

	port := s.cfg.Port
	if port <= 0 {
		port = DefaultPort
	}

	return net.JoinHostPort(normalizeListenHost(host), strconv.Itoa(port))
}

// CursorIngressAddr returns the listen address for the optional Cursor BYOK
// ingress listener, or empty when [config.AdapterConfig.CursorIngressPort] is
// not set. Requests arriving on this address are tagged ingress=cursor.
func (s *Server) CursorIngressAddr() string {
	if s.cfg.CursorIngressPort <= 0 {
		return ""
	}

	host := s.cfg.Host
	if host == "" {
		host = DefaultHost
	}

	return net.JoinHostPort(normalizeListenHost(host), strconv.Itoa(s.cfg.CursorIngressPort))
}

func normalizeListenHost(host string) string {
	trimmed := strings.TrimSpace(host)
	if len(trimmed) >= 2 && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		if strings.Contains(inner, ":") {
			return inner
		}
	}

	return trimmed
}

func (s *Server) evaluateUsageNotices(
	ctx context.Context,
	windows []adapterruntime.UsageWindowNoticeInput,
) []adapterruntime.UsageNotice {
	if s == nil || s.usageNoticeGate == nil {
		return nil
	}

	return s.usageNoticeGate.Evaluate(ctx, windows, s.cfg.Notices, clock.Now())
}

// modelRegistry returns the current config-derived model registry. It is
// lock-free on the request hot path; an in-process config apply swaps the
// pointer so a request reads a consistent registry for its whole lifetime.
func (s *Server) modelRegistry() *Registry {
	return s.registry.Load()
}

func (s *Server) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		s.log.WarnContext(
			ctx,
			"adapter.acquire.ctx_done",
			"concern",
			"adapter.chat.dispatch",
			"err",
			ctx.Err(),
		)

		return fmt.Errorf("adapter acquire concurrency slot: %w", ctx.Err())
	case <-time.After(30 * time.Second):
		return fmt.Errorf("timed out waiting for concurrency slot")
	}
}

func (s *Server) release() {
	select {
	case <-s.sem:
	default:
	}
}

func (s *Server) registerAnthropicModelLister(ctx context.Context) {
	modelLister, err := anthropic.NewModelLister(
		s.anthr,
		s.httpClient,
		s.cfg.Anthropic.OAuth.AnthropicBeta,
	)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.models.discovery_unavailable",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"provider",
			adapterresolver.ProviderAnthropic.String(),
			"err",
			err,
		)

		return
	}

	s.catalog.lister = modelLister
	s.catalog.provider = adapterresolver.ProviderAnthropic.String()
}

func (s *Server) registerCodexProvider(
	ctx context.Context,
	cfg config.AdapterConfig,
	deps Deps,
	log *slog.Logger,
	wsReg *livetrack.Registry[adaptercodex.WsSessionMeta],
	policies logpolicy.PolicySet,
) error {
	codexAuth := deps.authForProvider(adapterresolver.ProviderCodex)
	if codexAuth == nil {
		codexAuth = adaptercodex.NewAuthManager(
			cfg.Codex.AuthFile,
			adaptercodex.AuthManagerOptions{
				HTTPClient: s.httpClient,
				Log: slogger.WithConcern(
					log.With("subcomponent", "codex_auth"),
					slogger.ConcernAdapterProviderCodex,
				),
				Now:        nil,
				RefreshURL: "",
			},
		)
	}

	inputs := adapterprovider.Deps{
		Config: cfg,
		Auth:   codexAuth,
		Logger: slogger.WithConcern(
			log.With("subcomponent", "codex_provider"),
			slogger.ConcernAdapterProviderCodex,
		),
		HTTPClient: s.httpClient,
		Telemetry:  nil,
		Now:        nil,
	}
	dispatch := providerDispatch{
		chat:     s.dispatchCodexProvider,
		classify: codexProviderAdapterError,
		path:     "direct",
	}
	if cfg.Codex.ResolvedTransport() == config.AdapterTransportCLI {
		driver, err := adaptercodex.NewCLIDriver(inputs, s.cliSupervisor, s.cliGroup)
		if err != nil {
			s.log.WarnContext(ctx, "adapter.codex.cli_register_failed", "err", err)
			return fmt.Errorf("register Codex CLI driver: %w", err)
		}

		s.registerBackend(ctx, driver, dispatch)

		return nil
	}

	backend := &adaptercodex.TrackedProvider{
		Provider: adaptercodex.NewProvider(
			inputs,
			codexProviderOptionsWithRegistry(wsReg, policies, deps.CaptureStore),
		),
		Track:       s.codexEgressContext,
		TrackNative: s.codexRawResponsesEgressContext,
		Splitter:    func() adaptercodex.CompactionSplitter { return s.deps.RawResponsesCompaction },
		Recovery:    s.compactionV2,
	}
	s.registerBackend(ctx, backend, dispatch)

	return nil
}

func (s *Server) registerBackend(
	ctx context.Context,
	backend adapterprovider.Provider,
	dispatch providerDispatch,
) {
	transport := config.AdapterTransportUpstream
	if driver, ok := backend.(clitransport.Driver); ok {
		transport = config.AdapterTransportCLI
		dispatch.path = string(transport)
		s.cliGroup.AddHookBefore(
			livetrack.PhaseWorkers,
			"adapter.cli."+driver.ID().String(),
			driver.Close,
		)
	}

	s.providerRegistry.RegisterRoute(backend, dispatch)
	s.log.InfoContext(
		ctx,
		"adapter.provider_registry.registered",
		"provider",
		backend.ID().String(),
		"transport",
		string(transport),
		"registered_count",
		len(s.providerRegistry.IDs()),
	)
}

func (s *Server) cliCapabilitiesFor(
	provider adapterresolver.ProviderID,
) *adaptercompat.CLICapabilities {
	if s == nil || s.providerRegistry == nil {
		return nil
	}

	backend, err := s.providerRegistry.Lookup(provider)
	if err != nil {
		return nil
	}

	driver, ok := backend.(clitransport.Driver)
	if !ok {
		return nil
	}

	caps := driver.Capabilities()

	return &caps
}

var idLock sync.Mutex

func newRequestID() string {
	idLock.Lock()
	defer idLock.Unlock()
	var b [12]byte
	_, _ = rand.Read(b[:])

	return "chatcmpl-" + hex.EncodeToString(b[:])
}

func newExecutionID() string {
	return strings.Replace(newRequestID(), "chatcmpl-", "exec-", 1)
}

// writeJSON writes a pre-marshaled JSON body to the response writer
// with HTTP 200. Callers marshal their concrete typed response shape
// with [json.Marshal] and hand the resulting [json.RawMessage] in, so
// the wire-shape boundary stays anchored on each caller's concrete
// type rather than on a generic `any` constraint. Non-2xx responses
// go through the adapter error boundary, not this helper.
func writeJSON(w http.ResponseWriter, body json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		slog.Warn("adapter.write_json_failed", "concern", "adapter.http.errors", "err", err)
	}
}
