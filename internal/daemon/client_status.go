package daemon

import (
	"context"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/conversation"
	"google.golang.org/protobuf/types/known/emptypb"
)

// RuntimeStatus is the passive semantic and listener snapshot returned by the daemon.
type RuntimeStatus struct {
	Semantic                 SemanticStatus        `json:"semantic"`
	Listeners                []BoundListenerStatus `json:"listeners"`
	Profiling                *BoundListenerStatus  `json:"profiling"`
	CursorRawIndexingEnabled *bool                 `json:"cursor_raw_indexing_enabled,omitempty"`
	Process                  []StatusMetric        `json:"process,omitempty"`
}

// SemanticStatus reports effective flags and the existing engine connection.
type SemanticStatus struct {
	IngestionEnabled bool                    `json:"ingestion_enabled"`
	SearchEnabled    bool                    `json:"search_enabled"`
	Backend          SemanticBackend         `json:"backend"`
	EnabledBackends  []SemanticBackend       `json:"enabled_backends,omitempty"`
	Connection       SemanticConnectionState `json:"connection"`
	NextRetryUnix    *int64                  `json:"next_retry_unix"`
	Attempts         uint64                  `json:"attempts"`
	Detail           []StatusMetric          `json:"detail,omitempty"`
}

// SemanticConnectionState is the wire enum's lowercase connection-state name.
type SemanticConnectionState string

// SemanticBackend is the wire enum's lowercase backend name.
type SemanticBackend string

// BoundListenerStatus identifies an address the daemon already bound.
type BoundListenerStatus struct {
	Name    string `json:"name"`
	Network string `json:"network"`
	Address string `json:"address"`
}

func currentRuntimeStatus(ctx context.Context) (*RuntimeStatus, error) {
	client, err := connectDaemon(ctx)
	if err != nil {
		return nil, err
	}

	defer func() { _ = client.conn.Close() }()
	rpcCtx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	response, err := client.rpc.GetDaemonStatus(rpcCtx, &emptypb.Empty{})
	if err != nil {
		return nil, daemonRPCError(rpcCtx, "get daemon status", err)
	}

	semantic := response.GetSemantic()

	result := &RuntimeStatus{
		Semantic: SemanticStatus{
			IngestionEnabled: semantic.GetIngestionEnabled(),
			SearchEnabled:    semantic.GetSearchEnabled(),
			Backend:          SemanticBackend(semanticBackendName(semantic.GetBackend())),
			EnabledBackends:  enabledSemanticBackendsFromProto(semantic),
			Connection: SemanticConnectionState(
				semanticConnectionName(semantic.GetConnection()),
			),
			NextRetryUnix: semantic.NextRetryUnix,
			Attempts:      semantic.GetAttempts(),
			Detail:        statusMetricsFromProto(semantic.GetDetail()),
		},
		Listeners:                make([]BoundListenerStatus, 0, len(response.GetListeners())),
		Profiling:                nil,
		CursorRawIndexingEnabled: response.CursorRawIndexingEnabled,
		Process:                  statusMetricsFromProto(response.GetProcess()),
	}
	for _, listener := range response.GetListeners() {
		result.Listeners = append(result.Listeners, listenerStatusFromProto(listener))
	}

	if response.GetProfiling() != nil {
		profiling := listenerStatusFromProto(response.GetProfiling())
		result.Profiling = &profiling
	}

	return result, nil
}

func listenerStatusFromProto(listener *clydev1.BoundListenerStatus) BoundListenerStatus {
	return BoundListenerStatus{
		Name:    listener.GetName(),
		Network: listener.GetNetwork(),
		Address: listener.GetAddress(),
	}
}

func enabledSemanticBackendsFromProto(semantic *clydev1.SemanticStatus) []SemanticBackend {
	raw := semantic.GetEnabledBackends()
	if len(raw) == 0 {
		if semantic.GetBackend() == clydev1.SemanticBackend_SEMANTIC_BACKEND_UNSPECIFIED {
			return nil
		}

		return []SemanticBackend{SemanticBackend(semanticBackendName(semantic.GetBackend()))}
	}

	out := make([]SemanticBackend, 0, len(raw))
	for _, backend := range raw {
		if backend == clydev1.SemanticBackend_SEMANTIC_BACKEND_UNSPECIFIED {
			continue
		}

		out = append(out, SemanticBackend(semanticBackendName(backend)))
	}

	return out
}

// AvailableSearchBackends queries the running daemon for the search backends
// configured to answer conversation queries.
//
// It reads the passive runtime status snapshot from the daemon control socket,
// returns an empty slice when indexed search is disabled, and filters the
// enabled backend list to unique valid backend identifiers.
//
// Example result:
//
//	["local"]
func AvailableSearchBackends(ctx context.Context) ([]conversation.SearchBackend, error) {
	runtimeStatus, err := currentRuntimeStatus(ctx)
	if err != nil {
		return nil, err
	}

	if !runtimeStatus.Semantic.SearchEnabled {
		return []conversation.SearchBackend{}, nil
	}

	seen := make(map[conversation.SearchBackend]bool, len(runtimeStatus.Semantic.EnabledBackends))
	backends := make([]conversation.SearchBackend, 0, len(runtimeStatus.Semantic.EnabledBackends))

	for _, raw := range runtimeStatus.Semantic.EnabledBackends {
		candidate := conversation.SearchBackend(raw)
		if candidate == "" || candidate.Validate() != nil || seen[candidate] {
			continue
		}

		seen[candidate] = true
		backends = append(backends, candidate)
	}

	return backends, nil
}
