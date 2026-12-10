package geministore

import (
	"encoding/json"
	"strings"

	"goodkind.io/clyde/internal/transcript"
)

type geminiToolDisplayInput struct {
	CommandLine   string                  `json:"CommandLine"`
	Command       string                  `json:"command"`
	Cmd           string                  `json:"cmd"`
	Input         string                  `json:"Input"`
	Path          string                  `json:"Path"`
	AbsolutePath  string                  `json:"AbsolutePath"`
	DirectoryPath string                  `json:"DirectoryPath"`
	TargetFile    string                  `json:"TargetFile"`
	FilePath      string                  `json:"file_path"`
	Query         string                  `json:"Query"`
	LowerQuery    string                  `json:"query"`
	Pattern       string                  `json:"Pattern"`
	LowerPattern  string                  `json:"pattern"`
	Prompt        string                  `json:"Prompt"`
	LowerPrompt   string                  `json:"prompt"`
	Message       string                  `json:"Message"`
	ScriptPath    string                  `json:"ScriptPath"`
	Description   string                  `json:"Description"`
	LowerDesc     string                  `json:"description"`
	TaskID        string                  `json:"TaskId"`
	URL           string                  `json:"url"`
	Questions     []geminiDisplayQuestion `json:"questions"`
}

type geminiDisplayQuestion struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

const estimatedLinesPerQuestion = 4

// ToolDisplayText returns the user-visible summary text and syntax language
// for one Antigravity or Gemini CLI tool call.
//
// Shell commands return a "bash" syntax hint, MCP tool calls preserve raw
// JSON arguments, and legacy overview.txt double-quoted arguments unwrap
// cleanly before display.
//
//	display, lang := ToolDisplayText("run_command", input)
//	fmt.Println(lang, display) // bash ls -la
func ToolDisplayText(name string, input transcript.ToolInputJSON) (string, string) {
	if input.Len() == 0 {
		return "", ""
	}

	trimmedName := strings.TrimSpace(name)
	if isMCPToolName(trimmedName) {
		return string(input.Raw), ""
	}

	var parsed geminiToolDisplayInput
	if err := json.Unmarshal(input.Raw, &parsed); err != nil {
		return string(input.Raw), ""
	}

	for _, shellCandidate := range []string{
		parsed.CommandLine,
		parsed.Command,
		parsed.Cmd,
	} {
		if cleaned := cleanToolArgString(shellCandidate); cleaned != "" {
			return cleaned, "bash"
		}
	}

	if questionText := formatGeminiQuestions(parsed.Questions); questionText != "" {
		return questionText, ""
	}

	for _, candidate := range []string{
		parsed.Path,
		parsed.AbsolutePath,
		parsed.DirectoryPath,
		parsed.TargetFile,
		parsed.FilePath,
		parsed.ScriptPath,
		parsed.Query,
		parsed.LowerQuery,
		parsed.Pattern,
		parsed.LowerPattern,
		parsed.Prompt,
		parsed.LowerPrompt,
		parsed.Message,
		parsed.URL,
		parsed.Input,
		parsed.TaskID,
		parsed.Description,
		parsed.LowerDesc,
	} {
		if cleaned := cleanToolArgString(candidate); cleaned != "" {
			return cleaned, ""
		}
	}

	return "", ""
}

func isMCPToolName(name string) bool {
	return strings.HasPrefix(name, "mcp_") || strings.HasPrefix(name, "mcp__")
}

func formatGeminiQuestions(questions []geminiDisplayQuestion) string {
	lines := make([]string, 0, len(questions)*estimatedLinesPerQuestion)
	for _, item := range questions {
		if asked := strings.TrimSpace(item.Question); asked != "" {
			lines = append(lines, asked)
		}

		for _, option := range item.Options {
			if trimmed := strings.TrimSpace(option); trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
	}

	return strings.Join(lines, "\n")
}

// cleanToolArgString unwraps double-quoted string values emitted by legacy
// Antigravity overview.txt logs (for example `"\"gemini --version\""`).
func cleanToolArgString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal([]byte(trimmed), &unquoted); err == nil {
			return strings.TrimSpace(unquoted)
		}
	}

	return trimmed
}
