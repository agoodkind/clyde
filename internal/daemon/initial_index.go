package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/conversation/vectorsearch"
)

type initialIndexProgress func(completed int, total int)

const initialIndexHeartbeatInterval = 5 * time.Second

type initialSemanticClient interface {
	conversationSemanticClient
	Close() error
}

// initialSemanticConnection adapts the in-process client to the Close method
// the initial index calls.
type initialSemanticConnection struct {
	*vectorsearch.Client
}

func (connection initialSemanticConnection) Close() error {
	if err := connection.Client.Close(context.Background()); err != nil {
		slog.Warn(
			"daemon.initial_index.semantic_close_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("close initial semantic client: %w", err)
	}

	return nil
}

var dialInitialSemantic = func(ctx context.Context, semanticCfg config.ConversationSemanticConfig) (
	initialSemanticClient,
	error,
) {
	// The Milvus client retries an unreachable address until its context ends.
	openCtx, cancel := context.WithTimeout(ctx, semanticDialRegisterTimeout)
	defer cancel()
	client, err := OpenConversationSearchClient(openCtx, semanticCfg)
	if err != nil {
		return nil, err
	}

	return initialSemanticConnection{Client: client}, nil
}

// RunInitialConversationIndex builds the first raw conversation cache during
// native daemon installation. It reports the decision and the result on output so an
// operator can see whether the install performed indexing.
//
// A present cache means the daemon already completed an initial index. The
// daemon's normal background refresh remains responsible for later changes.
func RunInitialConversationIndex(
	ctx context.Context,
	output io.Writer,
	progress initialIndexProgress,
) error {
	if output == nil {
		output = io.Discard
	}

	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.initial_index.config_load_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("load config for initial conversation indexing: %w", err)
	}

	present, err := initialIndexPresent(ctx)
	if err != nil {
		return err
	}

	if present {
		_, _ = fmt.Fprintln(output, "Initial indexing: already complete")
		return nil
	}

	registry := newConversationRegistry()
	providers := registry.Providers()
	if len(providers) == 0 {
		_, _ = fmt.Fprintln(output, "Initial indexing: no raw conversation providers configured")
	}

	for _, provider := range providers {
		_, _ = fmt.Fprintf(
			output,
			"Initial indexing: discovering raw conversations from %s\n",
			provider,
		)
	}

	_, _ = fmt.Fprintln(output, "Initial indexing: starting raw conversation discovery")
	start := clock.Now()
	_, _ = fmt.Fprintf(
		output,
		"Initial indexing: raw conversation discovery elapsed %s\n",
		clock.Since(start).Truncate(time.Second),
	)

	index := conversation.NewIndex(registry, cfg.Conversation)
	installRefresh := func(refreshCtx context.Context) error {
		return index.RefreshWithReason(refreshCtx, conversation.RefreshReasonInstall)
	}
	if err := refreshInitialConversationIndex(ctx, output, start, installRefresh); err != nil {
		return err
	}

	for _, provider := range providers {
		_, _ = fmt.Fprintf(
			output,
			"Initial indexing: finished raw conversation discovery for %s\n",
			provider,
		)
	}

	records, err := index.List(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(output, "Initial indexing: failed: %v\n", err)
		return fmt.Errorf("list initial conversation index: %w", err)
	}

	if progress != nil {
		progress(0, len(records))

		for completed := range records {
			progress(completed+1, len(records))
		}
	}

	if cfg.Conversation.Semantic.FeedsEngine() {
		var err error
		_, err = runInitialSemanticIndex(ctx, cfg, index, output)
		if err != nil {
			return err
		}
	}

	_, _ = fmt.Fprintf(output, "Initial indexing: complete with %d conversations\n", len(records))

	return nil
}

func initialIndexPresent(ctx context.Context) (bool, error) {
	present, err := conversation.CachePresent()
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.initial_index.cache_check_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"path",
			conversation.CachePath(),
			"err",
			err,
		)

		return false, fmt.Errorf("check conversation index cache: %w", err)
	}

	return present, nil
}

func refreshInitialConversationIndex(
	ctx context.Context,
	output io.Writer,
	start time.Time,
	refresh func(context.Context) error,
) error {
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.ErrorContext(
					ctx,
					"daemon.initial_index.heartbeat_panic",
					"concern",
					"conversation.index",
					"component",
					"daemon",
					"err",
					fmt.Errorf("panic: %v", recovered),
				)
			}
		}()
		writeInitialIndexHeartbeats(heartbeatCtx, output, start, initialIndexHeartbeatInterval)
	}()
	defer func() {
		stopHeartbeat()
		<-heartbeatDone
	}()
	if err := refresh(ctx); err != nil {
		_, _ = fmt.Fprintf(output, "Initial indexing: raw conversation discovery failed: %v\n", err)
		slog.WarnContext(
			ctx,
			"daemon.initial_index.raw_refresh_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("refresh initial conversation index: %w", err)
	}

	return nil
}

func writeInitialIndexHeartbeats(
	ctx context.Context,
	output io.Writer,
	start time.Time,
	interval time.Duration,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case at := <-ticker.C:
			_, _ = fmt.Fprintf(
				output,
				"Initial indexing: raw conversation discovery elapsed %s\n",
				at.Sub(start).Truncate(time.Second),
			)
		case <-ctx.Done():
			return
		}
	}
}

func runInitialSemanticIndex(
	ctx context.Context,
	cfg *config.Config,
	index conversationSemanticIndex,
	output io.Writer,
) (bool, error) {
	semantic := cfg.Conversation.Semantic
	if semantic.MilvusEmbeddingIdleOnly &&
		semantic.DefaultBackend() == config.ConversationSemanticBackendMilvus {
		_, _ = fmt.Fprintln(
			output,
			"Initial indexing: the daemon will embed Milvus content when idle",
		)

		return false, nil
	}

	contentKinds, err := SemanticContentKinds(semantic)
	if err != nil {
		return false, err
	}

	client, err := dialInitialSemantic(ctx, cfg.Conversation.Semantic)
	if err != nil {
		_, _ = fmt.Fprintf(
			output,
			"Initial indexing: semantic indexing skipped because semantic service is unavailable: %v\n",
			err,
		)

		return false, nil
	}

	defer func() { _ = client.Close() }()
	worker := newConversationSemanticSyncWorker(
		index,
		func() conversationSemanticClient { return client },
		cfg.Conversation.Semantic.CollectionID,
		slog.Default(),
		contentKinds,
	)
	worker.emptyStore = newEmptyConversationStore(
		cfg.Conversation.Semantic.CollectionID,
		contentKinds,
	)
	worker.loadEmptyDelivered(ctx)
	if err := worker.runPass(ctx); err != nil {
		_, _ = fmt.Fprintf(output, "Initial indexing: semantic indexing failed: %v\n", err)
		slog.WarnContext(
			ctx,
			"daemon.initial_index.semantic_pass_failed",
			"concern",
			"conversation.index",
			"component",
			"daemon",
			"err",
			err,
		)

		return false, fmt.Errorf("run initial semantic indexing pass: %w", err)
	}

	return true, nil
}
