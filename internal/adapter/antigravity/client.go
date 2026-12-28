package antigravity

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/gklog/correlation"
)

var (
	errInvalidCodeAssistOrigin = errors.New(
		"invalid Code Assist base URL: use an HTTPS or loopback HTTP origin",
	)
	errMissingAccessToken = errors.New("antigravity access token is empty")
)

const (
	streamGenerateContentPath  = "/v1internal:streamGenerateContent"
	streamGenerateContentQuery = "alt=sse"
	maxUpstreamErrorBytes      = 1 << 20
)

// Client sends typed GenerateContent envelopes to the Code Assist API.
type Client struct {
	baseURL    string
	httpClient *http.Client
	capture    *capture.Store
}

// ClientOptions configures the Code Assist endpoint and HTTP transport.
type ClientOptions struct {
	BaseURL    string
	HTTPClient *http.Client
	Capture    *capture.Store
}

// CodeAssistHeaders builds the standard outbound identity header bundle.
//
// The returned header map sets User-Agent to userAgent when non-empty, or to
// ClientUserAgent with DefaultClientVersion otherwise.
//
// Results:
//   - headers: HTTP header map ready for Code Assist requests.
func CodeAssistHeaders(userAgent string) http.Header {
	resolved := strings.TrimSpace(userAgent)
	if resolved == "" {
		resolved = ClientUserAgent(DefaultClientVersion)
	}

	headers := make(http.Header)
	headers.Set(headerUserAgent, resolved)

	return headers
}

func applyOutboundHeaders(target http.Header, extra http.Header, accessToken string) {
	for name, values := range extra {
		if strings.EqualFold(name, headerAuthorization) ||
			strings.EqualFold(name, headerContentType) {
			continue
		}

		for _, value := range values {
			trimmed := strings.TrimSpace(value)
			if trimmed != "" {
				target.Set(name, trimmed)
			}
		}
	}

	target.Set(headerAuthorization, "Bearer "+accessToken)
	target.Set(headerContentType, "application/json")
	if strings.TrimSpace(target.Get(headerUserAgent)) == "" {
		target.Set(headerUserAgent, ClientUserAgent(DefaultClientVersion))
	}
}

// NewClient creates a Code Assist HTTP client.
//
// It validates the configured origin and refuses HTTP redirects.
//
// Results:
//   - client: configured client for HTTPS or loopback HTTP origins.
//   - error: invalid scheme, userinfo, path, query, or fragment.
func NewClient(options ClientOptions) (*Client, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(options.BaseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, errInvalidCodeAssistOrigin
	}

	hostname := parsed.Hostname()
	loopbackHTTP := parsed.Scheme == "http" && (hostname == "localhost" || hostname == "::1")
	if hostname == "" || parsed.User != nil || parsed.Path != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.Scheme != "https" && !loopbackHTTP) {
		return nil, errInvalidCodeAssistOrigin
	}

	httpClient := options.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	directClient := *httpClient
	directClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{baseURL: baseURL, httpClient: &directClient, capture: options.Capture}, nil
}

// Stream posts a Gemini request and returns the open SSE HTTP response.
//
// The caller closes the response body on success. Non-2xx replies return a
// classified [UpstreamError].
//
// Results:
//   - response: open HTTP 2xx response streaming Code Assist SSE frames.
//   - error: missing token, encode failure, transport failure, or rejection.
func (client *Client) Stream(
	ctx context.Context,
	accessToken string,
	envelope CodeAssistEnvelope,
	headers http.Header,
) (*http.Response, error) {
	prepared, err := prepareStream(ctx, accessToken, envelope, headers)
	if err != nil {
		return nil, err
	}

	return client.streamPrepared(ctx, prepared)
}

type preparedStream struct {
	recordReply func(context.Context, string)
	body        []byte
	captureBody []byte
	headers     http.Header
	sessionID   string
	continueAt  func(context.Context, string) (*preparedStream, error)
	outputLimit int
}

func prepareStream(
	ctx context.Context,
	accessToken string,
	envelope CodeAssistEnvelope,
	headers http.Header,
) (*preparedStream, error) {
	if accessToken == "" {
		return nil, errMissingAccessToken
	}

	rawBody, err := json.Marshal(envelope)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.request_encode_failed")

		return nil, fmt.Errorf("encode Code Assist request: %w", err)
	}

	outbound := make(http.Header)
	applyOutboundHeaders(outbound, headers, accessToken)

	wireBody := rawBody
	if strings.EqualFold(outbound.Get(outboundContentEncoding), contentEncodingGzip) {
		var buf bytes.Buffer
		gzipWriter := gzip.NewWriter(&buf)
		if _, writeErr := gzipWriter.Write(rawBody); writeErr != nil {
			_ = gzipWriter.Close()
			slog.WarnContext(ctx, "adapter.antigravity.request_compress_failed", "err", writeErr)

			return nil, fmt.Errorf("compress Code Assist request: %w", writeErr)
		}

		if closeErr := gzipWriter.Close(); closeErr != nil {
			slog.WarnContext(ctx, "adapter.antigravity.request_compress_failed", "err", closeErr)

			return nil, fmt.Errorf("compress Code Assist request: %w", closeErr)
		}

		wireBody = buf.Bytes()
		outbound.Set(outboundContentEncoding, contentEncodingGzip)
	}

	return &preparedStream{
		recordReply: nil,
		body:        wireBody,
		captureBody: rawBody,
		headers:     outbound,
		sessionID:   envelope.Request.SessionID,
		continueAt:  nil,
		outputLimit: 0,
	}, nil
}

func (client *Client) streamPrepared(
	ctx context.Context,
	prepared *preparedStream,
) (*http.Response, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		client.baseURL+streamGenerateContentPath+"?"+streamGenerateContentQuery,
		bytes.NewReader(prepared.body),
	)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.request_create_failed")

		return nil, fmt.Errorf("create Code Assist request: %w", err)
	}

	request.Header = prepared.headers.Clone()
	started := clock.Now()
	response, err := client.sendStream(request)
	if err != nil {
		return nil, err
	}

	if client.capture.RecordingEnabled() {
		captureBody := prepared.captureBody
		if len(captureBody) == 0 {
			captureBody = prepared.body
		}

		captureCodeAssist(
			client.capture,
			correlation.FromContext(ctx),
			request,
			response,
			captureBody,
			captureConcern,
			prepared.sessionID,
			started,
		)
	}

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		defer response.Body.Close()

		rejection, err := io.ReadAll(io.LimitReader(response.Body, maxUpstreamErrorBytes))
		if err != nil {
			slog.WarnContext(ctx, "adapter.antigravity.rejection_read_failed")

			return nil, fmt.Errorf("read Code Assist rejection: %w", err)
		}

		return nil, ParseUpstreamErrorWithHeaders(response.StatusCode, rejection, response.Header)
	}

	return response, nil
}
