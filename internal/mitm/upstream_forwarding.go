package mitm

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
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

	// The earlier defer closes resp.Body. A successful transform returns a new
	// response with its own body wrapper.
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

	p.log.Log(
		ctx,
		exchangeLogLevel(streamResp.StatusCode),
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

// exchangeLogLevel keeps each successful exchange out of the default log level.
func exchangeLogLevel(status int) slog.Level {
	if status >= http.StatusBadRequest {
		return slog.LevelInfo
	}

	return slog.LevelDebug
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

func (p *Proxy) providerUpstreamRoundTrip(
	req *http.Request,
	target string,
	host string,
) (*http.Response, error) {
	// For an intercepted HTTP/2 request, the proxy clones the TLS config and
	// attempts HTTP/2 upstream. An HTTP/2-only gRPC server requires HTTP/2 for
	// calls such as /agent.v1.AgentService/Run.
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

		return nil, fmt.Errorf("the proxy could not complete the upstream HTTP exchange: %w", err)
	}

	return resp, nil
}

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
		// For a request without trailers, http.NoBody lets Go's HTTP/2 transport
		// set END_STREAM on the HEADERS frame. The proxy replaces the original
		// request body to prevent server cleanup from reading the closed body.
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
	// A ContentLength of -1 indicates unknown length. The proxy preserves that
	// body because the client may stream data without a Content-Length header.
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
