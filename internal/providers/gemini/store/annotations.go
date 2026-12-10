package geministore

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// AnnotationMetadata stores user-edited metadata parsed from an Antigravity
// annotations/<uuid>.pbtxt file.
type AnnotationMetadata struct {
	Title    string
	Archived bool
}

// ReadAnnotationFile reads and parses one annotations/<uuid>.pbtxt file.
//
// Missing files return zero metadata with ok=false and nil error so callers
// can treat optional user annotations as absent without failing discovery.
//
//	meta, ok, err := ReadAnnotationFile("/path/to/annotations/uuid.pbtxt")
//	if err != nil {
//		return err
//	}
//	if ok {
//		fmt.Println(meta.Title, meta.Archived)
//	}
func ReadAnnotationFile(path string) (AnnotationMetadata, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AnnotationMetadata{Title: "", Archived: false}, false, nil
		}

		slog.Warn(
			"providers.gemini.store.annotation_read_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return AnnotationMetadata{Title: "", Archived: false}, false, fmt.Errorf(
			"read gemini annotation %s: %w",
			path,
			err,
		)
	}

	return ParseAnnotationPBTXT(data), true, nil
}

// ParseAnnotationPBTXT extracts title and archived fields from protobuf text
// format without relying on external schema descriptors.
//
// Only top-level title and archived fields are matched so nested messages
// inside the annotation file cannot override the conversation title.
//
//	meta := ParseAnnotationPBTXT([]byte(`title:"Demo" archived:true`))
//	fmt.Println(meta.Title, meta.Archived) // Demo true
func ParseAnnotationPBTXT(data []byte) AnnotationMetadata {
	text := string(data)
	meta := AnnotationMetadata{
		Title:    "",
		Archived: false,
	}

	if title, ok := extractPBTXTStringField(text, "title"); ok {
		meta.Title = strings.TrimSpace(title)
	}

	if archived, ok := extractPBTXTBoolField(text, "archived"); ok {
		meta.Archived = archived
	}

	return meta
}

func extractPBTXTStringField(text string, field string) (string, bool) {
	pos := findPBTXTFieldColon(text, field)
	if pos < 0 {
		return "", false
	}

	rest := strings.TrimLeft(text[pos:], " \t")
	if len(rest) == 0 || rest[0] != '"' {
		return "", false
	}

	end := 1
	escaped := false

	for end < len(rest) {
		char := rest[end]
		if escaped {
			escaped = false
			end++

			continue
		}

		if char == '\\' {
			escaped = true
			end++

			continue
		}

		if char == '"' {
			quoted := rest[:end+1]
			unquoted, err := strconv.Unquote(quoted)
			if err != nil {
				return rest[1:end], true
			}

			return unquoted, true
		}

		end++
	}

	return "", false
}

func extractPBTXTBoolField(text string, field string) (bool, bool) {
	pos := findPBTXTFieldColon(text, field)
	if pos < 0 {
		return false, false
	}

	rest := strings.TrimLeft(text[pos:], " \t")
	switch {
	case strings.HasPrefix(rest, "true"):
		return true, true
	case strings.HasPrefix(rest, "false"):
		return false, true
	default:
		return false, false
	}
}

func findPBTXTFieldColon(text string, field string) int {
	depth := 0
	inQuote := false
	escaped := false

	for index := range len(text) {
		char := text[index]
		if inQuote {
			inQuote, escaped = advancePBTXTQuote(char, escaped)

			continue
		}

		switch char {
		case '"':
			inQuote = true
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 {
				continue
			}

			if colonPos := matchPBTXTFieldAt(text, index, field); colonPos >= 0 {
				return colonPos
			}
		}
	}

	return -1
}

func advancePBTXTQuote(char byte, escaped bool) (bool, bool) {
	switch {
	case escaped:
		return true, false
	case char == '\\':
		return true, true
	case char == '"':
		return false, false
	default:
		return true, false
	}
}

func matchPBTXTFieldAt(text string, index int, field string) int {
	if !strings.HasPrefix(text[index:], field) {
		return -1
	}

	if index > 0 && isIdentChar(text[index-1]) {
		return -1
	}

	after := index + len(field)
	for after < len(text) && (text[after] == ' ' || text[after] == '\t') {
		after++
	}

	if after < len(text) && text[after] == ':' {
		return after + 1
	}

	return -1
}

func isIdentChar(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') ||
		(ch >= 'A' && ch <= 'Z') ||
		(ch >= '0' && ch <= '9') ||
		ch == '_'
}
