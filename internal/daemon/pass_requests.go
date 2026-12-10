package daemon

import (
	"context"

	"goodkind.io/clyde/internal/config"
)

// ConversationPassRequest reports completion of a requested worker pass.
type ConversationPassRequest chan<- error

type conversationPassRequests struct {
	refresh <-chan ConversationPassRequest
	sync    func(config.ConversationSemanticBackend) <-chan ConversationPassRequest
}

type conversationPassRequestsKey struct{}

// WithConversationPassRequests supplies a schedule for the raw index and
// semantic workers.
//
// Pass nil for a worker to use its configured periodic schedule. A caller can
// send a buffered result channel to request a pass and wait for its result.
//
// For example, configure a manual raw index schedule in a fixture:
//
//	refresh := make(chan daemon.ConversationPassRequest)
//	ctx = daemon.WithConversationPassRequests(ctx, refresh, nil)
//	go runWorker(ctx)
//	done := make(chan error, 1)
//	refresh <- done
//	if err := <-done; err != nil {
//		return err
//	}
func WithConversationPassRequests(
	ctx context.Context,
	refresh <-chan ConversationPassRequest,
	sync func(config.ConversationSemanticBackend) <-chan ConversationPassRequest,
) context.Context {
	return context.WithValue(
		ctx,
		conversationPassRequestsKey{},
		conversationPassRequests{refresh: refresh, sync: sync},
	)
}

func requestedConversationPasses(ctx context.Context) conversationPassRequests {
	requests, _ := ctx.Value(conversationPassRequestsKey{}).(conversationPassRequests)

	return requests
}

func runRequestedConversationPasses(
	ctx context.Context,
	requests <-chan ConversationPassRequest,
	run func(context.Context) error,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case completion, ok := <-requests:
			if !ok {
				return
			}

			err := run(ctx)
			select {
			case completion <- err:
			case <-ctx.Done():
				return
			}
		}
	}
}
