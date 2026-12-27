package daemon

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc/connectivity"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation/vectorsearch"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/clyde/internal/util"
)

// semanticDialRegisterTimeout bounds each dial-and-register attempt so a slow
// or wedged engine cannot stall boot or a retry tick indefinitely.
const semanticDialRegisterTimeout = 10 * time.Second

// The ingest writes fingerprint records to <state
// dir>/conversation-semantic/checkpoints/<collection>/.
const (
	conversationSemanticStateDirName = "conversation-semantic"
	conversationCheckpointDirName    = "checkpoints"
)

// ConversationCheckpointDir returns the directory that stores fingerprint
// record files for every conversation collection.
func ConversationCheckpointDir() string {
	return filepath.Join(
		config.DefaultStateDir(),
		conversationSemanticStateDirName,
		conversationCheckpointDirName,
	)
}

func semanticRetryDelay(failures uint32, jitter time.Duration) time.Duration {
	delay := 30 * time.Second
	for remaining := failures; remaining > 1 && delay < 5*time.Minute; remaining-- {
		delay = min(2*delay, 5*time.Minute)
	}

	return min(delay+max(jitter, 0), 5*time.Minute)
}

func semanticRetryDelayWithJitter(failures uint32) time.Duration {
	baseDelay := semanticRetryDelay(failures, 0)
	jitterValue, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(baseDelay/5)+1))
	if err != nil {
		return baseDelay
	}

	jitter := time.Duration(jitterValue.Int64())

	return semanticRetryDelay(failures, jitter)
}

// conversationSemanticRuntime owns the daemon's engine-backed semantic search
// connection. It is created whenever semantic search is configured, even when
// the engine is unreachable at boot: registration is retried in the background
// until it succeeds, and the search read path resolves the current client
// through currentSearchClient so a later success needs no reload. The livetrack
// registry tracks the semantic client after a successful connection. The daemon
// stops the retry and sync workers before it closes the client and releases the
// session. The control server can still use the client during a public drain.
type conversationSemanticRuntime struct {
	log       *slog.Logger
	connector semanticConnector
	registry  *livetrack.Registry[conversationSemanticConnectionMeta]
	meta      conversationSemanticConnectionMeta

	// retryDelay computes the wait after the failure count supplied to it. Tests
	// replace it to drive the real retry loop without waiting on production time.
	retryDelay func(failures uint32) time.Duration

	// attemptMu serializes registration attempts so the initial boot attempt
	// and the background retry loop never dial concurrently.
	attemptMu sync.Mutex

	// retryMu guards the retry worker's lifecycle handles below. retryCancel
	// stops the worker and retryDone closes once it has returned, so the
	// PhaseWorkers before-hook can wait the worker out before the connection
	// registry drains. Both stay nil until a retry worker starts.
	retryMu     sync.Mutex
	retryCancel context.CancelFunc
	retryDone   <-chan struct{}

	// mu guards the resolved-connection state below.
	mu              sync.Mutex
	closing         bool
	session         *livetrack.Session[conversationSemanticConnectionMeta]
	closer          *conversationSemanticConnectionCloser
	search          conversationSemanticSearchClient
	feeder          conversationSemanticClient
	registered      bool
	connecting      bool
	attempts        uint64
	nextRetry       time.Time
	connectionState semanticConnectionStateReader
}

type semanticConnectionStateReader interface {
	GetState() connectivity.State
}

// semanticConnection contains the search and ingestion clients and the functions
// that close them during shutdown or after a failed registration.
type semanticConnection struct {
	search     conversationSemanticSearchClient
	feeder     conversationSemanticClient
	connCloser io.Closer
	close      func() error
}

// semanticConnector dials the engine and registers the collection, returning a
// ready connection or an error. Production dials the lm-semantic-search daemon;
// tests inject a fake that fails and then succeeds.
type semanticConnector func(ctx context.Context) (semanticConnection, error)

type semanticConnectorError struct {
	cause error
}

func (e semanticConnectorError) Error() string {
	return "initialize semantic conversation search: " + e.cause.Error()
}

func (e semanticConnectorError) Unwrap() error {
	return e.cause
}

type conversationSemanticConnectionMeta struct {
	CollectionID string
}

var _ livetrack.Meta = conversationSemanticConnectionMeta{
	CollectionID: "",
}

// IsLivetrackMeta satisfies the livetrack.Meta constraint.
func (conversationSemanticConnectionMeta) IsLivetrackMeta() {}

type conversationSemanticConnectionCloser struct {
	closer io.Closer
	log    *slog.Logger
}

// Close closes the semantic-search daemon connection during livetrack drain.
func (c *conversationSemanticConnectionCloser) Close(reason string) error {
	if c == nil || c.closer == nil {
		return nil
	}

	return c.closeError(context.Background(), reason, c.closer.Close())
}

func (c *conversationSemanticConnectionCloser) closeWithContext(
	ctx context.Context,
	reason string,
) error {
	if c == nil || c.closer == nil {
		return nil
	}

	if client, ok := c.closer.(*semanticConnectionCloser); ok {
		return c.closeError(ctx, reason, client.closeWithContext(ctx))
	}

	return c.closeError(ctx, reason, c.closer.Close())
}

func (c *conversationSemanticConnectionCloser) closeError(
	ctx context.Context,
	reason string,
	err error,
) error {
	if err != nil {
		if c.log != nil {
			c.log.WarnContext(
				ctx,
				"daemon.conversation_semantic.grpc_close_failed",
				"concern",
				"conversation.semantic",
				"component",
				"daemon",
				"reason",
				reason,
				"err",
				err,
			)
		}

		return fmt.Errorf("close semantic search grpc connection: %w", err)
	}

	return nil
}

// semanticConnectionCloser closes the in-process Milvus client that serves both
// conversation search and conversation ingestion.
type semanticConnectionCloser struct {
	client *vectorsearch.Client
}

func (c *semanticConnectionCloser) Close() error {
	return c.closeWithContext(context.Background())
}

func (c *semanticConnectionCloser) closeWithContext(ctx context.Context) error {
	if c.client == nil {
		return nil
	}

	if err := c.client.Close(ctx); err != nil {
		slog.WarnContext(
			ctx,
			"daemon.conversation_semantic.client_close_failed",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"err",
			err,
		)

		return fmt.Errorf("close conversation semantic client: %w", err)
	}

	return nil
}

// GetState reports Ready. The in-process client has no gRPC connection to
// report.
func (c *semanticConnectionCloser) GetState() connectivity.State {
	return connectivity.Ready
}

// localEmbeddingAPIKey authenticates to a local embedding endpoint that needs
// no key. The OpenAI client refuses an empty key.
const localEmbeddingAPIKey = "local"

// conversationEmbeddingAPIKey reads the embedding API key from the named
// environment variable or key file. It returns localEmbeddingAPIKey when the
// config sets neither.
func conversationEmbeddingAPIKey(envName string, filePath string) (string, error) {
	if envName == "" && filePath == "" {
		return localEmbeddingAPIKey, nil
	}

	value, err := util.ReadSecretReference("embedding API key", envName, filePath)
	if err != nil {
		slog.Warn("daemon.embedding.credentials_invalid", "component", "daemon", "err", err)

		return "", fmt.Errorf("resolve embedding API key: %w", err)
	}

	return value, nil
}

// OpenConversationSearchClient opens the configured local or Milvus backend.
// Only the Milvus backend resolves the embedding API key.
func OpenConversationSearchClient(
	ctx context.Context,
	semanticCfg config.ConversationSemanticConfig,
) (*vectorsearch.Client, error) {
	return openConversationSearchClient(ctx, semanticCfg, ConversationCheckpointDir())
}

func openConversationSearchClient(
	ctx context.Context,
	semanticCfg config.ConversationSemanticConfig,
	checkpointDir string,
) (*vectorsearch.Client, error) {
	backend := vectorsearch.BackendMilvus
	if semanticCfg.Backend == config.ConversationSemanticBackendLocal {
		backend = vectorsearch.BackendLocal
	}

	apiKey := ""
	if backend == vectorsearch.BackendMilvus {
		resolved, err := conversationEmbeddingAPIKey(
			semanticCfg.EmbeddingAPIKeyEnv,
			semanticCfg.EmbeddingAPIKeyFile,
		)
		if err != nil {
			return nil, semanticConnectorError{cause: err}
		}

		apiKey = resolved
	}

	client, err := vectorsearch.Open(
		ctx,
		vectorsearch.Options{
			Backend:                 backend,
			LocalRoot:               semanticCfg.LocalRoot,
			MilvusAddress:           semanticCfg.MilvusAddress,
			MilvusDatabase:          semanticCfg.MilvusDatabase,
			MilvusLayout:            vectorsearch.Layout(semanticCfg.MilvusLayout),
			EmbeddingBaseURL:        semanticCfg.EmbeddingBaseURL,
			EmbeddingModel:          semanticCfg.EmbeddingModel,
			EmbeddingDimension:      semanticCfg.EmbeddingDimension,
			EmbeddingAPIKey:         apiKey,
			EmbeddingTimeout:        semanticCfg.EmbeddingRequestTimeout.AsDuration(),
			MilvusEmbeddingIdleOnly: semanticCfg.MilvusEmbeddingIdleOnly,
			QueryInstructionPrefix:  semanticCfg.QueryInstructionPrefix,
			DenseSearchParams:       semanticCfg.DenseSearchParams(),
			CheckpointDir:           checkpointDir,
		},
	)
	if err != nil {
		return nil, semanticConnectorError{cause: err}
	}

	return client, nil
}

// semanticConnectorFor builds the production connector. It opens one in-process
// client over Milvus and the embedding endpoint. That client answers
// conversation search when search is enabled and ingests conversations for the
// sync worker when ingestion is enabled. The runtime owns unavailable and
// recovered logging across repeated attempts.
func semanticConnectorFor(semanticCfg config.ConversationSemanticConfig) semanticConnector {
	semanticCfg.MilvusEmbeddingIdleOnly = semanticCfg.MilvusEmbeddingIdleOnly &&
		semanticCfg.FeedsEngine()

	return func(ctx context.Context) (semanticConnection, error) {
		failed := semanticConnection{search: nil, feeder: nil, connCloser: nil, close: nil}
		var client *vectorsearch.Client
		var err error
		if len(semanticCfg.Backends) > 0 {
			client, err = OpenConversationIngestionClient(ctx, semanticCfg)
		} else {
			client, err = OpenConversationSearchClient(ctx, semanticCfg)
		}

		if err != nil {
			return failed, err
		}

		closer := &semanticConnectionCloser{client: client}
		connection := semanticConnection{
			search:     nil,
			feeder:     nil,
			connCloser: closer,
			close:      closer.Close,
		}
		if semanticCfg.AnswersSearch() {
			connection.search = client
		}

		if semanticCfg.FeedsEngine() {
			connection.feeder = client
		}

		return connection, nil
	}
}

func startConversationSemanticRuntime(
	ctx context.Context,
	cfg *config.Config,
	log *slog.Logger,
	workers *livetrack.Group,
	storage *livetrack.Group,
) *conversationSemanticRuntime {
	// One connection serves both directions, so it is built when either one is
	// wanted. Which direction actually uses it is decided at the two call sites
	// that read from it.
	if cfg == nil || !cfg.Conversation.Semantic.UsesEngine() {
		return nil
	}

	if log == nil {
		log = slog.Default()
	}

	semanticCfg := cfg.Conversation.Semantic
	meta := conversationSemanticConnectionMeta{
		CollectionID: semanticCfg.CollectionID,
	}
	meta.IsLivetrackMeta()
	runtime := attachConversationSemanticRuntime(
		log,
		semanticConnectorFor(semanticCfg),
		storage,
		meta,
	)
	if len(semanticCfg.Backends) > 0 {
		runtime.startRegistrationWorker(ctx, workers, true)
		return runtime
	}

	if err := runtime.attemptRegister(ctx); err != nil {
		// A boot-time failure is transient (the engine is often briefly down
		// during a co-restart), so keep the runtime alive and retry in the
		// background rather than disabling search for the process life.
		log.WarnContext(
			ctx,
			"daemon.conversation_semantic.initial_register_failed",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"collection_id",
			semanticCfg.CollectionID,
			"retry_backoff_ms",
			semanticRetryDelay(1, 0).Milliseconds(),
			"err",
			err,
		)
		runtime.startRetryWorker(ctx, workers)
	} else {
		log.InfoContext(
			ctx,
			"daemon.conversation_semantic.started",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"collection_id",
			semanticCfg.CollectionID,
		)
	}

	return runtime
}

func attachConversationSemanticRuntime(
	log *slog.Logger,
	connector semanticConnector,
	storage *livetrack.Group,
	meta conversationSemanticConnectionMeta,
) *conversationSemanticRuntime {
	registry := livetrack.Attach[conversationSemanticConnectionMeta](
		storage,
		livetrack.MemberSpec{
			Phase:         livetrack.PhaseStorage,
			QuietRelevant: false,
			CancelNoWait:  false,
			SkipIdleGrace: false,
		},
		livetrack.Options[conversationSemanticConnectionMeta]{
			Component:     "daemon",
			Concern:       "conversation.semantic",
			Log:           log,
			PollEvery:     0,
			CloserGrace:   0,
			ParallelClose: false,
			Now:           nil,
		},
	)
	runtime := newConversationSemanticRuntime(log, connector, registry, meta)
	storage.AddHookBefore(
		livetrack.PhaseStorage,
		"conversation.semantic.close",
		runtime.closeRegisteredConnection,
	)

	return runtime
}

// newConversationSemanticRuntime builds the runtime around one connector and
// one already-attached livetrack registry, with no connection established yet.
// Registration is the caller's next step; until it succeeds the runtime resolves
// a nil search client, which the query path fails fast on.
func newConversationSemanticRuntime(
	log *slog.Logger,
	connector semanticConnector,
	registry *livetrack.Registry[conversationSemanticConnectionMeta],
	meta conversationSemanticConnectionMeta,
) *conversationSemanticRuntime {
	return &conversationSemanticRuntime{
		log:             log,
		connector:       connector,
		registry:        registry,
		meta:            meta,
		retryDelay:      semanticRetryDelayWithJitter,
		attemptMu:       sync.Mutex{},
		retryMu:         sync.Mutex{},
		retryCancel:     nil,
		retryDone:       nil,
		mu:              sync.Mutex{},
		closing:         false,
		session:         nil,
		closer:          nil,
		search:          nil,
		feeder:          nil,
		registered:      false,
		connecting:      false,
		attempts:        0,
		nextRetry:       time.Time{},
		connectionState: nil,
	}
}

// semanticRetryWorkerHookName names the lifecycle hook that stops the
// registration retry worker. It runs in PhaseWorkers, before the phase's
// members drain, so the worker is gone before the semantic connection registry
// closes.
const semanticRetryWorkerHookName = "conversation.semantic.retry_stop"

// installRetryStop creates the retry worker's context and completion channel and
// registers stopRetryWorker as a PhaseWorkers before-hook on the lifecycle group.
// Neither handle exists until the hook is installed, so the worker goroutine
// cannot be launched before the group owns its stop, and a drain that begins
// afterwards cancels and joins the worker inside the workers phase, before the
// semantic connection registry (a PhaseWorkers member) drains. A nil group has no
// owner, so nothing is created and the caller must start nothing.
func (r *conversationSemanticRuntime) installRetryStop(
	ctx context.Context,
	group *livetrack.Group,
) (context.Context, chan struct{}, bool) {
	if group == nil {
		return nil, nil, false
	}

	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	r.retryMu.Lock()
	r.retryCancel = cancel
	r.retryDone = done
	r.retryMu.Unlock()
	group.AddHookBefore(livetrack.PhaseWorkers, semanticRetryWorkerHookName, r.stopRetryWorker)

	return workerCtx, done, true
}

// startRetryWorker launches the background registration retry loop as a
// group-owned worker rather than a bare goroutine, and reports whether it
// started. The worker runs under a context the group's stop hook cancels, so
// reload and shutdown cancel the worker and wait for it to return before the
// semantic connection registry drains, and no retry can dial or register across
// that drain boundary. The daemon starts it before the control server accepts
// reload or rebind requests, so no drain can begin between the hook install and
// the goroutine launch.
func (r *conversationSemanticRuntime) startRetryWorker(
	ctx context.Context,
	group *livetrack.Group,
) bool {
	return r.startRegistrationWorker(ctx, group, false)
}

func (r *conversationSemanticRuntime) startRegistrationWorker(
	ctx context.Context,
	group *livetrack.Group,
	initial bool,
) bool {
	workerCtx, done, owned := r.installRetryStop(ctx, group)
	if !owned {
		r.log.WarnContext(
			ctx,
			"daemon.conversation_semantic.retry_start_skipped_unowned",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"collection_id",
			r.meta.CollectionID,
		)

		return false
	}

	go func() {
		defer close(done)
		defer r.cancelRetryWorker()
		defer func() {
			if recovered := recover(); recovered != nil {
				r.log.ErrorContext(
					workerCtx,
					"daemon.conversation_semantic.retry_panic",
					"concern",
					"conversation.semantic",
					"component",
					"daemon",
					"err",
					fmt.Sprintf("panic: %v", recovered),
				)
			}
		}()
		if initial {
			err := r.attemptRegister(workerCtx)
			if err == nil {
				return
			}

			r.log.WarnContext(
				workerCtx,
				"daemon.conversation_semantic.initial_register_failed",
				"collection_id",
				r.meta.CollectionID,
				"err",
				err,
			)
		}

		r.retryRegisterLoop(workerCtx)
	}()

	return true
}

// cancelRetryWorker cancels the retry worker's context. The worker calls it on
// return so a loop that ends on a successful registration releases its derived
// context, and stopRetryWorker calls it to stop a running worker. It is nil-safe
// and idempotent.
func (r *conversationSemanticRuntime) cancelRetryWorker() {
	r.retryMu.Lock()
	cancel := r.retryCancel
	r.retryMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// stopRetryWorker cancels the registration retry worker and waits for it to
// return, bounded by the drain context. It is the PhaseWorkers before-hook, so
// the wait completes before the connection registry drains. It is nil-safe,
// idempotent, and a no-op when no retry worker was ever started (the boot
// registration succeeded).
func (r *conversationSemanticRuntime) stopRetryWorker(ctx context.Context) error {
	if r == nil {
		return nil
	}

	r.retryMu.Lock()
	done := r.retryDone
	r.retryMu.Unlock()
	if done == nil {
		return nil
	}

	r.cancelRetryWorker()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		r.log.WarnContext(
			ctx,
			"daemon.conversation_semantic.retry_stop_timeout",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"collection_id",
			r.meta.CollectionID,
			"err",
			ctx.Err(),
		)

		return fmt.Errorf("wait for semantic registration retry worker: %w", ctx.Err())
	}
}

// attemptRegister dials the engine, registers the collection, and registers the
// grpc connection with livetrack, publishing the resolved client on success. It
// is idempotent: once registered, later calls return nil without dialing. The
// attempt is bounded by semanticDialRegisterTimeout so a wedged engine cannot
// block the caller.
func (r *conversationSemanticRuntime) attemptRegister(ctx context.Context) error {
	r.attemptMu.Lock()
	defer r.attemptMu.Unlock()

	r.mu.Lock()
	alreadyRegistered := r.registered
	r.mu.Unlock()
	if alreadyRegistered {
		return nil
	}

	r.mu.Lock()
	r.connecting = true
	r.attempts++
	r.nextRetry = time.Time{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.connecting = false
		r.mu.Unlock()
	}()

	attemptCtx, cancel := context.WithTimeout(ctx, semanticDialRegisterTimeout)
	defer cancel()
	connection, err := r.connector(attemptCtx)
	if err != nil {
		return err
	}

	registerErr := r.publishConnection(ctx, connection)
	if registerErr != nil {
		if connection.close != nil {
			if closeErr := connection.close(); closeErr != nil {
				r.log.WarnContext(
					ctx,
					"daemon.conversation_semantic.abandoned_connection_close_failed",
					"concern",
					"conversation.semantic",
					"component",
					"daemon",
					"err",
					closeErr,
				)
			}
		}

		return fmt.Errorf("register semantic search connection with livetrack: %w", registerErr)
	}

	return nil
}

func (r *conversationSemanticRuntime) publishConnection(
	ctx context.Context,
	connection semanticConnection,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return context.Canceled
	}

	closer := &conversationSemanticConnectionCloser{closer: connection.connCloser, log: r.log}
	session, err := r.registry.Register(ctx, "conversation.semantic.grpc", r.meta, closer)
	if err != nil {
		r.log.WarnContext(ctx, "daemon.conversation_semantic.register_failed", "err", err)

		return fmt.Errorf("register semantic search connection: %w", err)
	}

	r.session = session
	r.closer = closer
	r.search = connection.search
	r.feeder = connection.feeder
	r.registered = true
	r.connectionState, _ = connection.connCloser.(semanticConnectionStateReader)

	return nil
}

func (r *conversationSemanticRuntime) closeRegisteredConnection(ctx context.Context) error {
	r.mu.Lock()
	r.closing = true
	session, closer := r.session, r.closer
	r.session, r.closer = nil, nil
	r.search, r.feeder = nil, nil
	r.registered = false
	r.connectionState = nil
	r.mu.Unlock()

	if session == nil {
		return nil
	}

	const reason = "conversation.semantic.close"
	defer r.registry.Release(ctx, session, reason)

	return closer.closeWithContext(ctx, reason)
}

// retryRegisterLoop retries registration with bounded exponential backoff until
// it succeeds, the registry closes (reload or shutdown drain), or the context is
// done. A later success makes search work with no manual reload, and is logged
// once here rather than per attempt.
func (r *conversationSemanticRuntime) retryRegisterLoop(ctx context.Context) {
	attempts, registered := r.retryRegisterUntilReady(ctx)
	if !registered {
		return
	}

	r.log.InfoContext(
		ctx,
		"daemon.conversation_semantic.register_recovered",
		"concern",
		"conversation.semantic",
		"component",
		"daemon",
		"collection_id",
		r.meta.CollectionID,
		"attempt",
		attempts,
	)
}

// retryRegisterUntilReady runs the backoff loop and reports the attempt count
// and whether registration succeeded. It logs each failed retry at Debug and
// leaves the success event to its caller, keeping the loop free of Info events.
func (r *conversationSemanticRuntime) retryRegisterUntilReady(ctx context.Context) (int, bool) {
	defer func() {
		r.mu.Lock()
		r.nextRetry = time.Time{}
		r.mu.Unlock()
	}()
	failures := uint32(1)
	attempts := 0

	for {
		backoff := r.retryDelay(failures)
		r.mu.Lock()
		r.nextRetry = clock.Now().Add(backoff)
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return attempts, false
		case <-time.After(backoff):
		}

		attempts++
		err := r.attemptRegister(ctx)
		if err == nil {
			return attempts, true
		}

		if errors.Is(err, livetrack.ErrRegistryClosed) {
			r.log.DebugContext(
				ctx,
				"daemon.conversation_semantic.retry_stopped_registry_closed",
				"concern",
				"conversation.semantic",
				"component",
				"daemon",
				"attempt",
				attempts,
			)

			return attempts, false
		}

		r.log.DebugContext(
			ctx,
			"daemon.conversation_semantic.register_retry_failed",
			"concern",
			"conversation.semantic",
			"component",
			"daemon",
			"attempt",
			attempts,
			"backoff_ms",
			backoff.Milliseconds(),
			"err",
			err,
		)
		failures++
	}
}

// currentSearchClient returns the engine-backed search client when registration
// has succeeded, or nil while the engine is still unreachable. The control
// server resolves it per query so a background registration success is picked up
// with no reload.
func (r *conversationSemanticRuntime) currentSearchClient() conversationSemanticSearchClient {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.registered {
		return nil
	}

	return r.search
}

// syncClient returns the engine feeder surface for the background sync worker
// once registration has succeeded, or nil while the engine is unreachable.
func (r *conversationSemanticRuntime) syncClient() conversationSemanticClient {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.registered {
		return nil
	}

	return r.feeder
}

func (r *conversationSemanticRuntime) embeddingWaitingMetrics() []StatusMetric {
	client, ok := r.syncClient().(*vectorsearch.Client)
	if !ok {
		return nil
	}

	reason := client.EmbeddingWaitingReason()
	if reason == "" {
		return nil
	}

	return []StatusMetric{textMetric("semantic_sync.embedding_waiting_reason", reason)}
}
