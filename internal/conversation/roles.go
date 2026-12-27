package conversation

import "strings"

// SplitRoles parses the role filter for search and export.
//
// It trims whitespace around each role and discards empty entries.
// For example, "user, assistant" selects these roles:
//
//	["user", "assistant"]
func SplitRoles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	parts := strings.Split(raw, ",")

	roles := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roles = append(roles, trimmed)
		}
	}

	return roles
}
