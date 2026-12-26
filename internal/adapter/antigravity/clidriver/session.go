package clidriver

import (
	"context"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/clitransport"
)

func (session *activeSession) Close(ctx context.Context) {
	client := session.worker.ACPClient
	cleanup, cancel := clitransport.CleanupContext(ctx)
	defer cancel()
	if session.interrupt {
		client.cancelSession(cleanup, session.sessionID)
	}

	if session.bridge != nil {
		if err := session.bridge.Close("antigravity.cli.request_done"); err != nil {
			slog.WarnContext(cleanup, "antigravity.cli.bridge_close_failed", "err", err)
		}
	}

	select {
	case <-client.Done():
		return
	default:
	}

	if err := client.CloseSession(cleanup, session.sessionID); err != nil {
		slog.WarnContext(cleanup, "antigravity.cli.session_close_failed", "err", err)
	}
}
