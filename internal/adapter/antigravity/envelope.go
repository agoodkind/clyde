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
			GenerateContentRequest: body,
		},
	}, nil
}

const labelBoolFalse = "false"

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

	if out.LastExecutionID == "" {
		out.LastExecutionID = metadata.UUID
	}

	if out.LastStepIndex == "" {
		out.LastStepIndex = strconv.Itoa(metadata.Step)
	}

	if out.RequestID == "" {
		out.RequestID = fmt.Sprintf("%s-%d", out.TrajectoryID, metadata.Step)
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
