package geministore

import (
	"math"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

type genKVKey string

const (
	genKVRequestID        genKVKey = "request_id"
	genKVTrajectoryID     genKVKey = "trajectory_id"
	genKVCascadeID        genKVKey = "cascade_id"
	genKVRootCascadeID    genKVKey = "root_cascade_id"
	genKVTrajectorySource genKVKey = "trajectory_source"
)

const (
	protoFieldOne   int32 = 1
	protoFieldTwo   int32 = 2
	protoFieldThree int32 = 3
	protoFieldFour  int32 = 4
	protoFieldFive  int32 = 5
	protoFieldSix   int32 = 6
	protoFieldSeven int32 = 7
	protoFieldNine  int32 = 9
	protoField12    int32 = 12
	protoField18    int32 = 18
	protoField19    int32 = 19
	protoField20    int32 = 20
	protoField21    int32 = 21
	protoField24    int32 = 24
	protoField30    int32 = 30
	protoField35    int32 = 35
	protoField46    int32 = 46
	protoField140   int32 = 140
)

// TrajectoryMetadata stores decoded fields from trajectory_metadata_blob.
type TrajectoryMetadata struct {
	WorkspaceURI string
	CWDURI       string
	GitRepo      string
	GitRemoteURL string
	GitBranch    string
	CreatedAt    time.Time
	TrajectoryID string
	CascadeID    string
	ProjectID    string
}

// ParentReference stores fork lineage from the parent_references table.
type ParentReference struct {
	ParentTrajectoryID string
	BranchStepIndex    int
	ParentCascadeID    string
}

// GenerationMetadata stores model, token, and request identity from
// gen_metadata.
type GenerationMetadata struct {
	ModelSlug        string
	ModelDisplayName string
	ResponseID       string
	RequestID        string
	TrajectoryID     string
	CascadeID        string
	RootCascadeID    string
	TrajectorySource string
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
}

// DecodedStepMetadata stores timestamp, token, tool call, and request metadata
// from steps.metadata.
type DecodedStepMetadata struct {
	CreatedAt       time.Time
	StepUUID        string
	RequestID       string
	ResponseID      string
	ToolCallID      string
	ToolName        string
	ToolArgsJSON    string
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
}

// DecodedToolCall stores one tool call decoded from a PLANNER_RESPONSE step.
type DecodedToolCall struct {
	ID       string
	Name     string
	ArgsJSON string
}

// DecodedStepPayload stores fields decoded from steps.step_payload by step
// type.
type DecodedStepPayload struct {
	UserText             string
	SystemPromptSections []string
	AssistantText        string
	Thinking             string
	ResponseID           string
	ToolCalls            []DecodedToolCall
	ErrorMessage         string
	ErrorDetail          string
	ErrorRequestID       string
	ErrorHTTPStatus      int
	CheckpointSummary    string
	ToolOutputText       string
	ToolOutputSpillURI   string
}

// DecodeTrajectoryMetadataBlob decodes a trajectory_metadata_blob row.
//
// The wire decoder extracts workspace URIs, git branch metadata, creation
// timestamps, and cascade identifiers without requiring generated descriptors.
//
//	meta := DecodeTrajectoryMetadataBlob(rawBlob)
//	fmt.Println(meta.TrajectoryID, meta.GitBranch)
func DecodeTrajectoryMetadataBlob(data []byte) TrajectoryMetadata {
	meta := TrajectoryMetadata{
		WorkspaceURI: "",
		CWDURI:       "",
		GitRepo:      "",
		GitRemoteURL: "",
		GitBranch:    "",
		CreatedAt:    time.Time{},
		TrajectoryID: "",
		CascadeID:    "",
		ProjectID:    "",
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				decodeWorkspaceInfo(val, &meta)
			case protoFieldTwo:
				meta.CreatedAt = decodeProtoTimestamp(val)
			case protoFieldThree:
				meta.TrajectoryID = string(val)
			case protoFieldSix:
				meta.CascadeID = string(val)
			case protoFieldSeven:
				if meta.WorkspaceURI == "" {
					meta.WorkspaceURI = string(val)
				}
			case protoField18:
				meta.ProjectID = string(val)
			}
		},
	)

	return meta
}

func decodeWorkspaceInfo(data []byte, meta *TrajectoryMetadata) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				meta.WorkspaceURI = string(val)
			case protoFieldTwo:
				meta.CWDURI = string(val)
			case protoFieldThree:
				decodeGitRepoInfo(val, meta)
			case protoFieldFour:
				meta.GitBranch = string(val)
			}
		},
	)
}

func decodeGitRepoInfo(data []byte, meta *TrajectoryMetadata) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				meta.GitRepo = string(val)
			case protoFieldTwo:
				meta.GitRemoteURL = string(val)
			}
		},
	)
}

// DecodeParentReference decodes one row from parent_references.
//
// Antigravity writes fork lineage into parent_references with field 1 carrying
// the parent trajectory UUID, field 2 carrying the branch step index, and
// field 6 carrying the parent cascade UUID.
//
//	ref := DecodeParentReference(rawBlob)
//	fmt.Println(ref.ParentCascadeID, ref.BranchStepIndex)
func DecodeParentReference(data []byte) ParentReference {
	ref := ParentReference{
		ParentTrajectoryID: "",
		BranchStepIndex:    0,
		ParentCascadeID:    "",
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, varint uint64) {
			switch {
			case num == protoFieldOne && typ == protowire.BytesType:
				ref.ParentTrajectoryID = string(val)
			case num == protoFieldTwo && typ == protowire.VarintType:
				ref.BranchStepIndex = safeUint64ToInt(varint)
			case num == protoFieldSix && typ == protowire.BytesType:
				ref.ParentCascadeID = string(val)
			}
		},
	)

	return ref
}

// DecodeGenerationMetadata decodes one row from gen_metadata.
//
// Generation blobs record the served model slug, display name, token usage,
// response identifier, and key-value request metadata.
//
//	gen := DecodeGenerationMetadata(rawBlob)
//	fmt.Println(gen.ModelSlug, gen.RequestID)
func DecodeGenerationMetadata(data []byte) GenerationMetadata {
	meta := GenerationMetadata{
		ModelSlug:        "",
		ModelDisplayName: "",
		ResponseID:       "",
		RequestID:        "",
		TrajectoryID:     "",
		CascadeID:        "",
		RootCascadeID:    "",
		TrajectorySource: "",
		InputTokens:      0,
		OutputTokens:     0,
		CacheReadTokens:  0,
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num == protoFieldOne && typ == protowire.BytesType {
				decodeInnerGenerationMetadata(val, &meta)
			}
		},
	)

	return meta
}

func decodeInnerGenerationMetadata(data []byte, meta *GenerationMetadata) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldFour:
				decodeUsageAndResponseID(
					val,
					&meta.InputTokens,
					&meta.OutputTokens,
					&meta.CacheReadTokens,
					&meta.ResponseID,
				)
			case protoField19:
				meta.ModelSlug = string(val)
			case protoField20:
				key, value := decodeStringPair(val)
				applyGenerationKV(meta, key, value)
			case protoField21:
				meta.ModelDisplayName = string(val)
			}
		},
	)
}

func applyGenerationKV(meta *GenerationMetadata, key string, value string) {
	switch genKVKey(key) {
	case genKVRequestID:
		meta.RequestID = value
	case genKVTrajectoryID:
		meta.TrajectoryID = value
	case genKVCascadeID:
		meta.CascadeID = value
	case genKVRootCascadeID:
		meta.RootCascadeID = value
	case genKVTrajectorySource:
		meta.TrajectorySource = value
	}
}

// DecodeStepMetadata decodes a steps.metadata protobuf blob.
//
// Step metadata carries creation timestamps, tool call arguments, token usage,
// step UUIDs, and per-step request identifiers.
//
//	meta := DecodeStepMetadata(rawBlob)
//	fmt.Println(meta.StepUUID, meta.ToolName)
func DecodeStepMetadata(data []byte) DecodedStepMetadata {
	meta := DecodedStepMetadata{
		CreatedAt:       time.Time{},
		StepUUID:        "",
		RequestID:       "",
		ResponseID:      "",
		ToolCallID:      "",
		ToolName:        "",
		ToolArgsJSON:    "",
		InputTokens:     0,
		OutputTokens:    0,
		CacheReadTokens: 0,
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				meta.CreatedAt = decodeProtoTimestamp(val)
			case protoFieldFour:
				call := decodeToolCallMessage(val)
				meta.ToolCallID = call.ID
				meta.ToolName = call.Name
				meta.ToolArgsJSON = call.ArgsJSON
			case protoFieldNine:
				decodeUsageAndResponseID(
					val,
					&meta.InputTokens,
					&meta.OutputTokens,
					&meta.CacheReadTokens,
					&meta.ResponseID,
				)
			case protoField12:
				meta.StepUUID = string(val)
			case protoField35:
				meta.RequestID = string(val)
			}
		},
	)

	return meta
}

// DecodeStepPayload decodes the step-type-specific message inside
// steps.step_payload.
//
// Each step type selects a distinct wire field number for user prompts,
// planner responses, errors, checkpoints, or tool results.
//
//	payload := DecodeStepPayload(StepTypeUserInput, rawBlob)
//	fmt.Println(payload.UserText)
func DecodeStepPayload(stepType int, data []byte) DecodedStepPayload {
	payload := DecodedStepPayload{
		UserText:             "",
		SystemPromptSections: nil,
		AssistantText:        "",
		Thinking:             "",
		ResponseID:           "",
		ToolCalls:            nil,
		ErrorMessage:         "",
		ErrorDetail:          "",
		ErrorRequestID:       "",
		ErrorHTTPStatus:      0,
		CheckpointSummary:    "",
		ToolOutputText:       "",
		ToolOutputSpillURI:   "",
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch {
			case stepType == StepTypeUserInput && num == protoField19:
				decodeUserInputPayload(val, &payload)
			case stepType == StepTypePlannerResponse && num == protoField20:
				decodePlannerResponsePayload(val, &payload)
			case stepType == StepTypeError && num == protoField24:
				decodeErrorPayload(val, &payload)
			case stepType == StepTypeCheckpoint && num == protoField30:
				decodeCheckpointPayload(val, &payload)
			case stepType == StepTypeToolResult && num == protoField140:
				decodeToolResultPayload(val, &payload)
			}
		},
	)

	return payload
}

func decodeUserInputPayload(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldTwo:
				payload.UserText = string(val)
			case protoField12:
				decodeUserPromptConfig(val, payload)
			}
		},
	)
}

func decodeUserPromptConfig(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num == protoFieldOne && typ == protowire.BytesType {
				walkProtoFields(
					val,
					func(
						innerNum int32,
						innerTyp protowire.Type,
						innerVal []byte,
						_ uint64,
					) {
						if innerNum == protoField46 && innerTyp == protowire.BytesType {
							decodeSystemPromptSections(innerVal, payload)
						}
					},
				)
			}
		},
	)
}

func decodeSystemPromptSections(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num != protoFieldTwo || typ != protowire.BytesType {
				return
			}

			_, name := decodeStringPair(val)
			if strings.TrimSpace(name) != "" {
				payload.SystemPromptSections = append(payload.SystemPromptSections, name)
			}
		},
	)
}

func decodePlannerResponsePayload(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				payload.AssistantText = string(val)
			case protoFieldThree:
				payload.Thinking = string(val)
			case protoFieldSix:
				payload.ResponseID = string(val)
			case protoFieldSeven:
				call := decodeToolCallMessage(val)
				if call.Name != "" {
					payload.ToolCalls = append(payload.ToolCalls, call)
				}
			}
		},
	)
}

func decodeErrorPayload(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num != protoFieldThree || typ != protowire.BytesType {
				return
			}

			walkProtoFields(
				val,
				func(
					innerNum int32,
					innerTyp protowire.Type,
					innerVal []byte,
					varint uint64,
				) {
					switch {
					case innerNum == protoFieldOne && innerTyp == protowire.BytesType:
						payload.ErrorMessage = string(innerVal)
					case innerNum == protoFieldTwo && innerTyp == protowire.BytesType:
						payload.ErrorDetail = string(innerVal)
					case innerNum == protoFieldSix && innerTyp == protowire.BytesType:
						payload.ErrorRequestID = string(innerVal)
					case innerNum == protoFieldSeven && innerTyp == protowire.VarintType:
						payload.ErrorHTTPStatus = safeUint64ToInt(varint)
					}
				},
			)
		},
	)
}

func decodeCheckpointPayload(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num == protoFieldFive && typ == protowire.BytesType {
				payload.CheckpointSummary = string(val)
			}
		},
	)
}

func decodeToolResultPayload(data []byte, payload *DecodedStepPayload) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if num != protoFieldTwo || typ != protowire.BytesType {
				return
			}

			walkProtoFields(
				val,
				func(innerNum int32, innerTyp protowire.Type, innerVal []byte, _ uint64) {
					if innerTyp != protowire.BytesType {
						return
					}

					switch innerNum {
					case protoFieldOne:
						payload.ToolOutputText = string(innerVal)
					case protoFieldSeven:
						payload.ToolOutputSpillURI = string(innerVal)
					}
				},
			)
		},
	)
}

func decodeToolCallMessage(data []byte) DecodedToolCall {
	call := DecodedToolCall{
		ID:       "",
		Name:     "",
		ArgsJSON: "",
	}

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				call.ID = string(val)
			case protoFieldTwo:
				call.Name = string(val)
			case protoFieldThree:
				call.ArgsJSON = string(val)
			}
		},
	)

	return call
}

func decodeUsageAndResponseID(
	data []byte,
	inputTokens *int,
	outputTokens *int,
	cacheReadTokens *int,
	responseID *string,
) {
	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, varint uint64) {
			switch {
			case num == protoFieldTwo && typ == protowire.VarintType:
				*inputTokens = safeUint64ToInt(varint)
			case num == protoFieldThree && typ == protowire.VarintType:
				*outputTokens = safeUint64ToInt(varint)
			case num == protoFieldFive && typ == protowire.VarintType:
				*cacheReadTokens = safeUint64ToInt(varint)
			case num == protoFieldSeven && typ == protowire.BytesType:
				*responseID = string(val)
			}
		},
	)
}

func decodeStringPair(data []byte) (string, string) {
	first := ""
	second := ""

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, val []byte, _ uint64) {
			if typ != protowire.BytesType {
				return
			}

			switch num {
			case protoFieldOne:
				first = string(val)
			case protoFieldTwo:
				second = string(val)
			}
		},
	)

	return first, second
}

func decodeProtoTimestamp(data []byte) time.Time {
	var seconds int64
	var nanos int64

	walkProtoFields(
		data,
		func(num int32, typ protowire.Type, _ []byte, varint uint64) {
			if typ != protowire.VarintType {
				return
			}

			switch num {
			case protoFieldOne:
				seconds = safeUint64ToInt64(varint)
			case protoFieldTwo:
				nanos = safeUint64ToInt64(varint)
			}
		},
	)

	if seconds <= 0 {
		return time.Time{}
	}

	return time.Unix(seconds, nanos).UTC()
}

func safeUint64ToInt(val uint64) int {
	if val > math.MaxInt {
		return math.MaxInt
	}

	return int(val)
}

func safeUint64ToInt64(val uint64) int64 {
	if val > math.MaxInt64 {
		return math.MaxInt64
	}

	return int64(val)
}

func walkProtoFields(
	data []byte,
	visit func(num int32, typ protowire.Type, bytesVal []byte, varintVal uint64),
) {
	remaining := data
	for len(remaining) > 0 {
		num, typ, tagLen := protowire.ConsumeTag(remaining)
		if tagLen < 0 {
			return
		}

		remaining = remaining[tagLen:]
		switch typ {
		case protowire.VarintType:
			val, valLen := protowire.ConsumeVarint(remaining)
			if valLen < 0 {
				return
			}

			visit(int32(num), typ, nil, val)
			remaining = remaining[valLen:]
		case protowire.BytesType:
			val, valLen := protowire.ConsumeBytes(remaining)
			if valLen < 0 {
				return
			}

			visit(int32(num), typ, val, 0)
			remaining = remaining[valLen:]
		case protowire.Fixed32Type:
			_, valLen := protowire.ConsumeFixed32(remaining)
			if valLen < 0 {
				return
			}

			remaining = remaining[valLen:]
		case protowire.Fixed64Type:
			_, valLen := protowire.ConsumeFixed64(remaining)
			if valLen < 0 {
				return
			}

			remaining = remaining[valLen:]
		case protowire.StartGroupType:
			valLen := protowire.ConsumeFieldValue(num, typ, remaining)
			if valLen < 0 {
				return
			}

			remaining = remaining[valLen:]
		case protowire.EndGroupType:
			return
		default:
			return
		}
	}
}

// FormatSystemPromptSections formats decoded prompt section names for
// --system-prompts exports.
//
// An empty section slice returns an empty string so callers skip emitting a
// synthetic system message when no prompt sections exist.
//
//	text := FormatSystemPromptSections([]string{"identity", "tools"})
//	fmt.Println(text) // Antigravity prompt sections: identity, tools
func FormatSystemPromptSections(sections []string) string {
	if len(sections) == 0 {
		return ""
	}

	return "Antigravity prompt sections: " + strings.Join(sections, ", ")
}
