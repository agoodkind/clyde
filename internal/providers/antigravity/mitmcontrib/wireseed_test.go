package mitmcontrib

import (
	"slices"
	"strings"
	"testing"
)

func TestWireSeedIncludesCodeAssistShapesAndHeliumModel(t *testing.T) {
	seed := WireSeed()
	if seed.Provider != "gemini" {
		t.Fatalf("Provider = %q, want gemini", seed.Provider)
	}

	if len(seed.Shapes) == 0 {
		t.Fatal("WireSeed returned no shapes")
	}

	foundHelium := false

	for _, shape := range seed.Shapes {
		if shape.Model == "gemini-helium-high" {
			foundHelium = true
		}

		if !slices.Contains(shape.BodyKeys, "request") ||
			!slices.Contains(shape.BodyKeys, "project") {
			t.Fatalf("shape body keys = %v, missing Code Assist envelope keys", shape.BodyKeys)
		}

		foundUA := false

		for _, header := range shape.Headers {
			if header.Name == "User-Agent" &&
				strings.HasPrefix(header.Value, "antigravity/hub/2.42.0 ") {
				foundUA = true
			}
		}

		if !foundUA {
			t.Fatalf(
				"shape headers = %+v, missing antigravity/hub/2.42.0 User-Agent",
				shape.Headers,
			)
		}
	}

	if !foundHelium {
		t.Fatal("WireSeed omitted gemini-helium-high")
	}
}
