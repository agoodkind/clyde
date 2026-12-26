package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"goodkind.io/clyde/internal/adapter"
	"goodkind.io/clyde/internal/adapter/anthropic"
	adapterantigravity "goodkind.io/clyde/internal/adapter/antigravity"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/adapter/files"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/replay"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/agentgateaction"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/compactiondeclaration"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
	antigravityoauthcredentials "goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
	claudecompaction "goodkind.io/clyde/internal/providers/claude/compaction"
	claudemitm "goodkind.io/clyde/internal/providers/claude/mitmcontrib"
	codexcompaction "goodkind.io/clyde/internal/providers/codex/compaction"
	"goodkind.io/clyde/internal/reorientinject"
	"goodkind.io/clyde/internal/responsehook"
	"goodkind.io/clyde/internal/sentinelinject"
	"goodkind.io/clyde/internal/tokencount"
)

type runtimeServices struct {
	listener              net.Listener
	adapter               *adapter.Server
	adapterListener       net.Listener
	adapterCursorListener net.Listener
	adapterExtraListeners map[string]net.Listener
	// mitmProxies holds one running proxy per configured MITM listener,
	// keyed by listener id. mitmListeners holds the matching bound sockets
	// keyed by the same id; a "localhost" listener binds two loopback sockets
	// ([::1] and 127.0.0.1) served by the one proxy, so the slice has two
	// entries. captureStore is the single SQLite capture sink shared by the
	// adapter and every proxy; it is closed after both surfaces drain so the WAL
	// flushes before any new generation reopens it.
	mitmProxies      map[string]*mitm.Proxy
	mitmListeners    map[string][]net.Listener
	mitmPacketConns  map[string][]net.PacketConn
	captureStore     *capture.Store
	semantic         *conversationSemanticRuntime
	semanticSync     *conversationSemanticFreshness
	semanticBackends map[config.ConversationSemanticBackend]semanticBackendState
	// pprofListener is the optional loopback pprof socket. It is nil when pprof
	// is off. When set, it is inherited across reload like the adapter and MITM
	// listeners so the debug surface survives a hot reload with no bind gap.
	pprofListener net.Listener
	errors        chan error
	reloadMu      sync.Mutex
	reloadDrain   <-chan struct{}
	// configWatcher watches the config file and triggers an automatic reload
	// when it changes. It is nil when config auto-reload has not started.
	configWatcher *configWatcher
	group         *livetrack.Group
	// controlStorage closes semantic clients after the control server stops and
	// the workers in group exit. Rebind drains group while control still serves.
	controlStorage *livetrack.Group
	// stats owns the in-process provider activity and pricing state. The hot
	// apply path replaces its immutable pricing table after every fallible
	// component apply succeeds.
	stats        *providerStatsRecorder
	declarations *compactiondeclaration.Store
	// currentConfig holds the config the running generation is serving. The
	// in-process apply path compares against it to classify a change and
	// advances it after a successful hot apply.
	currentConfig atomic.Pointer[config.Config]
}

type inheritedRuntime struct {
	listeners   map[string]net.Listener
	packetConns map[string]net.PacketConn
	ready       *os.File
}

type mitmSocketPlan[Socket io.Closer] struct {
	inherited   func(string) (Socket, bool)
	address     func(Socket) string
	listen      func(context.Context, string) (Socket, error)
	label       string
	failedEvent string
}

var errMITMListenerRestartRequired = errors.New("full daemon restart required")

func startRuntime(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	stats *providerStatsRecorder,
	inherited inheritedRuntime,
) (*runtimeServices, error) {
	listener, err := daemonListener(
		ctx,
		cfg.Daemon.GRPCAddress,
		inherited.listeners[listenerNameDaemon],
	)
	if err != nil {
		return nil, err
	}

	runtime := newRuntimeServices(listener, log, stats)
	runtime.currentConfig.Store(cfg)
	runtime.declarations = startCompactionDeclarations(runtime.group, clock.Now)
	if captureStoreRequired(cfg) {
		if err := startCaptureStore(ctx, cfg, log, runtime); err != nil {
			runtime.shutdown(context.WithoutCancel(ctx))
			return nil, err
		}
	}

	if cfg.MITM.EnabledDefault {
		if err := startMITM(ctx, cfg, log, runtime, inherited); err != nil {
			runtime.shutdown(context.WithoutCancel(ctx))
			return nil, err
		}
	} else if hasInheritedMITMListener(inherited) {
		runtime.shutdown(context.WithoutCancel(ctx))

		return nil, fmt.Errorf(
			"mitm listener inherited but mitm is disabled; full daemon restart required",
		)
	}

	if cfg.Adapter.Enabled {
		server, adapterListener, adapterCursorListener, adapterExtraListeners, err := startAdapter(
			ctx,
			cfg,
			log,
			stats,
			runtime.captureStore,
			runtime.group,
			runtime.errors,
			inherited.listeners,
		)
		if err != nil {
			runtime.shutdown(context.WithoutCancel(ctx))
			return nil, err
		}

		runtime.adapter = server
		runtime.adapterListener = adapterListener
		runtime.adapterCursorListener = adapterCursorListener
		runtime.adapterExtraListeners = adapterExtraListeners
		runtime.addAdapterLifecycleHooks(server)
	} else if hasInheritedAdapterListener(inherited) {
		runtime.shutdown(context.WithoutCancel(ctx))

		return nil, fmt.Errorf(
			"adapter listener inherited but adapter is disabled; full daemon restart required",
		)
	}

	if pprofAddr := resolvePProfAddr(cfg.Debug.PProfAddr); pprofAddr != "" {
		listener, err := startPProf(ctx, log, pprofAddr, inherited.listeners[listenerNamePProf])
		if err != nil {
			runtime.shutdown(context.WithoutCancel(ctx))
			return nil, err
		}

		runtime.pprofListener = listener
	} else if inherited.listeners[listenerNamePProf] != nil {
		runtime.shutdown(context.WithoutCancel(ctx))

		return nil, fmt.Errorf(
			"pprof listener inherited but pprof is disabled; full daemon restart required",
		)
	}

	runtime.startSemanticBackends(ctx, cfg, log)

	return runtime, nil
}

func newRuntimeServices(
	listener net.Listener,
	log *slog.Logger,
	stats *providerStatsRecorder,
) *runtimeServices {
	return &runtimeServices{
		listener:              listener,
		adapter:               nil,
		adapterListener:       nil,
		adapterCursorListener: nil,
		adapterExtraListeners: map[string]net.Listener{},
		mitmProxies:           map[string]*mitm.Proxy{},
		mitmListeners:         map[string][]net.Listener{},
		mitmPacketConns:       map[string][]net.PacketConn{},
		captureStore:          nil,
		semantic:              nil,
		semanticSync:          nil,
		semanticBackends:      nil,
		pprofListener:         nil,
		errors:                make(chan error, 3),
		reloadMu:              sync.Mutex{},
		reloadDrain:           nil,
		configWatcher:         nil,
		group:                 newLifecycleGroup(log),
		controlStorage:        newLifecycleGroup(log),
		stats:                 stats,
		declarations:          nil,
		currentConfig:         atomic.Pointer[config.Config]{},
	}
}

func startCompactionDeclarations(
	group *livetrack.Group,
	now func() time.Time,
) *compactiondeclaration.Store {
	store := compactiondeclaration.New(now)
	group.AddHookBefore(
		livetrack.PhaseIngress,
		"compaction_declarations.close",
		func(context.Context) error {
			return store.Close()
		},
	)
	mitm.RegisterProvider(claudemitm.NewProvider(store))

	return store
}

func captureStoreRequired(cfg *config.Config) bool {
	return cfg.MITM.EnabledDefault || cfg.Adapter.Enabled
}

func startCaptureStore(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	runtime *runtimeServices,
) error {
	store, err := openMITMCaptureStore(ctx, cfg, log)
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.capture_store_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"db_path",
			cfg.MITM.CaptureStore.DBPath,
			"err",
			err,
		)

		return err
	}

	runtime.captureStore = store
	runtime.addCaptureStoreCloseHook(store)

	return nil
}

// startMITM starts one proxy per configured listener against the shared store.
// On failure the caller drains the proxies and store already started.
func startMITM(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	runtime *runtimeServices,
	inherited inheritedRuntime,
) error {
	for id, listenerCfg := range cfg.MITM.Listeners {
		listenerCfg.ID = id
		if err := startMITMListener(ctx, cfg, log, runtime, listenerCfg, inherited); err != nil {
			return err
		}
	}

	return nil
}

// startMITMListener binds (or validates the inherited FDs for) every loopback
// socket of one MITM listener, constructs the single proxy that serves them all
// against the shared capture store tagged with the listener id, starts serving,
// closeMITMSockets closes any TCP listeners and UDP packet connections a
// partially-started MITM listener bound before an error aborted startup.
func closeMITMSockets(sockets []net.Listener, packetConns []net.PacketConn) {
	for _, socket := range sockets {
		_ = socket.Close()
	}

	for _, conn := range packetConns {
		_ = conn.Close()
	}
}

// bindMITMStreamListeners binds (or adopts inherited) TCP listeners for every
// address the listener id expands to. It closes any it bound before returning
// an error, so the caller never leaks a half-bound set.
func bindMITMStreamListeners(
	ctx context.Context,
	log *slog.Logger,
	listenerCfg config.MITMListenerConfig,
	addrs []string,
	inherited inheritedRuntime,
) ([]net.Listener, error) {
	listenConfig := net.ListenConfig{}

	return bindMITMSockets(
		ctx,
		log,
		listenerCfg.ID,
		addrs,
		mitmSocketPlan[net.Listener]{
			inherited: func(address string) (net.Listener, bool) {
				socket := inherited.listeners[mitmSocketKey(listenerCfg.ID, address)]
				return socket, socket != nil
			},
			address: func(socket net.Listener) string { return socket.Addr().String() },
			listen: func(ctx context.Context, address string) (net.Listener, error) {
				return listenConfig.Listen(ctx, "tcp", address)
			},
			label:       "mitm",
			failedEvent: "daemon.mitm.listen_failed",
		},
	)
}

// bindMITMPacketConns binds (or adopts inherited) UDP packet connections for
// the same addresses, carrying HTTP/3 traffic on the listener id's port. It
// closes any it bound before returning an error.
func bindMITMPacketConns(
	ctx context.Context,
	log *slog.Logger,
	listenerCfg config.MITMListenerConfig,
	addrs []string,
	inherited inheritedRuntime,
) ([]net.PacketConn, error) {
	listenConfig := net.ListenConfig{}

	return bindMITMSockets(
		ctx,
		log,
		listenerCfg.ID,
		addrs,
		mitmSocketPlan[net.PacketConn]{
			inherited: func(address string) (net.PacketConn, bool) {
				socket := inherited.packetConns[mitmUDPSocketKey(listenerCfg.ID, address)]
				return socket, socket != nil
			},
			address: func(socket net.PacketConn) string { return socket.LocalAddr().String() },
			listen: func(ctx context.Context, address string) (net.PacketConn, error) {
				return listenConfig.ListenPacket(ctx, "udp", address)
			},
			label:       "mitm udp",
			failedEvent: "daemon.mitm.quic_listen_failed",
		},
	)
}

// bindMITMSockets validates inherited addresses and closes accumulated sockets
// when a later address fails. TCP and UDP use the same ownership rules.
func bindMITMSockets[Socket io.Closer](
	ctx context.Context,
	log *slog.Logger,
	listenerID string,
	addresses []string,
	plan mitmSocketPlan[Socket],
) ([]Socket, error) {
	sockets := make([]Socket, 0, len(addresses))
	closeSockets := func() {
		for _, socket := range sockets {
			_ = socket.Close()
		}
	}

	for _, address := range addresses {
		if existing, ok := plan.inherited(address); ok {
			if got := plan.address(existing); got != address {
				closeSockets()

				return nil, fmt.Errorf(
					"%s listener %q inherited address %s does not match config %s; %w",
					plan.label,
					listenerID,
					got,
					address,
					errMITMListenerRestartRequired,
				)
			}

			sockets = append(sockets, existing)
			continue
		}

		socket, err := plan.listen(ctx, address)
		if err != nil {
			closeSockets()
			log.WarnContext(
				ctx,
				plan.failedEvent,
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"listener_id",
				listenerID,
				"addr",
				address,
				"err",
				err,
			)

			return nil, fmt.Errorf(
				"%s listen %s for listener %q: %w",
				plan.label,
				address,
				listenerID,
				err,
			)
		}

		sockets = append(sockets, socket)
	}

	return sockets, nil
}

type mitmHookRegistration struct {
	enabled bool
	hook    mitm.RequestResponseHook
}

// mitmRequestResponseHooks returns each configured hook in selection order.
// Reorientation precedes agent-gate, and compaction matches stop selection.
func mitmRequestResponseHooks(cfg *config.Config) []mitm.RequestResponseHook {
	mitmCfg := cfg.MITM
	sentinel := strings.TrimSpace(mitmCfg.Sentinel)
	actualUserSentinel := strings.TrimSpace(mitmCfg.ActualUserSentinel)
	command := strings.TrimSpace(mitmCfg.AgentGateCommand)
	registrations := []mitmHookRegistration{
		{
			enabled: sentinel != "" || actualUserSentinel != "",
			hook:    sentinelinject.New(sentinel, actualUserSentinel),
		},
		{
			enabled: mitmCfg.ReorientSummaryInjection,
			hook: reorientinject.New(
				claudecompaction.NewProvider(),
				reorientinject.Settings{
					DefaultBudget:    mitmCfg.ReorientInjectMaxTokens,
					DefaultContent:   compactionContent(mitmCfg.ReorientInjectContent),
					MaxRetainedBytes: 0,
					InstructionsFile: mitmCfg.ReorientInjectInstructionsFile,
					Counter:          compactionCounter(cfg),
				},
			),
		},
		{
			enabled: command != "",
			hook:    responsehook.New(agentgateaction.New(command)),
		},
	}

	hooks := make([]mitm.RequestResponseHook, 0, len(registrations))
	for _, registration := range registrations {
		if registration.enabled {
			hooks = append(hooks, registration.hook)
		}
	}

	return hooks
}

// compactionContent resolves reorient_inject_content. The empty list keeps
// every kind. An invalid list is logged and also keeps every kind.
func compactionContent(selectors []string) conversation.ContentKindSet {
	if len(selectors) == 0 {
		return conversation.NewContentKindSet()
	}

	selected, err := conversation.ResolveContentKinds(selectors)
	if err != nil {
		slog.Warn(
			"daemon.reorient_inject.content_invalid",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"reorient_inject_content",
			selectors,
			"err",
			err,
		)

		return conversation.NewContentKindSet()
	}

	return selected
}

// codexCompactionSplitter builds the native Codex compaction split from the
// same reorient settings the Claude hook reads. A disabled injection returns
// nil, and the adapter then forwards every compaction unchanged.
func codexCompactionSplitter(cfg *config.Config) adaptercodex.CompactionSplitter {
	if !cfg.MITM.ReorientSummaryInjection {
		return nil
	}

	return codexcompaction.NewSplitter(reorientinject.Settings{
		DefaultBudget:    cfg.MITM.ReorientInjectMaxTokens,
		DefaultContent:   compactionContent(cfg.MITM.ReorientInjectContent),
		MaxRetainedBytes: adaptercodex.MaxCompactionInjectionBytes,
		InstructionsFile: cfg.MITM.ReorientInjectInstructionsFile,
		Counter:          compactionCounter(cfg),
	})
}

// compactionCounter returns the token counter clyde conversation export uses,
// under the same [export] settings.
//
// The local estimator answers alone. The exact count endpoint is a network call
// on the request path, and every compaction would wait on it.
func compactionCounter(cfg *config.Config) tokencount.Counter {
	settings := tokencount.Settings{
		SafetyFactor:  cfg.Export.TokenSafetyFactor,
		CharsPerToken: cfg.Export.HeuristicCharsPerToken,
	}

	return tokencount.LocalCounter(tokencount.FamilyClaude, "", settings)
}

func startMITMListener(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	runtime *runtimeServices,
	listenerCfg config.MITMListenerConfig,
	inherited inheritedRuntime,
) error {
	addrs := mitmBindAddrs(listenerCfg.Host, listenerCfg.Port)
	sockets, err := bindMITMStreamListeners(ctx, log, listenerCfg, addrs, inherited)
	if err != nil {
		return err
	}

	packetConns, err := bindMITMPacketConns(ctx, log, listenerCfg, addrs, inherited)
	if err != nil {
		closeMITMSockets(sockets, nil)
		return err
	}

	proxy, err := mitm.NewProxy(
		cfg.MITM,
		cfg.Logging.Request,
		log,
		sockets,
		packetConns,
		runtime.captureStore,
		listenerCfg.ID,
		runtime.group,
	)
	if err != nil {
		closeMITMSockets(sockets, packetConns)
		log.WarnContext(
			ctx,
			"daemon.mitm.init_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"listener_id",
			listenerCfg.ID,
			"addrs",
			addrs,
			"err",
			err,
		)

		return fmt.Errorf("init mitm proxy for listener %q: %w", listenerCfg.ID, err)
	}

	proxy.SetRequestResponseHooks(mitmRequestResponseHooks(cfg))
	runtime.mitmProxies[listenerCfg.ID] = proxy
	runtime.mitmListeners[listenerCfg.ID] = sockets
	runtime.mitmPacketConns[listenerCfg.ID] = packetConns
	runtime.addMITMLifecycleHook(listenerCfg.ID, proxy)
	errCh := runtime.errors
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.ErrorContext(
					ctx,
					"daemon.mitm.serve_panic",
					"concern",
					"process.daemon.lifecycle",
					"component",
					"daemon",
					"listener_id",
					listenerCfg.ID,
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
			}
		}()
		if serveErr := proxy.Serve(ctx); serveErr != nil {
			errCh <- serveErr
		}
	}()
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.ErrorContext(
					ctx,
					"daemon.mitm.quic_serve_panic",
					"concern",
					"process.daemon.lifecycle",
					"component",
					"daemon",
					"listener_id",
					listenerCfg.ID,
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
			}
		}()
		if serveErr := proxy.ServeQUIC(ctx); serveErr != nil {
			errCh <- serveErr
		}
	}()
	log.InfoContext(
		ctx,
		"daemon.mitm.started",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"listener_id",
		listenerCfg.ID,
		"addrs",
		addrs,
	)

	return nil
}

// hasInheritedMITMListener reports whether any inherited listener key belongs to
// a MITM listener, used to reject a reload that disables MITM while a previous
// generation's MITM file descriptors are still being inherited.
func hasInheritedMITMListener(inherited inheritedRuntime) bool {
	for name := range inherited.listeners {
		if strings.HasPrefix(name, listenerNameMITMPrefix) {
			return true
		}
	}

	for name := range inherited.packetConns {
		if strings.HasPrefix(name, listenerNameMITMPrefix) {
			return true
		}
	}

	return false
}

func startAdapter(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	stats *providerStatsRecorder,
	store *capture.Store,
	group *livetrack.Group,
	errCh chan<- error,
	inheritedListeners map[string]net.Listener,
) (*adapter.Server, net.Listener, net.Listener, map[string]net.Listener, error) {
	dispatcher, err := newAuthDispatcherWithStateDir(cfg, log, config.DefaultStateDir())
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.adapter.port_logins_invalid",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return nil, nil, nil, nil, fmt.Errorf("adapter port logins: %w", err)
	}

	deps := adapter.Deps{
		ScratchDir:             ensureScratchDir,
		RequestEvents:          stats.record,
		RuntimeLogging:         adapter.NewRuntimeLogging(cfg.Logging),
		GetAuth:                authLookupFromDispatcher(dispatcher),
		AuthDispatcher:         dispatcher,
		RawResponsesCompaction: codexCompactionSplitter(cfg),
		CaptureStore:           store,
		ReplyStore:             replay.DefaultStore(),
		Files:                  files.DefaultStore(),
		Group:                  group,
	}
	server, err := adapter.New(ctx, cfg.Adapter, cfg.Logging, deps, log)
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.adapter.init_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return nil, nil, nil, nil, fmt.Errorf("adapter init: %w", err)
	}

	primary, cursor, extraListeners, listeners, err := bindAdapterListeners(
		ctx,
		log,
		server,
		inheritedListeners,
	)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.ErrorContext(
					ctx,
					"daemon.adapter.serve_panic",
					"concern",
					"process.daemon.lifecycle",
					"component",
					"daemon",
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
			}
		}()
		if serveErr := server.StartOnListeners(ctx, listeners...); serveErr != nil {
			errCh <- serveErr
		}
	}()
	startAdapterModelDiscovery(ctx, log, group, server)
	log.InfoContext(
		ctx,
		"daemon.adapter.started",
		"concern",
		"process.daemon.lifecycle",
		"component",
		"daemon",
		"addr",
		primary.Addr().String(),
		"extra_listeners",
		len(extraListeners),
	)

	return server, primary, cursor, extraListeners, nil
}

// bindOrInheritTCPListener returns the inherited listener when its address
// matches addr (reload reuses the open socket with no bind gap), rejecting a
// changed address with a restart-required error, and otherwise binds a fresh
// listener. label names the surface in the log event and error so each caller
// (adapter, adapter cursor, pprof) stays distinguishable.
func bindOrInheritTCPListener(
	ctx context.Context,
	log *slog.Logger,
	addr string,
	inherited net.Listener,
	label string,
) (net.Listener, error) {
	if inherited != nil {
		if got := inherited.Addr().String(); got != addr {
			return nil, fmt.Errorf(
				"%s inherited listener address %s does not match config %s; full daemon restart required",
				label,
				got,
				addr,
			)
		}

		return inherited, nil
	}

	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(ctx, "tcp", addr)
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.listener.listen_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"surface",
			label,
			"addr",
			addr,
			"err",
			err,
		)

		return nil, fmt.Errorf("%s listen %s: %w", label, addr, err)
	}

	return listener, nil
}

// startPProf binds, or inherits across reload, the loopback pprof listener at
// addr and serves net/http/pprof on it in a recovered goroutine. Inheriting the
// open socket from the previous generation removes the rebind race where the
// draining worker still holds the port, so the debug surface stays reachable
// through a hot reload.
func startPProf(
	ctx context.Context,
	log *slog.Logger,
	addr string,
	inherited net.Listener,
) (net.Listener, error) {
	listener, err := bindOrInheritTCPListener(ctx, log, addr, inherited, listenerNamePProf)
	if err != nil {
		return nil, err
	}

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.ErrorContext(
					ctx,
					"daemon.debug.pprof_panic",
					"concern",
					"process.daemon.lifecycle",
					"component",
					"daemon",
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
			}
		}()
		servePProf(ctx, log, listener)
	}()

	return listener, nil
}

func getAuth(
	cfg *config.Config,
	log *slog.Logger,
) func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
	return getAuthWithStateDir(cfg, log, config.DefaultStateDir())
}

func getAuthWithStateDir(
	cfg *config.Config,
	log *slog.Logger,
	stateDir string,
) func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
	dispatcher, err := newAuthDispatcherWithStateDir(cfg, log, stateDir)
	if err != nil {
		return func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
			return nil
		}
	}

	return authLookupFromDispatcher(dispatcher)
}

func authLookupFromDispatcher(
	dispatcher *authprofile.Dispatcher,
) func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
	return func(provider adapterresolver.ProviderID) adapterprovider.AuthLookup {
		if dispatcher == nil {
			return nil
		}

		scoped := dispatcher.ProviderAuth(authprofile.ProviderKey(provider.String()))
		if scoped == nil {
			return nil
		}

		return scoped
	}
}

func newAuthDispatcherWithStateDir(
	cfg *config.Config,
	log *slog.Logger,
	stateDir string,
) (*authprofile.Dispatcher, error) {
	loaders := map[authprofile.ProviderKey]authprofile.ProfileLoader{
		authprofile.ProviderKey(adapterresolver.ProviderAnthropic): newAnthropicProfileLoader(
			cfg.Adapter.Anthropic.OAuth,
			stateDir,
		),
		authprofile.ProviderKey(adapterresolver.ProviderCodex): newCodexProfileLoader(
			cfg.Adapter.Codex.AuthFile,
			stateDir,
			log.With("component", "adapter", "subcomponent", "codex_auth"),
		),
	}
	if cfg.Adapter.Antigravity.Enabled {
		loaders[authprofile.ProviderKey(
			adapterresolver.ProviderAntigravity,
		)] = newAntigravityProfileLoader(cfg.Adapter.Antigravity, stateDir)
	}

	portLogins, err := buildPortLogins(cfg.Adapter, stateDir)
	if err != nil {
		log.Warn(
			"daemon.authprofile.port_logins_invalid",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return nil, err
	}

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders:    loaders,
		PortLogins: portLogins,
		Now:        nil,
	})
	if err != nil {
		log.Warn(
			"daemon.authprofile.dispatcher_init_failed",
			"concern",
			"process.daemon.lifecycle",
			"err",
			err,
		)

		return nil, fmt.Errorf("create authprofile dispatcher: %w", err)
	}

	return dispatcher, nil
}

func newAnthropicProfileLoader(
	oauthCfg config.AdapterOAuth,
	stateDir string,
) authprofile.ProfileLoader {
	return func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
		parsedProfile, err := authprofile.ParseProfileID(profile.String())
		if err != nil {
			slog.Warn(
				"daemon.anthropic.invalid_profile",
				"concern",
				"adapter.providers.anthropic.oauth",
				"profile",
				profile.String(),
				"err",
				err,
			)

			return nil, fmt.Errorf("parse Anthropic profile ID: %w", err)
		}

		manager, err := anthropic.NewProfileAuthManager(oauthCfg, stateDir, parsedProfile)
		if err != nil {
			slog.Warn(
				"daemon.anthropic.profile_init_failed",
				"concern",
				"adapter.providers.anthropic.oauth",
				"profile",
				parsedProfile.String(),
				"err",
				err,
			)

			return nil, fmt.Errorf("initialize Anthropic profile %q: %w", parsedProfile, err)
		}

		return manager, nil
	}
}

func newCodexProfileLoader(
	defaultAuthFile string,
	stateDir string,
	log *slog.Logger,
) authprofile.ProfileLoader {
	return func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
		parsedProfile, err := authprofile.ParseProfileID(profile.String())
		if err != nil {
			log.Warn(
				"daemon.codex.invalid_profile",
				"concern",
				"adapter.providers.codex.request",
				"profile",
				profile.String(),
				"err",
				err,
			)

			return nil, fmt.Errorf("parse Codex profile ID: %w", err)
		}

		manager, err := adaptercodex.NewProfileAuthManager(
			defaultAuthFile,
			stateDir,
			parsedProfile,
			adaptercodex.AuthManagerOptions{
				HTTPClient: nil,
				Log:        log,
				Now:        nil,
				RefreshURL: "",
			},
		)
		if err != nil {
			log.Warn(
				"daemon.codex.profile_init_failed",
				"concern",
				"adapter.providers.codex.request",
				"profile",
				parsedProfile.String(),
				"err",
				err,
			)

			return nil, fmt.Errorf("initialize Codex profile %q: %w", parsedProfile, err)
		}

		return manager, nil
	}
}

func newAntigravityProfileLoader(
	settings config.AdapterAntigravity,
	stateDir string,
) authprofile.ProfileLoader {
	return func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
		parsedProfile, err := authprofile.ParseProfileID(profile.String())
		if err != nil {
			slog.Warn(
				"daemon.antigravity.invalid_profile",
				"concern",
				"adapter.providers.antigravity.oauth",
				"profile",
				profile.String(),
				"err",
				err,
			)

			return nil, fmt.Errorf("parse Antigravity profile ID: %w", err)
		}

		manager, unavailable := resolveAntigravityAuth(settings, stateDir, parsedProfile)
		if unavailable != nil {
			return *unavailable, nil
		}

		return manager, nil
	}
}

func resolveAntigravityAuth(
	settings config.AdapterAntigravity,
	stateDir string,
	profile authprofile.ProfileID,
) (*adapterantigravity.AuthManager, *unavailableProviderAuth) {
	manager, err := newAntigravityAuthWithStateDir(settings, stateDir, profile)
	if err != nil {
		// Retain the failing auth source so requests report the setup error
		// instead of retrying broken static configuration.
		return nil, &unavailableProviderAuth{err: err}
	}

	return manager, nil
}

func newAntigravityAuthWithStateDir(
	settings config.AdapterAntigravity,
	stateDir string,
	profile authprofile.ProfileID,
) (*adapterantigravity.AuthManager, error) {
	clientID, secret, err := settings.ResolveOAuthClient()
	if err != nil {
		slog.Warn(
			"daemon.antigravity.auth_settings_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve Antigravity OAuth client settings: %w", err)
	}

	source, err := antigravityoauthcredentials.NewSourceWithOptions(
		antigravityoauthcredentials.SourceOptions{
			ConfiguredFile: settings.CredentialsFile,
			Platform:       "",
			StateDir:       stateDir,
			ClientID:       clientID,
			Profile:        profile,
		},
	)
	if err != nil {
		slog.Warn(
			"daemon.antigravity.credential_source_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			err,
		)

		return nil, fmt.Errorf("initialize Antigravity credential source: %w", err)
	}

	return adapterantigravity.NewAuthManager(
		source,
		adapterantigravity.AuthManagerOptions{
			HTTPClient:   nil,
			ClientID:     clientID,
			ClientSecret: secret,
			Endpoint:     "",
			Now:          nil,
		},
	), nil
}

type unavailableProviderAuth struct {
	err error
}

func (auth unavailableProviderAuth) Token(context.Context) (string, error) {
	return "", auth.err
}

func (auth unavailableProviderAuth) ForceRefresh(context.Context) (string, error) {
	return "", auth.err
}

// cancelConfigWatcher cancels the config watcher loop without waiting. It is
// nil-safe and used by reload and rebind, where the watcher may be the in-flight
// caller and a blocking drain would deadlock.
func (r *runtimeServices) cancelConfigWatcher() {
	if r == nil || r.configWatcher == nil {
		return
	}

	r.configWatcher.cancelLoop()
}

// shutdown stops the daemon generation through the lifecycle group. It cancels
// the config watcher loop first (non-blocking, so a watcher that is itself the
// caller cannot deadlock), closes the daemon and pprof listeners (which are not
// registries), then runs the group's ordered Quiesce at the shutdown budget.
// Quiesce drains every attached registry and runs the registered hooks
// (keepalives-off, HTTP server shutdowns, SQLite store closes), so the adapter,
// MITM proxies, and the capture store are torn down in phase order with the
// store closed last. Safe on a partially started runtime: only the registries
// and hooks that were attached run.
func (r *runtimeServices) shutdown(parent context.Context) {
	if r == nil {
		return
	}

	r.cancelConfigWatcher()
	if r.listener != nil {
		_ = r.listener.Close()
	}

	if r.pprofListener != nil {
		_ = r.pprofListener.Close()
	}

	if r.group != nil {
		r.group.Quiesce(parent, "shutdown", budgetShutdown)
	}

	if r.controlStorage != nil {
		r.controlStorage.Quiesce(parent, "shutdown", budgetShutdown)
	}
}
