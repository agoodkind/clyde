package cursor

import (
	"strings"

	"goodkind.io/clyde/internal/adapter/render"
)

// NativePatchRepresentation selects the argument format for a patch tool.
//
// Cursor's legacy model aliases expect a JSON object with an input field.
// Native model routes accept the patch text directly.
//
// Example results
//   - clyde-codex-model uses JSON.
//   - gpt-model uses raw text.
func (r Request) NativePatchRepresentation() render.NativePatchRepresentation {
	if strings.HasPrefix(strings.TrimSpace(r.NormalizedModel), "clyde-codex-") {
		return render.NativePatchRepresentationJSON
	}

	return render.NativePatchRepresentationRaw
}
