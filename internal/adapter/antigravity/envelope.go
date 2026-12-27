package antigravity

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/clock"
)

// EnvelopeMetadata supplies identity values that the Code Assist API requires.
type EnvelopeMetadata struct {
	Model          string
	Project        string
	ConversationID string
	SessionID      string
	UnixMillis     int64
	UUID           string
	Step           int
	Turn           int
	Execution      int
	Labels         *CodeAssistLabels
}

// NewCodeAssistEnvelope adds Code Assist identity fields to a request body.
//
// It rejects empty wire model names before generating the request identifier.
//
// Results:
//   - envelope: CodeAssistEnvelope with model, project, agent ID, and session.
//   - error: InvalidRequestError when metadata omits a model name.
func NewCodeAssistEnvelope(
	body GenerateContentRequest,
	metadata EnvelopeMetadata,
) (CodeAssistEnvelope, error) {
	if strings.TrimSpace(metadata.Model) == "" {
		return CodeAssistEnvelope{}, invalid("Antigravity requires a model name")
	}

	requestUUID := metadata.UUID
	if requestUUID == "" {
		requestUUID = replay.NewID()
	}

	metadata.UUID = requestUUID

	return CodeAssistEnvelope{
		Model:       metadata.Model,
		Project:     metadata.Project,
		UserAgent:   "antigravity",
		RequestType: "agent",
		RequestID:   newRequestID(metadata),
		Request: CodeAssistRequest{
			SessionID:              metadata.SessionID,
			Labels:                 normalizeLabels(metadata),
			ContinuationToken:      "",
			GenerateContentRequest: body,
		},
	}, nil
}

const (
	labelBoolFalse = "false"
	labelBoolTrue  = "true"
)

func generationIdentity(conversationID string, identity WireIdentity) (string, string, string) {
	if identity.HasRequestLabels {
		trajectoryID := cliUUID("trajectory:" + conversationID)

		return cliUUID(conversationID), trajectoryID, cliSessionID(conversationID)
	}

	return conversationID, "", conversationID
}

func normalizeLabels(metadata EnvelopeMetadata) *CodeAssistLabels {
	if metadata.Labels == nil {
		return nil
	}

	out := *metadata.Labels
	if out.CascadeID == "" {
		out.CascadeID = metadata.ConversationID
	}

	if out.RootCascadeID == "" {
		out.RootCascadeID = out.CascadeID
	}

	if out.TrajectoryID == "" {
		out.TrajectoryID = metadata.UUID
	}

	if out.LastExecutionID == "" && out.CascadeID != "" {
		out.LastExecutionID = cliUUID(
			fmt.Sprintf("execution:%s:%d", out.CascadeID, max(metadata.Execution, 1)),
		)
	}

	if out.LastStepIndex == "" {
		out.LastStepIndex = strconv.Itoa(max(metadata.Step-1, 0))
	}

	if out.RequestID == "" {
		out.RequestID = fmt.Sprintf("%s-%d", out.TrajectoryID, max(metadata.Turn, 0))
	}

	if out.UsedClaude == "" {
		out.UsedClaude = labelBoolFalse
	}

	if out.UsedClaudeConservative == "" {
		out.UsedClaudeConservative = labelBoolFalse
	}

	if out.UsedNonGeminiModel == "" {
		out.UsedNonGeminiModel = labelBoolFalse
	}

	return &out
}

// cliSessionID converts a conversation identifier into a deterministic signed
// 64-bit decimal integer string matching the Antigravity CLI sessionId shape.
func cliSessionID(conversationID string) string {
	trimmed := strings.TrimSpace(conversationID)
	if _, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return trimmed
	}

	sum := sha256.Sum256([]byte(trimmed))
	raw := binary.BigEndian.Uint64(sum[:8])
	value := int64(raw & math.MaxInt64)
	if raw > math.MaxInt64 {
		value = -value
	}

	return strconv.FormatInt(value, 10)
}

// cliUUID normalizes an identifier into a canonical lowercase UUID string.
// Valid hyphenated UUIDs pass through unchanged; other identifiers map
// deterministically to a version-4-shaped UUID derived from SHA-256.
func cliUUID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if isCanonicalUUID(trimmed) {
		return strings.ToLower(trimmed)
	}

	sum := sha256.Sum256([]byte(trimmed))
	const (
		uuidVersionMask  = 0x0f
		uuidVersion4Bits = 0x40
		uuidVariantMask  = 0x3f
		uuidVariantBits  = 0x80
	)

	sum[6] = (sum[6] & uuidVersionMask) | uuidVersion4Bits
	sum[8] = (sum[8] & uuidVariantMask) | uuidVariantBits

	return fmt.Sprintf(
		"%08x-%04x-%04x-%04x-%012x",
		sum[0:4],
		sum[4:6],
		sum[6:8],
		sum[8:10],
		sum[10:16],
	)
}

func isCanonicalUUID(value string) bool {
	const (
		uuidLen      = 36
		uuidDashPos1 = 8
		uuidDashPos2 = 13
		uuidDashPos3 = 18
		uuidDashPos4 = 23
	)

	if len(value) != uuidLen {
		return false
	}

	for idx := range len(value) {
		char := value[idx]
		switch idx {
		case uuidDashPos1, uuidDashPos2, uuidDashPos3, uuidDashPos4:
			if char != '-' {
				return false
			}
		default:
			isDigit := char >= '0' && char <= '9'
			isLower := char >= 'a' && char <= 'f'
			isUpper := char >= 'A' && char <= 'F'
			if !isDigit && !isLower && !isUpper {
				return false
			}
		}
	}

	return true
}

func newRequestID(metadata EnvelopeMetadata) string {
	requestUUID := metadata.UUID
	if requestUUID == "" {
		requestUUID = replay.NewID()
	}

	unixMillis := metadata.UnixMillis
	if unixMillis == 0 {
		unixMillis = clock.Now().UnixMilli()
	}

	return fmt.Sprintf(
		"agent/%s/%d/%s/%d",
		metadata.ConversationID,
		unixMillis,
		requestUUID,
		metadata.Step,
	)
}
