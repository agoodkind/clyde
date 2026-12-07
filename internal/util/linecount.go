package util

import "bytes"

// CountLines returns the number of lines in body.
//
// It counts newline bytes and adds one for a final line without a newline.
//
// For example:
//
//	CountLines([]byte("a\nb")) == 2
//	CountLines([]byte("a\nb\n")) == 2
func CountLines(body []byte) int {
	if len(body) == 0 {
		return 0
	}

	count := bytes.Count(body, []byte("\n"))
	if body[len(body)-1] != '\n' {
		count++
	}

	return count
}
