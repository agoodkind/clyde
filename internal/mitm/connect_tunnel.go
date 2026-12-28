package mitm

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/gklog/trace"
)

// handleConnect implements RFC 7230 section 4.3.6 HTTP CONNECT
// tunneling. Clients like codex-cli reach wss://chatgpt.com through
// the proxy by issuing CONNECT chatgpt.com:443 and then speaking
// TLS+websocket on the resulting stream. Without this handler the
// default mux returns 404 and the client cannot establish the
// upstream connection.
//
// TLS CONNECT hosts terminate inside Clyde with a generated leaf
// certificate, then route the decoded HTTP request through the
// provider capture path. Non-TLS CONNECT hosts keep opaque tunnel
// mode and forward bytes without payload capture.
func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	var spanErr error
	defer trace.Op(r.Context(), "mitm.connect.tunnel")(&spanErr)
	started := clock.Now()
	target := strings.TrimSpace(r.RequestURI)
	if target == "" {
		target = strings.TrimSpace(r.Host)
	}

	if target == "" {
		http.Error(w, "missing CONNECT target", http.StatusBadRequest)
		return
	}

	cleanTarget, connectHost, err := cleanConnectTarget(target)
	if err != nil {
		http.Error(w, "invalid CONNECT target: "+target, http.StatusBadRequest)
		return
	}

	if provider, claim, ok := providerForConnect(cleanTarget); ok {
		p.handleProviderTLSConnect(r.Context(), w, cleanTarget, claim.Host, provider, started)
		return
	}

	p.handleUnclaimedConnect(r.Context(), w, cleanTarget, connectHost, started)
}

func (p *Proxy) handleUnclaimedConnect(
	ctx context.Context,
	w http.ResponseWriter,
	cleanTarget string,
	connectHost string,
	started time.Time,
) {
	ctx = context.WithoutCancel(ctx)
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, bufrw, err := hijacker.Hijack()
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.connect.hijack_failed",
			"concern",
			"providers.mitm.errors",
			"target",
			cleanTarget,
			"err",
			err,
		)

		return
	}

	defer func() { _ = clientConn.Close() }()

	// Tell the client the tunnel is established. The client will
	// follow with TLS handshake + websocket frames.
	if _, err := bufrw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.connect.write_established_failed",
			"concern",
			"providers.mitm.errors",
			"err",
			err,
		)

		return
	}

	if err := bufrw.Flush(); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.connect.flush_failed",
			"concern",
			"providers.mitm.errors",
			"err",
			err,
		)

		return
	}

	start, ok := p.classifyUnclaimedConnectStart(ctx, clientConn, cleanTarget)
	if !ok {
		return
	}

	if start.interceptTLS {
		p.interceptHijackedConnectTLS(
			ctx,
			clientConn,
			start.clientPrefix,
			cleanTarget,
			connectHost,
			unclaimedProvider{},
			started,
		)

		return
	}

	p.spliceHijackedConnect(
		ctx,
		clientConn,
		start.upstream,
		start.clientPrefix,
		start.upstreamPrefix,
		cleanTarget,
		connectHost,
		started,
	)
}

func (p *Proxy) spliceHijackedConnect(
	ctx context.Context,
	clientConn net.Conn,
	upstream net.Conn,
	clientPrefix []byte,
	upstreamPrefix []byte,
	cleanTarget string,
	connectHost string,
	started time.Time,
) {
	defer func() { _ = upstream.Close() }()

	closer := newTunnelCloser(&connCloser{conn: clientConn}, &connCloser{conn: upstream})
	sess, err := p.Tunnels.Register(
		ctx,
		"mitm.connect",
		TunnelMeta{
			ConnectHost:   connectHost,
			UpstreamAddr:  cleanTarget,
			CaptureFile:   "",
			KeepaliveSeen: false,
		},
		closer,
	)
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.connect.register_rejected",
			"concern",
			"providers.mitm.errors",
			"target",
			cleanTarget,
			"err",
			err,
		)

		return
	}
	defer p.Tunnels.Release(ctx, sess, "mitm.connect.tunnel_closed")

	p.log.DebugContext(
		ctx,
		"mitm.connect.tunnel_open",
		"concern",
		"providers.mitm.wire",
		"target",
		cleanTarget,
		"host",
		connectHost,
	)
	client := clientConn
	if len(clientPrefix) > 0 {
		client = &prefixConn{Conn: clientConn, prefix: clientPrefix}
	}

	upstreamSide := upstream
	if len(upstreamPrefix) > 0 {
		upstreamSide = &prefixConn{Conn: upstream, prefix: upstreamPrefix}
	}

	bytesUp, bytesDown := spliceConnections(client, upstreamSide, sess)
	p.log.DebugContext(
		ctx,
		"mitm.connect.tunnel_closed",
		"concern",
		"providers.mitm.wire",
		"target",
		cleanTarget,
		"host",
		connectHost,
		"duration_ms",
		clock.Since(started).Milliseconds(),
		"bytes_up",
		bytesUp,
		"bytes_down",
		bytesDown,
	)
}

func cleanConnectTarget(target string) (string, string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil {
		slog.Warn(
			"mitm.connect.split_target_failed",
			"concern",
			"providers.mitm.errors",
			"target",
			target,
			"err",
			err,
		)

		return "", "", fmt.Errorf("split CONNECT target: %w", err)
	}

	if strings.TrimSpace(host) == "" {
		return "", "", fmt.Errorf("missing CONNECT host")
	}

	if strings.ContainsRune(host, 0) || strings.ContainsRune(port, 0) {
		return "", "", fmt.Errorf("CONNECT target contains NUL")
	}

	portNumber, err := strconv.Atoi(port)
	if err != nil {
		return "", "", fmt.Errorf("parse CONNECT port: %w", err)
	}

	if portNumber <= 0 || portNumber > 65535 {
		return "", "", fmt.Errorf("CONNECT port out of range")
	}

	return net.JoinHostPort(host, strconv.Itoa(portNumber)), host, nil
}

// spliceConnections forwards bytes between two connections in both
// directions until one side closes. Returns the count of bytes that
// flowed in each direction.
//
// session, when non-nil, has its activity timestamp refreshed after
// each successful write in either direction so the daemon reload-drain
// idle-grace fast-path can tell a wedged keepalive tunnel from an
// actively streaming one. Snapshot-copied sessions or callers that do
// not register with livetrack may pass nil; the Touch is a no-op.
func spliceConnections(
	client net.Conn,
	upstream net.Conn,
	session *livetrack.Session[TunnelMeta],
) (bytesUp, bytesDown int64) {
	var wg sync.WaitGroup
	wg.Add(2)
	var upN, downN int64
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error(
					"mitm.connect.copy_up_panic",
					"concern",
					"providers.mitm.errors",
					"component",
					"mitm",
					"err",
					fmt.Errorf("panic: %v", recovered),
				)
			}
		}()
		defer wg.Done()
		n, _ := io.Copy(&touchOnWrite{w: upstream, touch: session.Touch}, client)
		upN = n
		// Half-close so the upstream's read returns EOF instead of
		// hanging when the client closes its write side.
		if cw, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error(
					"mitm.connect.copy_down_panic",
					"concern",
					"providers.mitm.errors",
					"component",
					"mitm",
					"err",
					fmt.Errorf("panic: %v", recovered),
				)
			}
		}()
		defer wg.Done()
		n, _ := io.Copy(&touchOnWrite{w: client, touch: session.Touch}, upstream)
		downN = n
		if cw, ok := client.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	wg.Wait()

	return upN, downN
}

// touchOnWrite wraps an [io.Writer] so a livetrack session activity
// timestamp refreshes after each successful chunk write. The touch
// fires only when n > 0 so a zero-byte write does not falsely extend
// an idle session past the drain grace window. The wrapper exists so
// spliceConnections can stay inside [io.Copy] without losing the
// per-chunk activity signal that the idle-grace drain fast-path
// consumes.
type touchOnWrite struct {
	w     io.Writer
	touch func()
}

func (t *touchOnWrite) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if n > 0 && t.touch != nil {
		t.touch()
	}

	if err != nil {
		return n, fmt.Errorf("touch-on-write: %w", err)
	}

	return n, nil
}

func (p *Proxy) handleProviderTLSConnect(
	ctx context.Context,
	w http.ResponseWriter,
	target string,
	host string,
	provider Provider,
	started time.Time,
) {
	// The sniff front-door (newSniffListener) now fronts every listener, so this
	// CONNECT arrives through a prefixConn. That changes how http.Server detects
	// the hijack and it cancels r.Context() sooner, which would abort the
	// terminated TLS handshake and the intercepted stream mid-flight. Break the
	// cancel chain the same way the plain-HTTP path does (CLYDE-324): keep
	// request-scoped values, drop cancellation. Drain still force-closes the
	// tunnel through the livetrack registry closer, not through ctx.
	ctx = context.WithoutCancel(ctx)
	providerID := provider.ID().String()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, bufrw, err := hijacker.Hijack()
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.hijack_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	defer func() { _ = clientConn.Close() }()

	if _, err := bufrw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.write_established_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	if err := bufrw.Flush(); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.flush_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	p.interceptHijackedConnectTLS(ctx, clientConn, nil, target, host, provider, started)
}

// interceptHijackedConnectTLS completes the server-side TLS handshake for a
// hijacked CONNECT stream and passes the terminated connection into the shared
// intercepted HTTP path.
func (p *Proxy) interceptHijackedConnectTLS(
	ctx context.Context,
	clientConn net.Conn,
	prefix []byte,
	target string,
	host string,
	provider Provider,
	started time.Time,
) {
	ctx = context.WithoutCancel(ctx)
	providerID := provider.ID().String()
	ca, err := p.mitmCA()
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.ca_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	leaf, err := ca.leafForHost(host)
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.leaf_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"host",
			host,
			"err",
			err,
		)

		return
	}

	tlsInput := clientConn
	if len(prefix) > 0 {
		tlsInput = &prefixConn{Conn: clientConn, prefix: append([]byte(nil), prefix...)}
	}

	tlsConn := tls.Server(
		tlsInput,
		&tls.Config{
			Certificates: []tls.Certificate{*leaf},
			MinVersion:   tls.VersionTLS12,
			GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
				p.log.DebugContext(
					ctx,
					"mitm.provider.connect.alpn_offer",
					"concern",
					"providers.mitm.wire",
					"provider",
					providerID,
					"target",
					target,
					"host",
					host,
					"protos",
					info.SupportedProtos,
				)
				nextProtos := mitmALPNProtocols(info.SupportedProtos)
				if len(nextProtos) == 0 {
					return nil, nil
				}

				return &tls.Config{
					Certificates: []tls.Certificate{*leaf},
					MinVersion:   tls.VersionTLS12,
					NextProtos:   nextProtos,
				}, nil
			},
		},
	)
	// ctx has no cancellation (CLYDE-324 above), and the tunnel is not yet
	// registered with livetrack, so drain cannot force-close a stalled
	// handshake. Bound it with a deadline so a client that opens the tunnel and
	// then stalls before or during the ClientHello cannot pin this goroutine and
	// its fd. Clear the deadline after a successful handshake.
	if err := clientConn.SetDeadline(clock.Now().Add(transparentSniffTimeout)); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.set_handshake_deadline_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	if err := tlsConn.HandshakeContext(ctx); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.client_tls_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"host",
			host,
			"err",
			err,
		)

		return
	}

	if err := clientConn.SetDeadline(time.Time{}); err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.clear_handshake_deadline_failed",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}

	p.serveInterceptedTLS(ctx, tlsConn, clientConn, target, host, provider, started)
}

// serveInterceptedTLS runs the post-handshake half of a terminated provider
// TLS session: it registers the tunnel with livetrack, branches to the h2 or
// h1 interception path by negotiated ALPN, and logs the intercept lifecycle.
// Both the CONNECT path and the transparent front-door share it. clientRaw is
// the underlying pre-TLS connection whose Close force-closes the client side
// during drain.
func (p *Proxy) serveInterceptedTLS(
	ctx context.Context,
	tlsConn *tls.Conn,
	clientRaw net.Conn,
	target string,
	host string,
	provider Provider,
	started time.Time,
) {
	providerID := provider.ID().String()
	closer := newTunnelCloser(&connCloser{conn: tlsConn}, &connCloser{conn: clientRaw})
	sess, err := p.Tunnels.Register(
		ctx,
		"mitm."+providerID+".tls",
		TunnelMeta{
			ConnectHost:   host,
			UpstreamAddr:  target,
			CaptureFile:   "",
			KeepaliveSeen: false,
		},
		closer,
	)
	if err != nil {
		p.log.WarnContext(
			ctx,
			"mitm.provider.connect.register_rejected",
			"concern",
			"providers.mitm.wire",
			"provider",
			providerID,
			"target",
			target,
			"err",
			err,
		)

		return
	}
	defer p.Tunnels.Release(ctx, sess, "mitm."+providerID+".tls.closed")
	p.log.DebugContext(
		ctx,
		"mitm.provider.connect.intercept_open",
		"concern",
		"providers.mitm.wire",
		"provider",
		providerID,
		"target",
		target,
		"host",
		host,
	)
	switch tlsConn.ConnectionState().NegotiatedProtocol {
	case http2.NextProtoTLS:
		p.serveProviderInterceptedHTTP2(ctx, tlsConn, target, host, provider, sess)
	default:
		p.serveProviderInterceptedHTTP1(ctx, tlsConn, target, host, provider, sess)
	}

	p.log.DebugContext(
		ctx,
		"mitm.provider.connect.intercept_closed",
		"concern",
		"providers.mitm.wire",
		"provider",
		providerID,
		"target",
		target,
		"host",
		host,
		"duration_ms",
		clock.Since(started).Milliseconds(),
	)
}

func mitmALPNProtocols(offered []string) []string {
	for _, protocol := range offered {
		if protocol == http2.NextProtoTLS || protocol == alpnProtocolHTTP1 {
			return []string{http2.NextProtoTLS, alpnProtocolHTTP1}
		}
	}

	return nil
}

func (p *Proxy) serveProviderInterceptedHTTP1(
	ctx context.Context,
	client *tls.Conn,
	target string,
	host string,
	provider Provider,
	parent *livetrack.Session[TunnelMeta],
) {
	providerID := provider.ID().String()
	reader := bufio.NewReader(client)
	writer := bufio.NewWriter(client)
	sink := &bufioProviderResponseSink{proxy: p, bufw: writer}
	stopWatcher := make(chan struct{})
	var activeRequests atomic.Int32
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				p.log.WarnContext(
					ctx,
					"mitm.provider.tls.drain_watcher_panicked",
					"concern",
					"providers.mitm.wire",
					"provider",
					providerID,
					"host",
					host,
					"panic",
					recovered,
				)
			}
		}()
		p.watchProviderTunnelDrain(ctx, client, host, providerID, &activeRequests, stopWatcher)
	}()
	defer close(stopWatcher)

	for {
		req, err := http.ReadRequest(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				p.log.DebugContext(
					ctx,
					"mitm.provider.http.read_request_failed",
					"concern",
					"providers.mitm.wire",
					"provider",
					providerID,
					"host",
					host,
					"err",
					err,
				)
			}

			return
		}

		// Reading a fresh request off the parent TLS session counts
		// as byte movement; refresh the parent's idle timestamp so
		// the daemon reload-drain idle-grace fast-path does not
		// evict a session that is actively serving requests through
		// a long-lived keepalive tunnel.
		parent.Touch()
		activeRequests.Add(1)
		// Register per-request session so the daemon's reload drain
		// sees in-flight cursor exchanges, not just the parent TLS
		// session. The closer terminates the underlying TLS conn so
		// force-close interrupts a hung intercepted request. The
		// parent linkage records the TLS session id so operators can
		// correlate request bursts back to their CONNECT tunnel.
		closer := newTunnelCloser(&connCloser{conn: client}, nil)
		reqSess, registerErr := p.Tunnels.Register(
			ctx,
			"mitm."+providerID+".http",
			TunnelMeta{
				ConnectHost:   host,
				UpstreamAddr:  target,
				CaptureFile:   "",
				KeepaliveSeen: false,
			},
			closer,
			livetrack.WithParent(parent),
		)
		if registerErr != nil {
			_ = req.Body.Close()
			if !errors.Is(registerErr, livetrack.ErrRegistryClosed) || parent == nil ||
				p.Tunnels.State() != livetrack.StateDraining {
				activeRequests.Add(-1)
				p.log.WarnContext(
					ctx,
					"mitm.provider.http.register_rejected",
					"concern",
					"providers.mitm.wire",
					"provider",
					providerID,
					"host",
					host,
					"err",
					registerErr,
				)

				return
			}

			activeRequests.Add(-1)
			p.log.DebugContext(
				ctx,
				"mitm.provider.http.request_rejected_reload_drain",
				"concern",
				"providers.mitm.wire",
				"provider",
				providerID,
				"host",
				host,
				"err",
				registerErr,
			)

			return
		}

		if err := p.handleProviderInterceptedRequest(
			ctx,
			client,
			reader,
			sink,
			req,
			target,
			host,
			provider,
			parent,
			reqSess,
		); err != nil {
			activeRequests.Add(-1)
			p.log.WarnContext(
				ctx,
				"mitm.provider.http.request_failed",
				"concern",
				"providers.mitm.wire",
				"provider",
				providerID,
				"host",
				host,
				"path",
				req.URL.Path,
				"err",
				err,
			)
			if reqSess != nil {
				p.Tunnels.Release(ctx, reqSess, "mitm."+providerID+".http.failed")
			}

			return
		}

		// Response body forwarded successfully: refresh both the
		// parent TLS session and the per-request session so the
		// idle-grace drain fast-path sees activity on whichever
		// session a future reload chooses to inspect.
		parent.Touch()
		if reqSess != nil {
			reqSess.Touch()
		}

		activeRequests.Add(-1)
		if reqSess != nil {
			p.Tunnels.Release(ctx, reqSess, "mitm."+providerID+".http.completed")
		}

		if req.Close {
			return
		}

		if parent != nil && p.Tunnels.State() == livetrack.StateDraining {
			p.log.DebugContext(
				ctx,
				"mitm.provider.http.keepalive_closed_reload_drain",
				"concern",
				"providers.mitm.wire",
				"provider",
				providerID,
				"host",
				host,
				"path",
				req.URL.Path,
			)

			return
		}
	}
}

func (p *Proxy) watchProviderTunnelDrain(
	ctx context.Context,
	client *tls.Conn,
	host string,
	providerID string,
	activeRequests *atomic.Int32,
	stop <-chan struct{},
) {
	if p == nil || p.Tunnels == nil || client == nil {
		return
	}

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if p.Tunnels.State() != livetrack.StateDraining {
				continue
			}

			if activeRequests != nil && activeRequests.Load() > 0 {
				continue
			}

			p.log.DebugContext(
				ctx,
				"mitm.provider.tls.closed_reload_drain",
				"concern",
				"providers.mitm.wire",
				"provider",
				providerID,
				"host",
				host,
			)
			_ = client.Close()

			return
		}
	}
}

func buildProviderFailureInput(
	params providerForwardParams,
	requestIndex captureBodyIndex,
	responseIndex captureBodyIndex,
	statusCode int,
) httpCaptureRecordInput {
	requestBody := params.capturedRequestBody()

	return buildHTTPFailureCaptureInput(
		params.cfg,
		params.provider.ID().String(),
		"https://"+params.host+params.req.URL.RequestURI(),
		requestBody,
		requestIndex,
		responseIndex,
		clock.Since(params.started),
		statusCode,
	)
}

func (p *Proxy) recordProviderFailure(
	req *http.Request,
	responseHeader http.Header,
	input httpCaptureRecordInput,
	failure httpFailureRecord,
) error {
	p.recordHTTPFailure(req, responseHeader, input, failure)
	return fmt.Errorf(failure.errorCode+": %s", failure.errorMessage)
}

// handleProviderInterceptedRequest runs one intercepted provider request
// through the shared upstream and capture path. HTTP/2 callers pass nil for
// client and reader because h2 request bodies are already decoded by http2
// ServeConn and RFC 7540 does not use the HTTP/1.1 Upgrade websocket branch.
func (p *Proxy) handleProviderInterceptedRequest(
	ctx context.Context,
	client *tls.Conn,
	reader *bufio.Reader,
	writer providerResponseSink,
	req *http.Request,
	target string,
	host string,
	provider Provider,
	parent *livetrack.Session[TunnelMeta],
	streamSession *livetrack.Session[TunnelMeta],
) error {
	started := clock.Now()
	cfg := p.config()
	req.RequestURI = ""
	req.URL.Scheme = "https"
	req.URL.Host = target
	if isWebsocketUpgrade(req) {
		bufioSink, ok := writer.(*bufioProviderResponseSink)
		if client == nil || reader == nil || !ok || bufioSink == nil {
			return fmt.Errorf("provider websocket requires intercepted TLS connection")
		}

		return p.handleProviderInterceptedWebsocket(
			ctx,
			client,
			reader,
			bufioSink.bufw,
			req,
			target,
			host,
			provider,
			parent,
		)
	}

	bodyAccessor := newCachedRequestResponseHookBody(req)
	transformer, reqTransformer, err := p.matchRequestResponseHook(
		newRequestResponseHookRequest(provider.ID().String(), host, req, bodyAccessor, false),
	)
	if err != nil {
		// A hook is an optional enhancement, so a match failure must not abort the
		// client request; forward it with no transformer. matchRequestResponseHook
		// already logged the failure, so do not log it again here.
		transformer = nil
		reqTransformer = nil
	}

	// Apply any request-body rewrite before the capture wraps req.Body, so both the
	// upstream send and the recorded capture reflect the forwarded (possibly trimmed)
	// body. Fail-open: a body read error or transform error leaves the request as-is.
	if reqTransformer != nil {
		if originalBody, bodyErr := bodyAccessor.Bytes(); bodyErr == nil {
			if newBody, changed := p.transformRequestBody(
				ctx,
				reqTransformer,
				originalBody,
			); changed {
				reseatRequestBody(req, newBody)
			}
		}
	}

	requestCapture := newProviderRequestCapture(req.Body, p.captureBodyCap(cfg), streamSession)
	req.Body = requestCapture

	concern := resolveCaptureConcern(
		cfg.CaptureRules,
		captureConcernInput{
			Provider:            provider.ID().String(),
			Host:                host,
			Method:              req.Method,
			Path:                req.URL.Path,
			RequestContentType:  req.Header.Get("Content-Type"),
			ResponseContentType: "",
		},
	)
	params := providerForwardParams{
		writer:         writer,
		req:            req,
		requestCapture: requestCapture,
		target:         target,
		host:           host,
		provider:       provider,
		started:        started,
		concern:        concern,
		cfg:            cfg,
		transformer:    transformer,
	}

	return p.forwardProviderRequestToUpstream(ctx, params)
}
