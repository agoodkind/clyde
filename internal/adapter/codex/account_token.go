package codex

import (
	"context"
	"errors"
	"strings"

	"goodkind.io/clyde/internal/authprofile"
)

var errLoginChanged = errors.New("codex login changed during quota refresh")

// AccountToken reads the quota credentials together. A profile import may
// replace the account before the previous token expires.
//
// Results:
//   - token: current bearer from the selected profile.
//   - accountID: account identifier from the same credential file.
//   - error: missing identity, file read failure or token refresh failure.
func (m *AuthManager) AccountToken(ctx context.Context) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	doc, err := m.readAuthFile(ctx)
	if err != nil {
		return "", "", err
	}

	if strings.TrimSpace(doc.tokens.accountID) == "" {
		return "", "", authprofile.ErrAccountIDUnavailable
	}

	token, err := m.tokenFromFileLocked(ctx, doc)
	if err != nil {
		return "", "", err
	}

	if token != doc.tokens.accessToken {
		// Refresh can adopt a different login from disk while acquiring the file lock.
		doc, err = m.readAuthFile(ctx)
		if err != nil {
			return "", "", err
		}

		if token != doc.tokens.accessToken {
			return "", "", errLoginChanged
		}
	}

	return token, strings.TrimSpace(doc.tokens.accountID), nil
}
