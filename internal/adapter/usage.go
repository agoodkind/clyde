package adapter

import (
	"context"
	"errors"
	"net/http"

	"goodkind.io/clyde/internal/adapter/errcontract"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
)

const usagePath = "/v1/usage/me"

func (s *Server) handleUsage(ctx context.Context, hctx *handlerCtx) error {
	if hctx.Request.Method != http.MethodGet {
		return newAdapterError(adapterErrorMethodNotAllowed, "GET required")
	}

	if s.token == "" {
		return newAdapterError(adapterErrorAuthFailed, "configure an adapter token to read usage")
	}

	var ids []resolver.ProviderID

	for _, id := range s.providerRegistry.IDs() {
		if s.allowsProvider(ctx, id) {
			ids = append(ids, id)
		}
	}

	if len(ids) != 1 {
		return adapterErrInvalidRequest("select a listener with exactly one enabled provider", nil)
	}

	providerID := ids[0]
	backend, err := s.providerRegistry.Lookup(providerID)
	if err != nil {
		return adapterErrInternal("resolve usage provider", err)
	}

	reader, ok := backend.(quota.UsageReader)
	if !ok {
		return newAdapterError(adapterErrorUnsupportedBackend, "provider does not report usage")
	}

	snapshot, err := reader.ReadUsage(ctx)
	if err != nil {
		return usageReadError(providerID, err)
	}

	body, err := adapteropenai.MarshalUsageLimits(snapshot, clock.Now())
	if err != nil {
		return usageReadError(providerID, err)
	}

	clydeingress.SetHTTPHeaders(hctx.Correlation, hctx.Writer.Header())
	hctx.Writer.Header().Set("Cache-Control", "no-store")
	writeJSON(hctx.Writer, body)

	return nil
}

type usageUpstreamError interface {
	UsageFailure() (int, errcontract.UpstreamCodeClass, string, string)
}

func usageReadError(providerID resolver.ProviderID, err error) *adapterError {
	var upstream usageUpstreamError
	if errors.As(err, &upstream) {
		status, class, code, message := upstream.UsageFailure()

		return mapUpstreamForFamily(
			adapterRouteOpenAI,
			providerID.String(),
			status,
			class,
			code,
			message,
		)
	}

	return adapterErrUpstreamFailed(
		providerID.String(),
		"could not read current account limits",
		err,
	)
}
