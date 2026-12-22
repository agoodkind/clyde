package config

import "errors"

const defaultMaxChatRequestBodyBytes = 32 << 20

var errInvalidChatRequestBodyLimit = errors.New(
	"adapter.max_chat_request_body_bytes must be zero or greater",
)

// ChatRequestBodyLimit returns the limit for Chat Completions and Responses.
//
// Omitting the setting selects 32 MiB. Zero disables the byte limit.
//
// Results:
//   - limit: maximum bytes per request or zero for unlimited uploads.
func (cfg AdapterConfig) ChatRequestBodyLimit() int64 {
	if cfg.MaxChatRequestBodyBytes == nil {
		return defaultMaxChatRequestBodyBytes
	}

	return *cfg.MaxChatRequestBodyBytes
}

func (cfg AdapterConfig) validateChatRequestBodyLimit() error {
	if cfg.ChatRequestBodyLimit() < 0 {
		return errInvalidChatRequestBodyLimit
	}

	return nil
}
