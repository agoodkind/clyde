package anthropicbackend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"goodkind.io/clyde/internal/adapter/anthropic"
	"goodkind.io/clyde/internal/adapter/provider"
)

const countKey = "CLYDE_ANTHROPIC_API_KEY"

var (
	errCountKey       = errors.New("count_tokens requires an Anthropic API key in " + countKey)
	errCountEndpoint  = errors.New("anthropic messages endpoint is not configured")
	errReadMessages   = errors.New("failed to read body")
	errCountRequest   = errors.New("count_tokens: build request failed")
	errCountTransport = errors.New("count_tokens: request failed")
	errCountDecode    = errors.New("count_tokens: decode response failed")
	errCountStatus    = errors.New("count_tokens")
)

// CountTokens returns the exact number of input tokens from Anthropic.
//
// This endpoint requires an API key independent of the generation login.
// Configuration errors take precedence over input validation.
//
// Example output
//
//	{"input_tokens":123}
func (m Messages) CountTokens(ctx context.Context, input io.Reader) (json.RawMessage, int, error) {
	key := strings.TrimSpace(os.Getenv(countKey))
	if key == "" {
		return nil, 0, errCountKey
	}

	if m.MessagesURL == "" {
		return nil, 0, errCountEndpoint
	}

	body, err := io.ReadAll(input)
	if err != nil {
		return nil, 0, &provider.MessageInputError{Cause: errReadMessages, InvalidJSON: false}
	}

	if _, err := decodeMessages(body); err != nil {
		return nil, 0, err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		m.MessagesURL+"/count_tokens",
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, http.StatusBadGateway, errCountRequest
	}

	req.Header.Set("X-Api-Key", key)
	req.Header.Set("Anthropic-Version", m.Version)
	req.Header.Set("Content-Type", "application/json")
	response, err := m.Client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, errCountTransport
	}

	defer func() { _ = response.Body.Close() }()

	log := anthropicBackendLog.Logger()
	if response.StatusCode != http.StatusOK {
		log.WarnContext(
			ctx,
			"adapter.anthropic.count_tokens_rejected",
			"status",
			response.StatusCode,
		)

		return nil, response.StatusCode, fmt.Errorf(
			"%w: status %d",
			errCountStatus,
			response.StatusCode,
		)
	}

	var result anthropic.CountTokensResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, response.StatusCode, errCountDecode
	}

	data, err := json.Marshal(result)
	if err != nil {
		log.WarnContext(ctx, "adapter.anthropic.count_tokens_encode_failed", "err", err)

		return nil, response.StatusCode, fmt.Errorf("encode token count: %w", err)
	}

	return append(data, '\n'), response.StatusCode, nil
}
