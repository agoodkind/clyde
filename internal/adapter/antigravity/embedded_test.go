package antigravity_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
)

func TestGeminiEmbeddedError(t *testing.T) {
	const status = `{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"7s"}]}`
	const envelope = `{"error":` + status + `}`

	for _, input := range []string{
		envelope,
		"data: " + envelope + "\n\n",
		"event: error\ndata: " + status + "\n\n",
		"data: {\"response\":" + envelope + "}\n\n",
	} {
		var events streamRecorder
		_, err := antigravity.ReadStream(t.Context(), strings.NewReader(input), &events)
		var upstream *antigravity.UpstreamError
		if !errors.As(err, &upstream) || upstream.Status != 429 ||
			upstream.Code != "RESOURCE_EXHAUSTED" ||
			upstream.Message != "quota exhausted" ||
			upstream.RetryAfter != 7*time.Second {
			t.Errorf("embedded error %s returned %v", input, err)
		}
	}
}
