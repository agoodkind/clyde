package anthropic

import (
	"context"
	"net/http"
	"strings"
	"time"

	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/gklog/correlation"
)

// captureClientAnthropic is the capture.db `client` tag for adapter
// Anthropic BYOK egress, distinct from the cli.claude-code passthrough the
// wire baseline is learned from.
const captureClientAnthropic = "adapter.anthropic"

// captureEgressConcern is the capture.db `concern` tag for adapter Anthropic
// egress rows.
const captureEgressConcern = "adapter.anthropic.egress"

// captureStoreBodyCap bounds how many response bytes one egress capture buffers
// in memory before truncating. It is larger than the wire-capture cap so the
// capture store keeps full bodies for all but pathological streams.
const captureStoreBodyCap = 8 << 20

// egressExchange carries the request-side values recorded alongside the
// response when an outbound /v1/messages exchange is written to the capture
// store.
type egressExchange struct {
	method     string
	host       string
	path       string
	reqType    string
	reqHeaders http.Header
	reqBody    []byte
	started    time.Time
}

// attachEgressObservers buffers the streamed response up to captureStoreBodyCap
// while diagnostic recording is active. It does not write bodies to logs.
func (c *Client) attachEgressObservers(
	ctx context.Context,
	resp *http.Response,
	base responseEvent,
	ex egressExchange,
) {
	if !c.cfg.CaptureStore.RecordingEnabled() {
		return
	}

	respHeaders := resp.Header.Clone()
	// Detach from request cancellation so the on-close emission still fires
	// after the SSE stream completes; correlation values survive WithoutCancel.
	emitCtx := context.WithoutCancel(ctx)
	resp.Body = newCaptureTee(
		resp.Body,
		captureStoreBodyCap,
		func(captured []byte, _ bool, _ int) {
			c.recordEgress(emitCtx, ex, base.Status, respHeaders, captured)
		},
	)
}

// recordEgress saves a Messages exchange when recording is enabled.
func (c *Client) recordEgress(
	ctx context.Context,
	ex egressExchange,
	status int,
	respHeaders http.Header,
	respBody []byte,
) {
	if !c.cfg.CaptureStore.RecordingEnabled() {
		return
	}

	ex.record(ctx, c.cfg.CaptureStore, captureEgressConcern, status, respHeaders, respBody)
}

func (u *usageClient) captureUsage(
	ctx context.Context,
	req *http.Request,
	resp *http.Response,
	body []byte,
	started time.Time,
) {
	if !u.store.RecordingEnabled() {
		return
	}

	exchange := egressExchange{
		method:     req.Method,
		host:       req.URL.Host,
		path:       req.URL.Path,
		reqType:    "",
		reqHeaders: req.Header,
		reqBody:    nil,
		started:    started,
	}
	exchange.record(ctx, u.store, "adapter.anthropic.quota", resp.StatusCode, resp.Header, body)
}

func (ex egressExchange) record(
	ctx context.Context,
	store *capture.Store,
	concern string,
	status int,
	respHeaders http.Header,
	respBody []byte,
) {
	values, complete := capture.SensitiveHTTPHeaderValuesWithStatus(ex.reqHeaders)
	bodyValues, bodyComplete := capture.SensitiveHTTPBodyValuesWithStatus(ex.reqBody)
	headers, body := store.RedactHTTP(ex.reqHeaders, ex.reqBody)
	responseHeaders, data := store.RedactHTTPWithSensitiveValuesStatus(
		respHeaders,
		respBody,
		append(values, bodyValues...),
		complete && bodyComplete,
	)
	token := strings.TrimPrefix(ex.reqHeaders.Get("Authorization"), "Bearer ")
	if token != "" {
		for _, entries := range responseHeaders {
			for i, entry := range entries {
				entries[i] = strings.ReplaceAll(entry, token, "[REDACTED]")
			}
		}
	}

	store.RecordExchange(
		correlation.FromContext(ctx),
		capture.Exchange{
			Client:             captureClientAnthropic,
			Provider:           "anthropic",
			Concern:            concern,
			Host:               ex.host,
			Method:             ex.method,
			Path:               ex.path,
			Status:             status,
			UpstreamRequestID:  responseHeaders.Get("Request-Id"),
			SessionID:          sessionID,
			ConversationID:     "",
			ConversationSource: "",
			RequestHeaders:     headers,
			ResponseHeaders:    responseHeaders,
			RequestBody:        body,
			ResponseBody:       data,
			RequestType:        ex.reqType,
			ResponseType:       respHeaders.Get("Content-Type"),
			Started:            ex.started,
		},
	)
}
