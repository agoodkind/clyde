package mitmcontrib

import (
	"fmt"
	"net/http"
	"runtime"

	"goodkind.io/clyde/internal/providerid"
	"goodkind.io/clyde/internal/wireseed"
)

const (
	seedStreamURL     = "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse"
	seedClientVersion = "2.42.0"
)

var seedBodyKeys = []string{
	"model",
	"project",
	"request",
	"requestId",
	"requestType",
	"userAgent",
}

var seedModels = []string{
	"gemini-helium-low",
	"gemini-helium-medium",
	"gemini-helium-high",
	"gemini-helium-xhigh",
	"gemini-3.1-pro-high",
	"gemini-3-flash",
	"gemini-2.5-pro",
	"gemini-2.5-flash",
}

// WireSeed returns built-in Antigravity Code Assist request shapes for an
// empty wire baseline.
//
// Each shape records the Antigravity Hub User-Agent header, top-level
// envelope keys, and representative Gemini model identifiers without
// credentials or prompt text.
//
// Results:
//   - seed: wireseed.Seed keyed under the Gemini/Antigravity MITM provider.
func WireSeed() wireseed.Seed {
	userAgent := fmt.Sprintf(
		"antigravity/hub/%s (aidev_client; os_type=%s; arch=%s)",
		seedClientVersion,
		runtime.GOOS,
		runtime.GOARCH,
	)
	headers := []wireseed.Header{
		{Name: "User-Agent", Value: userAgent},
		{Name: "Content-Type", Value: "application/json"},
	}

	shapes := make([]wireseed.Shape, 0, len(seedModels))
	for _, model := range seedModels {
		shapes = append(
			shapes,
			wireseed.Shape{
				Method:   http.MethodPost,
				URL:      seedStreamURL,
				Headers:  headers,
				BodyKeys: seedBodyKeys,
				Model:    model,
			},
		)
	}

	return wireseed.Seed{
		Provider: providerid.ProviderGemini.String(),
		Shapes:   shapes,
	}
}
