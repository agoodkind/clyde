package daemon

import (
	"context"
	"fmt"
	"log/slog"

	"goodkind.io/clyde/internal/adapter"
	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openaiimport"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/clyde/internal/mitm/capture"
)

func initAdapter(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	stats *providerStatsRecorder,
	store *capture.Store,
	group *livetrack.Group,
	dispatcher *authprofile.Dispatcher,
) (*adapter.Server, error) {
	fileKey, err := cfg.Adapter.ResolveOpenAIFileKey()
	if err != nil {
		log.WarnContext(ctx, "daemon.adapter.openai_file_key_invalid", "err", err)

		return nil, fmt.Errorf("adapter OpenAI file key: %w", err)
	}

	deps := adapter.Deps{
		ScratchDir:             ensureScratchDir,
		RequestEvents:          stats.record,
		RuntimeLogging:         adapter.NewRuntimeLogging(cfg.Logging),
		GetAuth:                authLookupFromDispatcher(dispatcher),
		AuthDispatcher:         dispatcher,
		RawResponsesCompaction: codexCompactionSplitter(cfg),
		CaptureStore:           store,
		ReplyStore:             replay.DefaultStore(),
		Files:                  files.DefaultStore().WithOpenAI(fileKey, nil),
		Responses:              responsestore.Default(),
		OpenAIResponses:        openaiimport.NewClient(fileKey, nil),
		Group:                  group,
	}
	server, err := adapter.New(ctx, cfg.Adapter, cfg.Logging, deps, log)
	if err != nil {
		log.WarnContext(
			ctx,
			"daemon.adapter.init_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"err",
			err,
		)

		return nil, fmt.Errorf("adapter init: %w", err)
	}

	return server, nil
}
