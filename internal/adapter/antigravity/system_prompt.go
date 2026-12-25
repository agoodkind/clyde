package antigravity

import "strings"

const (
	identityMarker  = "<identity>"
	userRulesHeader = "<user_rules>\n" +
		"The following are user-defined rules that you MUST ALWAYS FOLLOW WITHOUT ANY EXCEPTION. " +
		"These rules take precedence over any other instructions.\n" +
		"<RULE[caller_instructions]>\n"
	userRulesFooter = "\n</RULE[caller_instructions]>\n</user_rules>"
)

func applySystemPromptPrefix(body *GenerateContentRequest, prefix string) {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" {
		return
	}

	if body.SystemInstruction == nil || len(body.SystemInstruction.Parts) == 0 {
		body.SystemInstruction = &content{
			Role:  roleUser,
			Parts: []part{textPart(trimmedPrefix)},
		}

		return
	}

	textParts := make([]string, 0, len(body.SystemInstruction.Parts))
	nonTextParts := make([]part, 0)

	for _, entry := range body.SystemInstruction.Parts {
		if entry.Text == nil {
			nonTextParts = append(nonTextParts, entry)

			continue
		}

		if strings.Contains(*entry.Text, identityMarker) ||
			strings.HasPrefix(strings.TrimSpace(*entry.Text), trimmedPrefix) {
			return
		}

		if trimmed := strings.TrimSpace(*entry.Text); trimmed != "" {
			textParts = append(textParts, trimmed)
		}
	}

	combined := trimmedPrefix
	if len(textParts) > 0 {
		combined = trimmedPrefix + "\n" + userRulesHeader +
			strings.Join(textParts, "\n\n") + userRulesFooter
	}

	parts := make([]part, 0, 1+len(nonTextParts))
	parts = append(parts, textPart(combined))
	parts = append(parts, nonTextParts...)

	body.SystemInstruction.Role = roleUser
	body.SystemInstruction.Parts = parts
}
