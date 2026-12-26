package clidriver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/resolver"
)

// ACP accepts these inputs only when opening a session.
type sessionInputs struct {
	workspace    string
	instructions string
	tools        [sha256.Size]byte
}

type conversationTurn struct {
	permit chan struct{}
	users  int
}

func (d *Driver) lockConversation(ctx context.Context, conversationID string) (func(), error) {
	d.mu.Lock()
	turn := d.turns[conversationID]
	if turn == nil {
		turn = &conversationTurn{permit: make(chan struct{}, 1), users: 0}
		d.turns[conversationID] = turn
	}

	turn.users++
	d.mu.Unlock()

	select {
	case turn.permit <- struct{}{}:
		return func() {
			<-turn.permit
			d.releaseConversation(conversationID, turn)
		}, nil
	case <-ctx.Done():
		d.releaseConversation(conversationID, turn)
		err := ctx.Err()
		d.log.WarnContext(ctx, "antigravity.cli.turn_wait_cancelled", "err", err)

		return nil, fmt.Errorf("wait for agy conversation: %w", err)
	}
}

func (d *Driver) releaseConversation(conversationID string, turn *conversationTurn) {
	d.mu.Lock()
	defer d.mu.Unlock()

	turn.users--
	if turn.users == 0 {
		delete(d.turns, conversationID)
	}
}

func resolveSessionInputs(req resolver.ResolvedRequest) (sessionInputs, error) {
	var inputs sessionInputs
	inputs.workspace = cmp.Or(strings.TrimSpace(req.Cursor.WorkspacePath), acpDefaultSessionWorkDir)
	inputs.instructions = extractSystemPrompt(req)
	if len(req.OpenAI.Tools) > 0 {
		definitions, err := json.Marshal(req.OpenAI.Tools)
		if err != nil {
			slog.Warn("antigravity.cli.invalid_tools", "count", len(req.OpenAI.Tools))

			return inputs, fmt.Errorf("encode tool declarations: %w", err)
		}

		inputs.tools = sha256.Sum256(definitions)
	}

	return inputs, nil
}

func (session *activeSession) close(ctx context.Context, client *ACPClient) error {
	if session.activeTurn != nil {
		session.activeTurn.setWriter(nil)
		session.activeTurn.cancel()
	}

	if session.bridge != nil {
		err := session.bridge.Close("antigravity.cli.session_reset")
		if err != nil {
			slog.WarnContext(ctx, "antigravity.cli.bridge_close_failed", "err", err)

			return fmt.Errorf("close agy tool bridge: %w", err)
		}
	}

	err := client.CloseSession(ctx, session.sessionID)
	if err != nil {
		slog.WarnContext(ctx, "antigravity.cli.session_close_failed", "err", err)

		return fmt.Errorf("close agy session: %w", err)
	}

	return nil
}
