package finishreason

type geminiFinishReason string

const (
	geminiFinishReasonUnset           geminiFinishReason = ""
	geminiFinishReasonStop            geminiFinishReason = "STOP"
	geminiFinishReasonMaxTokens       geminiFinishReason = "MAX_TOKENS"
	geminiFinishReasonSafety          geminiFinishReason = "SAFETY"
	geminiFinishReasonRecitation      geminiFinishReason = "RECITATION"
	geminiFinishReasonOther           geminiFinishReason = "OTHER"
	geminiFinishReasonBlocklist       geminiFinishReason = "BLOCKLIST"
	geminiFinishReasonProhibited      geminiFinishReason = "PROHIBITED_CONTENT"
	geminiFinishReasonSensitive       geminiFinishReason = "SPII"
	geminiFinishReasonImageSafety     geminiFinishReason = "IMAGE_SAFETY"
	geminiFinishReasonImageProhibited geminiFinishReason = "IMAGE_PROHIBITED_CONTENT"
	geminiFinishReasonImageRecitation geminiFinishReason = "IMAGE_RECITATION"
)

// FromGemini maps a Gemini candidate finish reason to an OpenAI value.
//
// The stream translator rejects malformed tool calls before this step.
//
// Results:
//   - "length": returned for MAX_TOKENS.
//   - "content_filter": returned for safety, privacy, and recitation blocks.
//   - "stop": returned for STOP, OTHER, or empty values.
func FromGemini(reason string) string {
	switch geminiFinishReason(reason) {
	case geminiFinishReasonMaxTokens:
		return string(codexFinishReasonLength)
	case geminiFinishReasonSafety, geminiFinishReasonRecitation,
		geminiFinishReasonBlocklist, geminiFinishReasonProhibited, geminiFinishReasonSensitive,
		geminiFinishReasonImageSafety, geminiFinishReasonImageProhibited, geminiFinishReasonImageRecitation:
		return string(codexFinishReasonContentFilter)
	case geminiFinishReasonUnset,
		geminiFinishReasonStop,
		geminiFinishReasonOther:
		return string(codexFinishReasonStop)
	default:
		return string(codexFinishReasonStop)
	}
}
