package content

import "strings"

// FileInput identifies an upload or supplies inline content.
type FileInput struct {
	FileID   string `json:"file_id,omitempty"`
	FileData string `json:"file_data,omitempty"`
	FileURL  string `json:"file_url,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// Inline returns the MIME type and base64 payload for a resolved file.
//
// The provider reads the payload after the adapter validates the encoding.
//
// Results:
//   - mime, data, valid: inline content or false when the data URL is missing.
func (file *FileInput) Inline() (string, string, bool) {
	if file == nil {
		return "", "", false
	}

	header, data, valid := strings.Cut(file.FileData, ",")
	if !valid || data == "" {
		return "", "", false
	}

	mimeType, valid := strings.CutPrefix(header, "data:")
	if !valid {
		return "", "", false
	}

	mimeType, valid = strings.CutSuffix(mimeType, ";base64")

	return mimeType, data, valid && mimeType != ""
}
