package oauthcredentials

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type fileStore struct {
	credentialsDir  string
	credentialsFile string
	now             time.Time
}

func (s fileStore) Source() Source {
	return SourceFile
}

func (s fileStore) Read(_ context.Context) ReadResult {
	path := s.credentialsFile
	if path == "" {
		path = filepath.Join(s.credentialsDir, ".credentials.json")
	}

	// #nosec G304 -- path is resolved from a configured credentials directory or validated profile store path.
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReadResult{
				Source:          SourceFile,
				KeychainAccount: "",
				Tokens:          nil,
				Present:         false,
				Err:             nil,
				Metadata: Metadata{
					AccessTokenPresent:  false,
					RefreshTokenPresent: false,
					ExpiresAtPresent:    false,
					ExpiresAt:           0,
					Expired:             false,
					HasInferenceScope:   false,
					Scopes:              nil,
					Fingerprint:         "",
					FileMtime:           0,
				},
			}
		}

		return ReadResult{
			Source:          SourceFile,
			KeychainAccount: "",
			Err:             fmt.Errorf("read %s: %w", path, err),
			Tokens:          nil,
			Present:         false,
			Metadata: Metadata{
				AccessTokenPresent:  false,
				RefreshTokenPresent: false,
				ExpiresAtPresent:    false,
				ExpiresAt:           0,
				Expired:             false,
				HasInferenceScope:   false,
				Scopes:              nil,
				Fingerprint:         "",
				FileMtime:           0,
			},
		}
	}

	fileMtime := int64(0)
	if info, statErr := os.Stat(path); statErr == nil {
		fileMtime = info.ModTime().UnixNano()
	}

	tokens, metadata, parseErr := parseBlob(data, s.now, fileMtime)

	return ReadResult{
		Source:          SourceFile,
		KeychainAccount: "",
		Tokens:          tokens,
		Present:         tokens != nil,
		Err:             parseErr,
		Metadata:        metadata,
	}
}
