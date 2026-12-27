package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"syscall"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm/capture"
)

// ListenerMode selects the service for a foreground listener.
type ListenerMode string

const (
	oneOffHost = "localhost"
	// ListenerMITM starts a local forward proxy.
	ListenerMITM ListenerMode = "mitm"
	// ListenerAdapter starts the API adapter.
	ListenerAdapter ListenerMode = "adapter"
)

var (
	errUnknownListener = errors.New("unknown listener")
	errUnknownMode     = errors.New("unknown listener mode")
	errListenerAddress = errors.New("expected a local TCP address")
)

// ListenerOptions configures a single run in a private directory.
type ListenerOptions struct {
	Mode      ListenerMode
	Name      string
	Port      int
	Cursor    bool
	Hooks     bool
	Dir       string
	Ready     func(address, database string)
	Committed func(capture.Summary)
}

// RunListener serves a local endpoint until cancellation or a server error.
//
// The caller can remove the private directory after RunListener returns.
// Ready reports the local address and the database that accepts exchanges.
//
//	localhost:52147
//	/tmp/clyde-listen-123/capture.db
func RunListener(
	ctx context.Context,
	cfg *config.Config,
	opts ListenerOptions,
	log *slog.Logger,
) error {
	sockets, err := opts.bind(ctx, log)
	if err != nil {
		return err
	}
	defer closeMITMSockets(sockets.streams, sockets.packets)

	opts.Port = sockets.port
	local := *cfg
	if err := opts.configure(&local); err != nil {
		return err
	}

	runtime := newRuntimeServices(nil, log, nil)
	defer runtime.shutdown(context.WithoutCancel(ctx))
	var storeConfig capture.Config
	storeConfig.Dir = opts.Dir
	storeConfig.MaxBodyBytes = local.MITM.CaptureStore.MaxBodyBytes
	storeConfig.RedactionDisabled = !local.MITM.CaptureStore.RedactionEnabled()
	store, err := capture.OpenOneOff(ctx, storeConfig, log, opts.Committed)
	if err != nil {
		log.ErrorContext(ctx, "listener.capture.open_failed", "path", opts.Dir, "err", err)

		return fmt.Errorf("open listener capture in %s: %w", opts.Dir, err)
	}

	runtime.captureStore = store
	runtime.addCaptureStoreCloseHook(store)
	if err := store.StartWriter(ctx); err != nil {
		log.ErrorContext(ctx, "listener.capture.start_failed", "path", opts.Dir, "err", err)

		return fmt.Errorf("start listener capture in %s: %w", opts.Dir, err)
	}

	if opts.Mode == ListenerAdapter {
		return opts.serveAdapter(ctx, &local, log, runtime, sockets.streams)
	}

	runtime.declarations = startCompactionDeclarations(runtime.group, clock.Now)
	if err := startMITMListener(
		ctx,
		&local,
		log,
		runtime,
		local.MITM.Listeners[opts.Name],
		sockets.inherited(opts.Name),
	); err != nil {
		return err
	}

	opts.ready(store)
	select {
	case <-ctx.Done():
		return nil
	case err := <-runtime.errors:
		log.ErrorContext(ctx, "listener.mitm.failed", "port", opts.Port, "err", err)

		return fmt.Errorf("serve MITM listener: %w", err)
	}
}

func (opts *ListenerOptions) ready(store *capture.Store) {
	opts.Ready(net.JoinHostPort(oneOffHost, strconv.Itoa(opts.Port)), store.CurrentSegmentPath())
}

func (opts *ListenerOptions) configure(cfg *config.Config) error {
	cfg.MITM.CaptureDir = opts.Dir
	cfg.MITM.CaptureStore.DBPath = ""
	switch opts.Mode {
	case ListenerMITM:
		if opts.Name == "" {
			opts.Name = "oneoff"
		} else if _, found := cfg.MITM.Listeners[opts.Name]; !found {
			slog.Warn("listener.unknown", "mode", opts.Mode, "err", errUnknownListener)

			return fmt.Errorf(
				"%w %q, specify a configured MITM listener ID or omit the name",
				errUnknownListener,
				opts.Name,
			)
		}

		cfg.MITM.EnabledDefault = true
		cfg.MITM.Listeners = map[string]config.MITMListenerConfig{
			opts.Name: {ID: opts.Name, Host: oneOffHost, Port: opts.Port},
		}
		if !opts.Hooks {
			cfg.MITM.AgentGateCommand = ""
			cfg.MITM.Sentinel = ""
			cfg.MITM.ActualUserSentinel = ""
			cfg.MITM.ReorientSummaryInjection = false
		}
	case ListenerAdapter:
		adapter := &cfg.Adapter
		adapter.Enabled = true
		adapter.CaptureIngress = true
		adapter.Host = oneOffHost
		adapter.Port = opts.Port
		adapter.CursorIngressPort = 0
		if opts.Cursor {
			adapter.CursorIngressPort = opts.Port
		}

		if opts.Name == "" {
			adapter.Listeners = nil

			return nil
		}

		listener, found := adapter.Listeners[opts.Name]
		if !found {
			slog.Warn("listener.unknown", "mode", opts.Mode, "err", errUnknownListener)

			return fmt.Errorf(
				"%w %q, specify a configured adapter name or omit the name",
				errUnknownListener,
				opts.Name,
			)
		}

		listener.Port = opts.Port
		adapter.Listeners = map[string]config.AdapterListenerConfig{opts.Name: listener}
	default:
		slog.Warn("listener.invalid_mode", "mode", opts.Mode, "err", errUnknownMode)

		return fmt.Errorf("%w %q", errUnknownMode, opts.Mode)
	}

	return nil
}

func (opts *ListenerOptions) serveAdapter(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	runtime *runtimeServices,
	sockets []net.Listener,
) error {
	dispatcher, err := newAuthDispatcherWithStateDir(cfg, log, config.DefaultStateDir())
	if err != nil {
		log.ErrorContext(ctx, "listener.logins.failed", "port", opts.Port, "err", err)

		return fmt.Errorf("configure listener logins: %w", err)
	}

	server, err := initAdapter(ctx, cfg, log, nil, runtime.captureStore, runtime.group, dispatcher)
	if err != nil {
		return err
	}

	runtime.addAdapterLifecycleHooks(server)
	opts.ready(runtime.captureStore)
	if err := server.StartOnListeners(ctx, sockets...); err != nil {
		log.ErrorContext(ctx, "listener.adapter.failed", "port", opts.Port, "err", err)

		return fmt.Errorf("serve adapter listener: %w", err)
	}

	return nil
}

type listenerSockets struct {
	port    int
	streams []net.Listener
	packets []net.PacketConn
}

func (s listenerSockets) inherited(listenerID string) inheritedRuntime {
	bound := inheritedRuntime{
		listeners:   make(map[string]net.Listener),
		packetConns: make(map[string]net.PacketConn),
		ready:       nil,
	}

	for _, socket := range s.streams {
		bound.listeners[mitmSocketKey(listenerID, socket.Addr().String())] = socket
	}

	for _, packet := range s.packets {
		bound.packetConns[mitmUDPSocketKey(listenerID, packet.LocalAddr().String())] = packet
	}

	return bound
}

// An ephemeral TCP port can already be in use on another loopback address
// or by UDP. Retry only automatic selection and retain all successful binds.
func (opts *ListenerOptions) bind(ctx context.Context, log *slog.Logger) (listenerSockets, error) {
	const maxAttempts = 16

	for attempt := 1; ; attempt++ {
		sockets, err := opts.bindOnce(ctx, log)
		if err == nil {
			return sockets, nil
		}

		closeMITMSockets(sockets.streams, sockets.packets)
		if opts.Port != 0 || !errors.Is(err, syscall.EADDRINUSE) || attempt == maxAttempts {
			log.WarnContext(ctx, "listener.bind_failed", "port", opts.Port, "err", err)

			return listenerSockets{}, fmt.Errorf("bind %s listener: %w", opts.Mode, err)
		}

		log.DebugContext(
			ctx,
			"listener.port_in_use",
			"port",
			sockets.port,
			"attempt",
			attempt,
			"err",
			err,
		)
	}
}

func (opts *ListenerOptions) bindOnce(
	ctx context.Context,
	log *slog.Logger,
) (listenerSockets, error) {
	var sockets listenerSockets
	addresses := mitmBindAddrs(oneOffHost, opts.Port)

	for index := range addresses {
		stream, err := bindOrInheritTCPListener(ctx, log, addresses[index], nil, string(opts.Mode))
		if err != nil {
			return sockets, err
		}

		sockets.streams = append(sockets.streams, stream)
		if index == 0 {
			addr, ok := stream.Addr().(*net.TCPAddr)
			if !ok {
				return sockets, errListenerAddress
			}

			sockets.port = addr.Port
			addresses = mitmBindAddrs(oneOffHost, sockets.port)
		}
	}

	if opts.Mode == ListenerMITM {
		var inherited inheritedRuntime
		var err error
		listener := config.MITMListenerConfig{ID: opts.Name, Host: oneOffHost, Port: sockets.port}
		sockets.packets, err = bindMITMPacketConns(ctx, log, listener, addresses, inherited)
		if err != nil {
			return sockets, err
		}
	}

	return sockets, nil
}
