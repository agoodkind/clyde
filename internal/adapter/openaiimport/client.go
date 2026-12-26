// Package openaiimport retrieves stored Responses from the OpenAI project API.
package openaiimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
)

const (
	endpoint = "https://api.openai.com/v1/responses/"
	maxBytes = 64 << 20
	maxPages = 100
	pageSize = 100
	timeout  = time.Minute
)

var (
	// ErrCredentials indicates that the client lacks a project API key.
	ErrCredentials = errors.New("configure an OpenAI project key to read stored responses")
	// ErrInvalidID rejects local IDs and unsafe external identifiers.
	ErrInvalidID = errors.New("supply an OpenAI response ID")
	// ErrIncomplete rejects responses that the provider did not complete.
	ErrIncomplete = errors.New("OpenAI did not complete the stored response")
	// ErrInvalidResponse indicates malformed history or invalid pagination.
	ErrInvalidResponse = errors.New("OpenAI returned invalid stored response data")
	// ErrLimit rejects oversized histories before a caller can replay them.
	ErrLimit = errors.New("OpenAI response history exceeds the import limit")
	// ErrUnavailable indicates a transport or response read failure.
	ErrUnavailable = errors.New("could not retrieve the stored OpenAI response")
	responseID     = regexp.MustCompile(`^resp_[a-zA-Z0-9][a-zA-Z0-9_-]{0,249}$`)
)

// HTTPError reports a rejected API request without the response body.
type HTTPError struct {
	StatusCode int
}

// Error reports the HTTP status that OpenAI returned.
//
// The message excludes upstream details that could reveal conversation data.
//
// Results:
//   - message: a short explanation and the HTTP status.
func (failure *HTTPError) Error() string {
	return fmt.Sprintf("OpenAI rejected the stored response request (HTTP %d)", failure.StatusCode)
}

// Client uses one project key exclusively for the OpenAI Responses API.
type Client struct {
	key  string
	http *http.Client
}

// NewClient creates a reader for one OpenAI project.
//
// The client refuses redirects. A nil transport uses Go's default transport.
//
// Results:
//   - client: a reader that shares the supplied HTTP transport.
func NewClient(key string, transport http.RoundTripper) *Client {
	return &Client{
		key: strings.TrimSpace(key),
		http: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Jar: nil,
		},
	}
}

// Response preserves the original response object and its chronological input.
//
// The Responses API allows both text and item arrays for instructions.
// Keep these values intact for replay and file resolution.
type Response struct {
	ID                 string
	Model              string
	PreviousResponseID string
	Instructions       json.RawMessage
	Input              json.RawMessage
	Output             json.RawMessage
}

// Read only the fields needed to validate one response. The complete response
// includes provider fields that the adapter's output encoder does not emit.
type envelope struct {
	ID                 string                 `json:"id"`
	Model              string                 `json:"model"`
	Object             string                 `json:"object"`
	Status             openai.ResponsesStatus `json:"status"`
	PreviousResponseID string                 `json:"previous_response_id"`
	Instructions       json.RawMessage        `json:"instructions"`
	Output             json.RawMessage        `json:"output"`
	Error              *openai.ResponsesError `json:"error"`
}

func validID(id string) bool {
	return responseID.MatchString(id) && !strings.HasPrefix(id, "resp_clyde_")
}

// Retrieve downloads a completed response and every input page.
//
// A single deadline and byte budget cover the entire import.
//
// Results:
//   - response: the requested turn, including its parent ID when present.
//   - error: a failed import never returns a partial turn.
func (client *Client) Retrieve(ctx context.Context, remoteID string) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	remaining := int64(maxBytes)

	return client.retrieve(ctx, remoteID, &remaining)
}

func (client *Client) retrieve(
	ctx context.Context,
	remoteID string,
	remaining *int64,
) (Response, error) {
	if !validID(remoteID) {
		return Response{}, ErrInvalidID
	}

	if client == nil || client.key == "" {
		return Response{}, ErrCredentials
	}

	body, err := client.fetch(ctx, remoteID, nil, remaining)
	if err != nil {
		return Response{}, err
	}

	var metadata envelope
	if json.Unmarshal(body, &metadata) != nil || metadata.Object != "response" ||
		metadata.ID != remoteID || metadata.Model == "" ||
		metadata.PreviousResponseID == remoteID ||
		(metadata.PreviousResponseID != "" && !validID(metadata.PreviousResponseID)) {
		return Response{}, ErrInvalidResponse
	}

	if metadata.Status != openai.ResponsesStatusCompleted || metadata.Error != nil {
		return Response{}, ErrIncomplete
	}

	if _, err = inspectItems(metadata.Output, pageSize*maxPages); err != nil {
		return Response{}, err
	}

	input, err := client.inputs(ctx, remoteID, remaining)
	if err != nil {
		return Response{}, err
	}

	return Response{
		ID:                 remoteID,
		Model:              metadata.Model,
		PreviousResponseID: metadata.PreviousResponseID,
		Instructions:       metadata.Instructions,
		Input:              input,
		Output:             body,
	}, nil
}

func (client *Client) fetch(
	ctx context.Context,
	path string,
	query url.Values,
	remaining *int64,
) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, readError(ctx)
	}

	if query == nil {
		query = make(url.Values)
	}

	query["include[]"] = []string{"reasoning.encrypted_content", "message.input_image.image_url"}
	target := endpoint + path + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, ErrInvalidID
	}

	request.Header.Set("Authorization", "Bearer "+client.key)
	response, err := client.http.Do(request)
	if err != nil {
		return nil, readError(ctx)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		slog.WarnContext(ctx, "adapter.openai.import_rejected", "status", response.StatusCode)

		return nil, &HTTPError{StatusCode: response.StatusCode}
	}

	if response.ContentLength > *remaining {
		return nil, ErrLimit
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, *remaining+1))
	if err != nil {
		return nil, readError(ctx)
	}

	*remaining -= int64(len(data))
	if *remaining < 0 {
		return nil, ErrLimit
	}

	return data, nil
}

func readError(ctx context.Context) error {
	slog.WarnContext(ctx, "adapter.openai.import_read_failed", "context_error", ctx.Err())
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read OpenAI response: %w", err)
	}

	return ErrUnavailable
}
