package mitm

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"time"

	"golang.org/x/net/http2"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
)

const (
	alpnProtocolHTTP1           = "http/1.1"
	protoMajorHTTP2             = 2
	protoMajorHTTP3             = 3
	upstreamTLSHandshakeTimeout = 30 * time.Second
)

// providerForwardParams bundles the per-request state computed inside
// handleProviderInterceptedRequest so the forwarding helper can run the
// upstream round-trip and capture-metadata write without a wide
// parameter list.
type providerForwardParams struct {
	writer         providerResponseSink
	req            *http.Request
	requestCapture *providerRequestCapture
	target         string
	host           string
	provider       Provider
	started        time.Time
	concern        string
	cfg            config.MITMConfig
	transformer    ResponseTransformer
}

func (p providerForwardParams) capturedRequestBody() []byte {
	return p.requestCapture.Bytes()
}

func (p providerForwardParams) requestBytes() int64 {
	return p.requestCapture.BytesRead()
}

// forwardProviderRequestToUpstream runs the shared provider path:
// round-trip to upstream, optionally transform the response stream,
// stream the client-visible response, and append capture metadata. Split out of
// handleProviderInterceptedRequest to keep both functions under the
// funlen ceiling.
func (p *Proxy) forwardProviderRequestToUpstream(
	ctx context.Context,
	params providerForwardParams,
) error {
	resp, err := p.roundTripProviderRequest(params.req, params.target, params.host)
	if err != nil {
		return p.recordProviderFailure(
			params.req,
			http.Header{},
			buildProviderFailureInput(
				params,
				emptyCaptureBodyIndex(),
				emptyCaptureBodyIndex(),
				http.StatusBadGateway,
			),
			httpFailureRecord{
				includePayload:      true,
				includeUpstreamSend: true,
				errorCode:           "upstream_round_trip_failed",
				errorMessage:        err.Error(),
			},
		)
	}

	defer func() { _ = resp.Body.Close() }()
	streamResp, err := p.applyResponseHook(ctx, params.transformer, resp)
	if err != nil {
		return p.recordProviderFailure(
			params.req,
			resp.Header,
			buildProviderFailureInput(
				params,
				emptyCaptureBodyIndex(),
				emptyCaptureBodyIndex(),
				http.StatusBadGateway,
			),
			httpFailureRecord{
				includePayload:      true,
				includeUpstreamSend: true,
				errorCode:           "response_hook_transform_failed",
				errorMessage:        err.Error(),
			},
		)
	}

	// applyResponseHook returns a new response only when a transformer ran; that
	// response's body is a separate reader that also needs closing. When no
	// transform ran it returns resp unchanged, so the defer above already closes
	// the body and closing it again here would double-close.
	if streamResp != resp {
		defer func() { _ = streamResp.Body.Close() }()
	}

	responseBytes, responseBody, err := params.writer.writeProviderResponse(
		streamResp,
		p.captureBodyCap(params.cfg),
	)
	if err != nil {
		return err
	}

	p.log.InfoContext(
		ctx,
		"mitm.provider.capture.completed",
		"provider",
		params.provider.ID().String(),
		"host",
		params.host,
		"concern",
		params.concern,
		"path",
		params.req.URL.Path,
		"status",
		streamResp.StatusCode,
		"duration_ms",
		clock.Since(params.started).Milliseconds(),
		"request_bytes",
		params.requestBytes(),
		"response_bytes",
		responseBytes,
	)
	p.recordHTTPCapture(
		params.req,
		streamResp.Header,
		providerHTTPCaptureRecordInput(params, streamResp.StatusCode, responseBytes),
	)
	p.recordProviderCaptureStore(params, streamResp.Header, streamResp.StatusCode, responseBody)
	p.diagnoseProviderExchange(ctx, params, "")
	p.recordProviderDriftCapture(ctx, params)

	return nil
}

func (p *Proxy) roundTripProviderRequest(
	req *http.Request,
	target string,
	host string,
) (*http.Response, error) {
	if req.ProtoMajor == protoMajorHTTP3 {
		return p.providerHTTP3UpstreamRoundTrip(req, target, host)
	}

	return p.providerUpstreamRoundTrip(req, target, host)
}

// providerUpstreamRoundTrip dials the upstream over the proxy's TLS
// client config and returns the response. Extracted from
// handleProviderInterceptedRequest to keep that function below the
// funlen threshold; the transport is constructed per-request and its
// idle connections are closed on return so this helper owns the
// transport's lifetime end-to-end.
func (p *Proxy) providerUpstreamRoundTrip(
	req *http.Request,
	target string,
	host string,
) (*http.Response, error) {
	// Match the intercepted client's protocol upstream. When the client
	// negotiated HTTP/2, forward over HTTP/2 too: gRPC streaming calls (for
	// example agent.v1.AgentService/Run) require HTTP/2 end to end, and an
	// HTTP/2-only backend drops an HTTP/1.1 forward. The shared upstream TLS
	// config advertises only http/1.1, so h2 requests need an ALPN clone.
	tlsConfig := p.tlsClientConfig
	forceHTTP2 := false
	if req.ProtoMajor == protoMajorHTTP2 {
		forceHTTP2 = true
		tlsConfig = upstreamTLSConfigWithHTTP2ALPN(p.tlsClientConfig)
	}

	transport := &http.Transport{
		Proxy:               nil,
		ForceAttemptHTTP2:   forceHTTP2,
		DisableCompression:  true,
		TLSClientConfig:     tlsConfig,
		DialContext:         p.dialContext,
		TLSHandshakeTimeout: upstreamTLSHandshakeTimeout,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(providerUpstreamRequest(req, target, host))
	if err != nil {
		p.log.Warn(
			"mitm.provider.upstream_round_trip_failed",
			"component",
			"mitm",
			"concern",
			"providers.mitm.wire",
			"host",
			host,
			"path",
			req.URL.Path,
			"err",
			err,
		)

		return nil, fmt.Errorf("provider upstream round trip: %w", err)
	}

	return resp, nil
}

// upstreamTLSConfigWithHTTP2ALPN clones the shared upstream TLS client config
// and advertises h2 ahead of http/1.1 in ALPN, so an HTTP/2 upstream round trip
// can negotiate HTTP/2. The shared config advertises only http/1.1, which pins
// the upstream to HTTP/1.1 even when ForceAttemptHTTP2 is set. A nil base
// yields a minimal TLS 1.2 config with the h2/http1 ALPN list.
func upstreamTLSConfigWithHTTP2ALPN(base *tls.Config) *tls.Config {
	cfg := base.Clone()
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	cfg.NextProtos = []string{http2.NextProtoTLS, alpnProtocolHTTP1}

	return cfg
}

func providerUpstreamRequest(req *http.Request, target string, host string) *http.Request {
	upstreamReq := req.Clone(req.Context())
	if providerRequestShouldForwardNoBody(req) {
		// A bodyless GET/HEAD forwarded over HTTP/2 with a non-nil Body makes the
		// Go h2 client emit an empty DATA frame, which the Cloudflare Ion worker
		// rejects with 500 (claude.ai /edge-api/* app_start). Forward http.NoBody
		// so the client sends END_STREAM on HEADERS with no DATA frame. The
		// original req is reset too, not just upstreamReq: its Body is closed
		// here, so leaving req.Body pointing at the closed capture reader would
		// let a later drain (server teardown) read from a closed body.
		closeProviderNoBodyRequest(req.Body)
		req.Body = http.NoBody
		req.ContentLength = 0
		upstreamReq.Body = http.NoBody
		upstreamReq.ContentLength = 0
	} else {
		upstreamReq.Body = req.Body
		upstreamReq.ContentLength = req.ContentLength
	}

	upstreamReq.GetBody = nil
	upstreamReq.Host = host
	upstreamReq.URL.Scheme = "https"
	upstreamReq.URL.Host = target
	upstreamReq.RequestURI = ""
	upstreamReq.Header = req.Header.Clone()

	return upstreamReq
}

func closeProviderNoBodyRequest(body io.ReadCloser) {
	if body == nil {
		return
	}

	if body == http.NoBody {
		return
	}

	_ = body.Close()
}

func providerRequestShouldForwardNoBody(req *http.Request) bool {
	// The guard is exactly ContentLength == 0, not <= 0. An intercepted bodyless
	// GET/HEAD arrives as 0 (h2 END_STREAM on HEADERS, or an explicit
	// Content-Length: 0), which is the reproduced app_start case. ContentLength
	// -1 means unknown length: the request may carry a real streaming body, and
	// clyde forwards request bodies without pre-buffering, so it cannot peek to
	// tell an empty -1 body from a streaming one. Dropping a -1 body could
	// truncate a real request, so those are forwarded unchanged.
	if req.ContentLength != 0 {
		return false
	}

	if req.Method == http.MethodGet {
		return true
	}

	if req.Method == http.MethodHead {
		return true
	}

	return false
}
