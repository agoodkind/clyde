package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	defaultOnboardPollInterval = 2 * time.Second
	defaultOnboardPollAttempts = 10
	defaultOnboardTierID       = "free-tier"
)

var (
	errOnboardUserStatus = errors.New("onboardUser returned an error status")
	errOnboardIncomplete = errors.New("onboardUser did not complete within poll limit")
)

// OnboardOptions configures Code Assist project verification and setup.
type OnboardOptions struct {
	HTTPClient      *http.Client
	BaseURL         string
	Override        string
	UserAgent       string
	Logger          *slog.Logger
	PollInterval    time.Duration
	MaxPollAttempts int
}

type onboardLoadRequest struct {
	Metadata codeAssistClientMetadata `json:"metadata"`
}

type onboardUserRequest struct {
	TierID   string                   `json:"tierId"`
	Metadata codeAssistClientMetadata `json:"metadata"`
}

type codeAssistTier struct {
	ID        string `json:"id"`
	IsDefault bool   `json:"isDefault"`
}

type onboardLoadResponse struct {
	CloudAICodeProject cloudCompanionProject `json:"cloudaicompanionProject"`
	CurrentTier        *codeAssistTier       `json:"currentTier"`
	AllowedTiers       []codeAssistTier      `json:"allowedTiers"`
	IneligibleTiers    []ineligibleTier      `json:"ineligibleTiers"`
}

type onboardOperationResponse struct {
	Done     bool `json:"done"`
	Response *struct {
		CloudAICodeProject cloudCompanionProject `json:"cloudaicompanionProject"`
	} `json:"response"`
}

// EnsureProject verifies or provisions the Code Assist project for a login.
//
// When no project override is set, EnsureProject calls loadCodeAssist and
// runs onboardUser polling if the account lacks an active project.
//
// Results:
//   - project ID: configured override, discovered project, or onboarded ID.
//   - error: transport failure, non-2xx status, or incomplete onboarding.
func EnsureProject(
	ctx context.Context,
	accessToken string,
	options OnboardOptions,
) (string, error) {
	if override := strings.TrimSpace(options.Override); override != "" {
		return override, nil
	}

	resolved := normalizeOnboardOptions(options)
	loaded, err := callLoadCodeAssist(ctx, resolved, accessToken)
	if err != nil {
		return "", err
	}

	if loaded.CurrentTier != nil && loaded.CloudAICodeProject != "" {
		return string(loaded.CloudAICodeProject), nil
	}

	for _, tier := range loaded.IneligibleTiers {
		if tier.ReasonCode == reasonValidation {
			return "", requireVerification(tier.ValidationURL)
		}
	}

	tierID := selectOnboardTier(loaded)

	return pollOnboardUser(ctx, resolved, accessToken, tierID)
}

func normalizeOnboardOptions(options OnboardOptions) OnboardOptions {
	if options.HTTPClient == nil {
		options.HTTPClient = http.DefaultClient
	}

	if options.Logger == nil {
		options.Logger = slog.Default()
	}

	options.BaseURL = strings.TrimRight(strings.TrimSpace(options.BaseURL), "/")
	if options.BaseURL == "" {
		options.BaseURL = "https://daily-cloudcode-pa.googleapis.com"
	}

	options.UserAgent = strings.TrimSpace(options.UserAgent)
	if options.UserAgent == "" {
		options.UserAgent = ClientUserAgent(DefaultClientVersion)
	}

	if options.PollInterval <= 0 {
		options.PollInterval = defaultOnboardPollInterval
	}

	if options.MaxPollAttempts <= 0 {
		options.MaxPollAttempts = defaultOnboardPollAttempts
	}

	return options
}

func callLoadCodeAssist(
	ctx context.Context,
	options OnboardOptions,
	accessToken string,
) (onboardLoadResponse, error) {
	encoded, err := json.Marshal(onboardLoadRequest{Metadata: defaultCodeAssistMetadata()})
	if err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"load_encode",
			"err",
			err,
		)

		return onboardLoadResponse{}, fmt.Errorf("encode loadCodeAssist request: %w", err)
	}

	body, err := postCodeAssistJSON(
		ctx,
		options,
		"/v1internal:loadCodeAssist",
		accessToken,
		encoded,
		errLoadCodeAssistStatus,
	)
	if err != nil {
		return onboardLoadResponse{}, err
	}

	var decoded onboardLoadResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"load_decode",
			"err",
			err,
		)

		return onboardLoadResponse{}, fmt.Errorf("decode loadCodeAssist response: %w", err)
	}

	return decoded, nil
}

func selectOnboardTier(loaded onboardLoadResponse) string {
	if loaded.CurrentTier != nil && strings.TrimSpace(loaded.CurrentTier.ID) != "" {
		return strings.TrimSpace(loaded.CurrentTier.ID)
	}

	for _, tier := range loaded.AllowedTiers {
		if tier.IsDefault && strings.TrimSpace(tier.ID) != "" {
			return strings.TrimSpace(tier.ID)
		}
	}

	for _, tier := range loaded.AllowedTiers {
		if strings.TrimSpace(tier.ID) != "" {
			return strings.TrimSpace(tier.ID)
		}
	}

	return defaultOnboardTierID
}

func pollOnboardUser(
	ctx context.Context,
	options OnboardOptions,
	accessToken string,
	tierID string,
) (string, error) {
	encoded, err := json.Marshal(onboardUserRequest{
		TierID:   tierID,
		Metadata: defaultCodeAssistMetadata(),
	})
	if err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"onboard_encode",
			"err",
			err,
		)

		return "", fmt.Errorf("encode onboardUser request: %w", err)
	}

	for attempt := range options.MaxPollAttempts {
		body, err := postCodeAssistJSON(
			ctx,
			options,
			"/v1internal:onboardUser",
			accessToken,
			encoded,
			errOnboardUserStatus,
		)
		if err != nil {
			return "", err
		}

		var operation onboardOperationResponse
		if err := json.Unmarshal(body, &operation); err != nil {
			options.Logger.ErrorContext(
				ctx,
				"adapter.antigravity.onboard_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
				"step",
				"onboard_decode",
				"err",
				err,
			)

			return "", fmt.Errorf("decode onboardUser response: %w", err)
		}

		if operation.Done {
			if operation.Response != nil && operation.Response.CloudAICodeProject != "" {
				return string(operation.Response.CloudAICodeProject), nil
			}

			options.Logger.ErrorContext(
				ctx,
				"adapter.antigravity.onboard_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
				"step",
				"onboard_empty_project",
				"err",
				errNoCodeAssistProject,
			)

			return "", errNoCodeAssistProject
		}

		if attempt+1 == options.MaxPollAttempts {
			break
		}

		if err := waitOnboardPollInterval(ctx, options); err != nil {
			return "", err
		}
	}

	options.Logger.ErrorContext(
		ctx,
		"adapter.antigravity.onboard_failed",
		"concern",
		"adapter.providers.antigravity.oauth",
		"step",
		"onboard_timeout",
		"err",
		errOnboardIncomplete,
	)

	return "", errOnboardIncomplete
}

func waitOnboardPollInterval(ctx context.Context, options OnboardOptions) error {
	timer := time.NewTimer(options.PollInterval)
	select {
	case <-ctx.Done():
		timer.Stop()
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"onboard_canceled",
			"err",
			ctx.Err(),
		)

		return fmt.Errorf("wait for Code Assist onboarding: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func postCodeAssistJSON(
	ctx context.Context,
	options OnboardOptions,
	path string,
	accessToken string,
	encoded []byte,
	statusErr error,
) ([]byte, error) {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		options.BaseURL+path,
		bytes.NewReader(encoded),
	)
	if err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"create_request",
			"err",
			err,
		)

		return nil, fmt.Errorf("create Code Assist request: %w", err)
	}

	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", options.UserAgent)
	response, err := options.HTTPClient.Do(request)
	if err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"transport",
			"err",
			err,
		)

		return nil, fmt.Errorf("call Code Assist %s: %w", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, projectResponseLimit))
	if err != nil {
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"read_body",
			"err",
			err,
		)

		return nil, fmt.Errorf("read Code Assist response: %w", err)
	}

	if response.StatusCode == http.StatusForbidden {
		if err := verificationFromError(body); err != nil {
			return nil, err
		}
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		wrapped := fmt.Errorf("%w: HTTP %d", statusErr, response.StatusCode)
		options.Logger.ErrorContext(
			ctx,
			"adapter.antigravity.onboard_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"step",
			"status",
			"err",
			wrapped,
		)

		return nil, wrapped
	}

	return body, nil
}
