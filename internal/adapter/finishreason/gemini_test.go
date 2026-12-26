package finishreason_test

import (
	"testing"

	"goodkind.io/clyde/internal/adapter/finishreason"
)

func TestGeminiFinishReasons(t *testing.T) {
	for input, want := range map[string]string{
		"":                         "stop",
		"STOP":                     "stop",
		"OTHER":                    "stop",
		"MAX_TOKENS":               "length",
		"SAFETY":                   "content_filter",
		"RECITATION":               "content_filter",
		"BLOCKLIST":                "content_filter",
		"PROHIBITED_CONTENT":       "content_filter",
		"SPII":                     "content_filter",
		"IMAGE_SAFETY":             "content_filter",
		"IMAGE_PROHIBITED_CONTENT": "content_filter",
		"IMAGE_RECITATION":         "content_filter",
	} {
		if got := finishreason.FromGemini(input); got != want {
			t.Errorf("FromGemini(%q) = %q, want %q", input, got, want)
		}
	}
}
