package codex

import (
	"bytes"
	"encoding/json"

	"goodkind.io/clyde/codexwire"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/transcript"
)

// Responses projection omits opaque checkpoints. Recover them at their original
// positions while retaining the adapter's file substitutions and tool names.
// Saved cross-provider history already excludes provider-specific items.
func (p *Provider) restoreCLIItems(
	raw json.RawMessage,
	projected []codexwire.InputItem,
) ([]codexwire.InputItem, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return projected, nil
	}

	if !bytes.Contains(raw, []byte(`"encrypted_content"`)) &&
		!bytes.Contains(raw, []byte("compaction")) {
		return projected, nil
	}

	var items []savedItem
	if json.Unmarshal(raw, &items) != nil {
		return nil, invalidCLIInput("invalid Codex history")
	}

	cfg := p.builderConfig()

	result := make([]codexwire.InputItem, 0, len(items))
	for index := range items {
		item := &items[index]
		switch item.Type {
		case openai.ResponsesInputTypeCompaction, "compaction_summary",
			string(transcript.CompactedContextItemKindContextCompaction):
			checkpoint, err := item.cliCheckpoint()
			if err != nil {
				return nil, err
			}

			result = append(result, checkpoint)
		case string(transcript.CompactedContextItemKindCompactionTrigger):
			return nil, invalidCLIInput(
				"Codex CLI cannot generate an encrypted compaction checkpoint",
			)
		case openai.ResponsesInputTypeReasoning:
			if item.Encrypted != "" && item.ID == "" &&
				cfg.RoundTripEncrypted != RoundTripEncryptedDrop {
				return nil, invalidCLIInput("encrypted reasoning requires an item ID")
			}

			result = appendReplayParts(
				result,
				item.replayParts(),
				cfg.InboundThinkingMaterialization,
				cfg,
			)
		default:
			if item.Role == string(codexChatRoleSystem) ||
				item.Role == string(codexChatRoleDeveloper) ||
				item.Type == openai.ResponsesInputTypeAdditionalTools {
				continue
			}

			if len(projected) == 0 || (item.Role == "" && item.CallID == "") {
				return nil, invalidCLIInput("cannot match Codex history to projected messages")
			}

			result = append(result, projected[0])
			projected = projected[1:]
		}
	}

	if len(projected) != 0 {
		return nil, invalidCLIInput("incomplete Codex history")
	}

	return result, nil
}

func (item *savedItem) cliCheckpoint() (codexwire.InputItem, error) {
	var checkpoint codexwire.InputItem
	checkpoint.Type = codexwire.ItemType(item.Type)
	if item.Type == "compaction_summary" {
		checkpoint.Type = openai.ResponsesInputTypeCompaction
	}

	if checkpoint.Type == openai.ResponsesInputTypeCompaction && item.Encrypted == "" {
		return checkpoint, invalidCLIInput("compaction requires encrypted_content")
	}

	checkpoint.ID = item.ID
	checkpoint.EncryptedContent = item.Encrypted

	return checkpoint, nil
}
