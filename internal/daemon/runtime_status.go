package daemon

import (
	"net"
	"sort"
	"strings"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/config"
	"google.golang.org/grpc/connectivity"
)

const semanticBackendEnumPrefix = "SEMANTIC_BACKEND_"

func (r *runtimeServices) statusSnapshot() *clydev1.GetDaemonStatusResponse {
	cfg := r.currentConfig.Load()
	semantic := &clydev1.SemanticStatus{
		IngestionEnabled: cfg.Conversation.Semantic.FeedsEngine(),
		SearchEnabled:    cfg.Conversation.Semantic.AnswersSearch(),
		Connection:       clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_DISABLED,
		Backend:          protoSemanticBackend(cfg.Conversation.Semantic.Backend),
		EnabledBackends:  protoSemanticBackends(cfg.Conversation.Semantic.EnabledBackends()),
	}
	syncStatus := r.semanticSync.syncStatus()
	semantic.Detail = statusMetricsProto(
		semanticDetailMetrics(cfg.Conversation.Semantic, syncStatus),
	)
	semantic.Detail = append(
		semantic.Detail,
		statusMetricsProto(r.semanticBackendMetrics(cfg.Conversation.Semantic))...,
	)
	if len(cfg.Conversation.Semantic.Backends) == 0 {
		semantic.Detail = append(
			semantic.Detail,
			statusMetricsProto(r.semantic.embeddingWaitingMetrics())...,
		)
	}

	if cfg.Conversation.Semantic.UsesEngine() {
		semantic.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_UNAVAILABLE
		if r.semantic != nil {
			r.semantic.readStatus(semantic)
		}
	}

	listeners := make([]*clydev1.BoundListenerStatus, 0)

	for name, listener := range map[string]net.Listener{
		listenerNameDaemon:        r.listener,
		listenerNameAdapter:       r.adapterListener,
		listenerNameAdapterCursor: r.adapterCursorListener,
	} {
		if listener != nil {
			listeners = append(listeners, boundListenerStatus(name, listener.Addr()))
		}
	}

	for name, listener := range r.adapterExtraListeners {
		if listener != nil {
			listeners = append(
				listeners,
				boundListenerStatus(adapterCustomListenerKey(name), listener.Addr()),
			)
		}
	}

	for id, sockets := range r.mitmListeners {
		for _, socket := range sockets {
			listeners = append(listeners, boundListenerStatus("mitm."+id, socket.Addr()))
		}
	}

	for id, sockets := range r.mitmPacketConns {
		for _, socket := range sockets {
			listeners = append(listeners, boundListenerStatus("mitm."+id, socket.LocalAddr()))
		}
	}

	sort.Slice(
		listeners,
		func(i, j int) bool {
			if listeners[i].GetName() != listeners[j].GetName() {
				return listeners[i].GetName() < listeners[j].GetName()
			}

			if listeners[i].GetNetwork() != listeners[j].GetNetwork() {
				return listeners[i].GetNetwork() < listeners[j].GetNetwork()
			}

			return listeners[i].GetAddress() < listeners[j].GetAddress()
		},
	)
	var profiling *clydev1.BoundListenerStatus
	if r.pprofListener != nil {
		profiling = boundListenerStatus(listenerNamePProf, r.pprofListener.Addr())
	}

	cursorRawIndexingEnabled := cfg.Conversation.Cursor.RawIndexingEnabled()

	return &clydev1.GetDaemonStatusResponse{
		Semantic:                 semantic,
		Listeners:                listeners,
		Profiling:                profiling,
		CursorRawIndexingEnabled: &cursorRawIndexingEnabled,
		Process:                  statusMetricsProto(daemonProcessMetrics(syncStatus)),
	}
}

func protoSemanticBackend(backend config.ConversationSemanticBackend) clydev1.SemanticBackend {
	if backend == config.ConversationSemanticBackendLocal {
		return clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL
	}

	return clydev1.SemanticBackend_SEMANTIC_BACKEND_MILVUS
}

func protoSemanticBackends(
	backends []config.ConversationSemanticBackend,
) []clydev1.SemanticBackend {
	out := make([]clydev1.SemanticBackend, 0, len(backends))
	for _, backend := range backends {
		out = append(out, protoSemanticBackend(backend))
	}

	return out
}

func semanticBackendName(backend clydev1.SemanticBackend) string {
	return strings.ToLower(strings.TrimPrefix(backend.String(), semanticBackendEnumPrefix))
}

func semanticConnectionName(connection clydev1.SemanticConnectionState) string {
	return strings.ToLower(strings.TrimPrefix(connection.String(), "SEMANTIC_CONNECTION_STATE_"))
}

func boundListenerStatus(name string, addr net.Addr) *clydev1.BoundListenerStatus {
	return &clydev1.BoundListenerStatus{Name: name, Network: addr.Network(), Address: addr.String()}
}

func (r *conversationSemanticRuntime) readStatus(snapshot *clydev1.SemanticStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot.Attempts = r.attempts
	if !r.nextRetry.IsZero() {
		nextRetry := r.nextRetry.Unix()
		snapshot.NextRetryUnix = &nextRetry
	}

	if r.connecting {
		snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_CONNECTING
	} else if r.registered {
		snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_READY
		if r.connectionState != nil {
			switch r.connectionState.GetState() {
			case connectivity.Idle:
				snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_IDLE
			case connectivity.Connecting:
				snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_CONNECTING
			case connectivity.Ready:
				snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_READY
			case connectivity.TransientFailure:
				snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_UNAVAILABLE
			case connectivity.Shutdown:
				snapshot.Connection = clydev1.SemanticConnectionState_SEMANTIC_CONNECTION_STATE_SHUTDOWN
			}
		}
	}
}
