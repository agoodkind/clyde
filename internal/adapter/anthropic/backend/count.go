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
	errCountKey = errors.New(
		"count_tokens requires Anthropic OAuth or an API key in " + countKey,
	)
	errCountEndpoint  = errors.New("anthropic messages endpoint is not configured")
	errReadMessages   = errors.New("failed to read body")
	errCountRequest   = errors.New("count_tokens: build request failed")
	errCountTransport = errors.New("count_tokens: request failed")
	errCountDecode    = errors.New("count_tokens: decode response failed")
	errCountStatus    = errors.New("count_tokens")
)

// CountTokens returns the exact number of input tokens from Anthropic.
//
// An explicit API key can serve requests when OAuth credentials fail.
//
// Example output
//
//	{"input_tokens":123}
func (m Messages) CountTokens(ctx context.Context, input io.Reader) (json.RawMessage, int, error) {
	key := strings.TrimSpace(os.Getenv(countKey))
	if key == "" && m.CountOAuth == nil {
		return nil, 0, errCountKey
	}

	if m.MessagesURL == "" {
		return nil, 0, errCountEndpoint
	}

	body, err := io.ReadAll(input)
	if err != nil {
		return nil, 0, &provider.MessageInputError{Cause: errReadMessages, InvalidJSON: false}
	}

	message, err := decodeMessages(body)
	if err != nil {
		return nil, 0, err
	}

	if m.CountOAuth != nil {
		tokens, status, oauthErr := m.CountOAuth(ctx, message.Model, body)
		if oauthErr == nil {
			return encodeTokenCount(ctx, anthropic.CountTokensResponse{InputTokens: tokens}, status)
		}

		var credential *anthropic.AuthCredentialError
		if key == "" || ctx.Err() != nil || (status != 0 && !errors.As(oauthErr, &credential)) {
			return nil, status, oauthErr
		}

		anthropicBackendLog.Logger().WarnContext(
			ctx,
			"adapter.anthropic.count_tokens_oauth_fallback",
			"status",
			status,
		)
	}

	return m.countWithKey(ctx, key, body)
}

func (m Messages) countWithKey(
	ctx context.Context,
	key string,
	body []byte,
) (json.RawMessage, int, error) {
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

	return encodeTokenCount(ctx, result, response.StatusCode)
}

func encodeTokenCount(
	ctx context.Context,
	result anthropic.CountTokensResponse,
	status int,
) (json.RawMessage, int, error) {
	data, err := json.Marshal(result)
	if err != nil {
		log := anthropicBackendLog.Logger()
		log.WarnContext(ctx, "adapter.anthropic.count_tokens_encode_failed", "err", err)

		return nil, status, fmt.Errorf("encode token count: %w", err)
	}

	return append(data, '\n'), status, nil
}
