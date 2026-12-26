package anthropic

import "goodkind.io/clyde/internal/adapter/openai"

// AttachmentSupport reports the formats that this provider accepts.
//
// The adapter resolves file references only for authenticated requests.
//
// Results:
//   - options: supported media formats for inline content.
func (*Provider) AttachmentSupport() openai.AttachmentOptions {
	return openai.AttachmentOptions{
		Store:       nil,
		AllowPDF:    true,
		AllowMedia:  false,
		AllowImages: true,
	}
}
