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

// providerRequestCapture copies raw request bytes into a size-limited buffer as
// the upstream transport reads them. It never reads ahead of the transport.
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
		return readCount, fmt.Errorf(
			"the proxy could not read the provider request body for capture: %w",
			err,
		)
	}
}

func (c *providerRequestCapture) Close() error {
	if err := c.body.Close(); err != nil {
		wrapped := fmt.Errorf("the proxy could not close the provider request body: %w", err)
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

// recordProviderCaptureStore attempts to decode the captured request and
// response bodies. It passes the original bytes to recordCaptureStore if
// decoding fails. recordCaptureStore saves the exchange in SQLite only while
// diagnostic recording is active.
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

// recordProviderDriftCapture attempts to decode the captured request body
// before the drift recorder extracts the fields it uses to detect changes.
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

// diagnoseProviderExchange calls the provider's [ExchangeDiagnostician] hook
// when it implements one. It decodes the captured request body when possible
// and leaves provider-specific parsing to the hook.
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

// providerHTTPCaptureRecordInput includes a request body summary and the
// response size in the wire log record.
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
