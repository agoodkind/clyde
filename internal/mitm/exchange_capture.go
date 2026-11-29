package mitm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/livetrack"
)

type providerResponseSink interface {
	writeProviderResponse(
		resp *http.Response,
		bodyCap int,
	) (bytesWritten int64, captured []byte, err error)
}

type bufioProviderResponseSink struct {
	proxy *Proxy
	bufw  *bufio.Writer
}

func (s *bufioProviderResponseSink) writeProviderResponse(
	resp *http.Response,
	bodyCap int,
) (int64, []byte, error) {
	return s.proxy.forwardAndCaptureProviderResponse(s.bufw, resp, bodyCap)
}

// providerRequestCapture tees the request body into a bounded capture buffer
// while the upstream transport reads it. The tee copies the raw bytes as read
// from req.Body; any content-decoding for capture happens later. It
// deliberately does not read ahead, so streaming provider requests can reach
// the real upstream before the client has closed the request body.
type providerRequestCapture struct {
	body    io.ReadCloser
	capture *limitedBuffer
	session *livetrack.Session[TunnelMeta]
	mu      sync.Mutex
	bytes   atomic.Int64
}

func newProviderRequestCapture(
	body io.ReadCloser,
	bodyCap int,
	session *livetrack.Session[TunnelMeta],
) *providerRequestCapture {
	if body == nil {
		body = http.NoBody
	}

	return &providerRequestCapture{
		body:    body,
		capture: &limitedBuffer{limit: bodyCap, buf: bytes.Buffer{}},
		session: session,
		mu:      sync.Mutex{},
		bytes:   atomic.Int64{},
	}
}

func (c *providerRequestCapture) Read(p []byte) (int, error) {
	readCount, err := c.body.Read(p)
	if readCount > 0 {
		c.bytes.Add(int64(readCount))
		c.mu.Lock()
		_, _ = c.capture.Write(p[:readCount])
		c.mu.Unlock()
		if c.session != nil {
			c.session.Touch()
		}
	}

	switch {
	case err == nil:
		return readCount, nil
	case errors.Is(err, io.EOF):
		return readCount, io.EOF
	default:
		return readCount, fmt.Errorf("capture provider request body: %w", err)
	}
}

func (c *providerRequestCapture) Close() error {
	if err := c.body.Close(); err != nil {
		wrapped := fmt.Errorf("close provider request body: %w", err)
		slog.Warn(
			"mitm.provider.request_body.close_failed",
			"concern",
			"providers.mitm.wire",
			"component",
			"mitm",
			"err",
			wrapped,
		)

		return wrapped
	}

	return nil
}

func (c *providerRequestCapture) Bytes() []byte {
	if c == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]byte(nil), c.capture.Bytes()...)
}

func (c *providerRequestCapture) BytesRead() int64 {
	if c == nil {
		return 0
	}

	return c.bytes.Load()
}

// recordProviderCaptureStore persists an intercepted-TLS provider exchange to
// the shared SQLite capture store, tagged with this proxy's client id. The
// response body is the decoded buffer captured by
// [Proxy.forwardAndCaptureProviderResponse] up to the store cap. Identity and
// concern are derived from the same extraction the wire-leg emitter uses.
func (p *Proxy) recordProviderCaptureStore(
	params providerForwardParams,
	responseHeader http.Header,
	status int,
	responseBody []byte,
) {
	requestBody := params.capturedRequestBody()
	decodedBody, decoded := decodeForCapture(responseBody, responseHeader.Get("Content-Encoding"))
	if !decoded {
		decodedBody = responseBody
	}

	decodedRequest, requestDecoded := decodeForCapture(
		requestBody,
		params.req.Header.Get("Content-Encoding"),
	)
	if !requestDecoded {
		decodedRequest = requestBody
	}

	p.recordCaptureStore(
		params.req,
		responseHeader,
		captureStoreInput{
			provider:        params.provider.ID().String(),
			host:            params.host,
			method:          params.req.Method,
			path:            params.req.URL.Path,
			status:          status,
			requestBody:     decodedRequest,
			responseBody:    decodedBody,
			duration:        clock.Since(params.started),
			captureRules:    params.cfg.CaptureRules,
			hasCaptureRules: true,
		},
	)
}

// recordProviderDriftCapture feeds the provider TLS-intercept path's request
// into the drift-capture writer and debounces a baseline refresh, matching the
// plain-HTTP forward path. The intercepted request body may be content-encoded,
// so it is decoded before the body field-set summary and the claude billing
// attestation are derived. Native provider traffic reaches the upstream through
// this path, so the drift baseline learns from real client requests here.
func (p *Proxy) recordProviderDriftCapture(ctx context.Context, params providerForwardParams) {
	provider := params.provider.ID().String()
	requestBody := params.capturedRequestBody()
	decodedBody, decoded := decodeForCapture(requestBody, params.req.Header.Get("Content-Encoding"))
	if !decoded {
		decodedBody = requestBody
	}

	p.recordDriftCapture(
		params.cfg,
		driftCaptureInput{
			provider:    provider,
			method:      params.req.Method,
			path:        params.req.URL.Path,
			upstreamURL: "https://" + params.host + params.req.URL.RequestURI(),
			header:      params.req.Header,
			body:        decodedBody,
		},
	)
	queueBaselineRefresh(ctx, p.store, params.cfg, provider, p.log)
}

// diagnoseProviderExchange invokes the claiming provider's optional
// [ExchangeDiagnostician] hook after the unified capture leg has been
// recorded. Providers that decode provider-specific diagnostics (only
// Cursor today) emit them on their own wire concern log; providers
// that do not implement the interface are skipped. The hook is given
// the decoded request body so a provider can inspect a gRPC-web frame
// without the generic layer knowing the wire shape.
func (p *Proxy) diagnoseProviderExchange(
	ctx context.Context,
	params providerForwardParams,
	hookName string,
) {
	diagnostician, ok := params.provider.(ExchangeDiagnostician)
	if !ok {
		return
	}

	requestBody := params.capturedRequestBody()
	decodedRequestBody, decoded := decodeForCapture(
		requestBody,
		params.req.Header.Get("Content-Encoding"),
	)
	if !decoded {
		decodedRequestBody = requestBody
	}

	diagnostician.DiagnoseExchange(
		ctx,
		p.log,
		ExchangeDiagnostic{
			RequestHeader:      params.req.Header,
			DecodedRequestBody: decodedRequestBody,
			Method:             params.req.Method,
			Path:               params.req.URL.Path,
			Host:               params.host,
			Concern:            params.concern,
			HookName:           hookName,
		},
	)
}

// providerHTTPCaptureRecordInput packages the provider request and the
// upstream response shape into the shared httpCaptureRecordInput used by
// recordHTTPCapture. Body persistence now lives in the SQLite capture store,
// so the wire-leg indexes carry the same filtered inline summaries the
// plain-HTTP path emits rather than raw-file references.
func providerHTTPCaptureRecordInput(
	params providerForwardParams,
	statusCode int,
	responseBytes int64,
) httpCaptureRecordInput {
	requestBody := params.capturedRequestBody()

	return httpCaptureRecordInput{
		config:         params.cfg,
		provider:       params.provider.ID().String(),
		upstreamURL:    "https://" + params.host + params.req.URL.RequestURI(),
		requestBody:    requestBody,
		responseBody:   nil,
		requestIndex:   newCaptureBodyIndexFromSummary(summarizeBody(requestBody)),
		responseIndex:  emptyCaptureBodyIndex(),
		responseLen:    responseBytes,
		duration:       clock.Since(params.started),
		responseStatus: statusCode,
		clientFacet:    nil,
	}
}
