package capture

import (
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"goodkind.io/gklog/correlation"
)

// RecordStreamedJSON records a decoded upload.
//
// When body redaction applies, scan beyond the stored prefix for credentials.
//
// Capture layout:
//   - Request: original or redacted JSON up to the storage limit.
//   - Response: original or redacted content.
func (s *Store) RecordStreamedJSON(
	corr correlation.Context,
	exchange Exchange,
	file io.ReadSeeker,
	raw bool,
) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		slog.Warn("capture.request_rewind_failed", "request_id", corr.RequestID, "err", err)

		return
	}

	headers := exchange.RequestHeaders.Clone()
	headers.Del("Content-Encoding")
	headers.Del("Content-Length")
	exchange.RequestHeaders, _ = RedactHTTP(headers, nil)
	prefix := NewCappedBuffer(s.cfg.MaxBodyBytes)
	var scan captureScan
	if s.cfg.RedactionDisabled {
		if _, err := io.Copy(prefix, file); err != nil {
			slog.Warn("capture.request_read_failed", "request_id", corr.RequestID, "err", err)

			return
		}

		exchange.RequestBody = prefix.Bytes()
	} else {
		scan = scanJSONCapture(io.TeeReader(file, prefix), headers)
		exchange.RequestBody = scan.body(prefix, headers, raw)
	}

	exchange.ResponseHeaders, exchange.ResponseBody = s.RedactHTTPWithSensitiveValuesStatus(
		exchange.ResponseHeaders,
		exchange.ResponseBody,
		scan.values,
		scan.complete,
	)
	record := exchangeRecord(corr, exchange)
	s.recordWithMetadata(
		record,
		prefix.TotalRead(),
		len(exchange.ResponseBody),
		prefix.Truncated(),
		false,
	)
}

type captureScan struct {
	values       []string
	complete     bool
	sensitive    bool
	privateDepth int
}

func scanJSONCapture(reader io.Reader, headers http.Header) captureScan {
	values, complete := SensitiveHTTPHeaderValuesWithStatus(headers)
	scan := captureScan{
		values:       values,
		complete:     complete,
		sensitive:    false,
		privateDepth: 0,
	}

	for name, entries := range headers {
		if sensitiveHTTPHeader(name) {
			for _, entry := range entries {
				if containsShortSensitiveHeaderValue(name, entry) {
					scan.complete = false
				}
			}
		}
	}

	decoder := jsontext.NewDecoder(reader)

	for {
		token, err := decoder.ReadToken()
		if errors.Is(err, io.EOF) {
			_, count := decoder.StackIndex(0)
			scan.complete = scan.complete && count == 1

			return scan
		}

		if err != nil {
			scan.complete = false

			return scan
		}

		scan.inspectToken(decoder, token)
	}
}

// A sensitive field can contain an array or object. Inspect every scalar
// until the decoder finishes that field.
func (scan *captureScan) inspectToken(decoder *jsontext.Decoder, token jsontext.Token) {
	depth := decoder.StackDepth()
	kind, index := decoder.StackIndex(depth)
	name := token.Kind() == '"' && kind == '{' && index%2 == 1
	if name && sensitiveJSONField(token.String()) && scan.privateDepth == 0 {
		scan.sensitive = true
		scan.privateDepth = depth

		return
	}

	if scan.privateDepth > 0 {
		if !name {
			scan.collectToken(token)
		}

		if depth == scan.privateDepth && index%2 == 0 {
			scan.privateDepth = 0
		}

		return
	}

	if token.Kind() == '"' && containsSensitiveBodyMarker([]byte(token.String())) {
		scan.complete = false
	}

	if containsSensitiveValue(token.String(), scan.values) {
		scan.sensitive = true
	}
}

func (scan *captureScan) collectToken(token jsontext.Token) {
	if kind := token.Kind(); kind == '"' || kind == '0' || kind == 't' || kind == 'f' {
		var complete bool
		scan.values, complete = appendSensitiveBodyValueWithStatus(scan.values, token.String())
		scan.complete = scan.complete && complete
	}
}

func (scan *captureScan) body(prefix *CappedBuffer, headers http.Header, raw bool) []byte {
	if raw {
		return prefix.Bytes()
	}

	if !scan.complete {
		return []byte(redactedValue)
	}

	if !scan.sensitive {
		return prefix.Bytes()
	}

	// A partial JSON document cannot establish safe replacement boundaries.
	if prefix.Truncated() {
		return []byte(redactedValue)
	}

	_, clean := RedactHTTPWithSensitiveValuesStatus(
		headers,
		prefix.Bytes(),
		scan.values,
		scan.complete,
	)

	return clean
}
