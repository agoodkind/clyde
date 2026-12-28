package codestore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"slices"

	"goodkind.io/clyde/internal/conversation/staticembed"
	"goodkind.io/lm-semantic-search/collection"
)

const (
	recordUpsert byte = 1
	recordDelete byte = 2

	cellNull  byte = 0
	cellValue byte = 1

	// Format 0 stores the payload length and payload CRC-32 IEEE.
	// Format 1 inserts the CRC-32 IEEE of the four length bytes between them.
	// Every header field uses a little-endian uint32.
	frameHeaderBytes = 8

	// An omitted frame_format selects format 0 for existing collections.
	frameFormatPayloadCRC         = 0
	frameFormatLengthCRC          = 1
	lengthCheckedFrameHeaderBytes = 12
	frameFieldBytes               = 4
)

var errMalformedRecord = errors.New("malformed row record")

type storedCell struct {
	column int
	value  collection.ScalarValue
}

// Upsert records reference content and metadata by offset and length in the
// data file. Delete records contain only the operation and row ID. The ID and
// the path of a decoded record are parts of the payload buffer.
type rowRecord struct {
	kind          byte
	id            []byte
	code          staticembed.Code
	relativePath  []byte
	splitPart     int32
	splitRecorded bool
	dataOffset    int64
	dataLength    int64
	cells         []storedCell
}

func emptyRecord(kind byte, id []byte) rowRecord {
	return rowRecord{
		kind:          kind,
		id:            id,
		code:          staticembed.Code{},
		relativePath:  nil,
		splitPart:     0,
		splitRecorded: false,
		dataOffset:    0,
		dataLength:    0,
		cells:         nil,
	}
}

func appendText[Text string | []byte](buffer []byte, value Text) []byte {
	buffer = binary.AppendVarint(buffer, int64(len(value)))
	return append(buffer, value...)
}

func frameHeaderSize(format int) int {
	if format == frameFormatLengthCRC {
		return lengthCheckedFrameHeaderBytes
	}

	return frameHeaderBytes
}

func appendFrame(buffer []byte, payload []byte, format int) ([]byte, error) {
	length := len(payload)
	if length > math.MaxUint32 {
		return nil, fmt.Errorf("row record of %d bytes exceeds the frame limit", length)
	}

	lengthStart := len(buffer)
	buffer = binary.LittleEndian.AppendUint32(buffer, uint32(length))
	if format == frameFormatLengthCRC {
		buffer = binary.LittleEndian.AppendUint32(buffer, crc32.ChecksumIEEE(buffer[lengthStart:]))
	}

	buffer = binary.LittleEndian.AppendUint32(buffer, crc32.ChecksumIEEE(payload))

	return append(buffer, payload...), nil
}

func encodeRecord(record rowRecord, columns []collection.ScalarColumn) ([]byte, error) {
	payload := make([]byte, 0, 256)
	payload = append(payload, record.kind)
	payload = appendText(payload, record.id)
	if record.kind == recordDelete {
		return payload, nil
	}

	for _, word := range record.code {
		payload = binary.LittleEndian.AppendUint64(payload, word)
	}

	payload = appendText(payload, record.relativePath)
	payload = binary.AppendVarint(payload, int64(record.splitPart))
	if record.splitRecorded {
		payload = append(payload, 1)
	} else {
		payload = append(payload, 0)
	}

	payload = binary.AppendVarint(payload, record.dataOffset)
	payload = binary.AppendVarint(payload, record.dataLength)

	payload = binary.AppendVarint(payload, int64(len(record.cells)))
	for _, cell := range record.cells {
		payload = binary.AppendVarint(payload, int64(cell.column))
		if cell.value.Null {
			payload = append(payload, cellNull)
			continue
		}

		payload = append(payload, cellValue)
		switch columns[cell.column].Type {
		case collection.ScalarTypeString:
			payload = appendText(payload, cell.value.String)
		case collection.ScalarTypeBool:
			if cell.value.Bool {
				payload = append(payload, 1)
			} else {
				payload = append(payload, 0)
			}
		case collection.ScalarTypeInt64:
			payload = binary.AppendVarint(payload, cell.value.Int64)
		default:
			return nil, fmt.Errorf(
				"column %s has unsupported type %q",
				columns[cell.column].Name,
				columns[cell.column].Type,
			)
		}
	}

	return payload, nil
}

type decoder struct {
	data []byte
	err  error
}

// recordScratch has buffers that the records of one replay use in turn. A
// decoded record is valid until the next one.
type recordScratch struct {
	payload []byte
	cells   []storedCell
	// texts has the texts of the columns, because most rows repeat them.
	texts map[string]string
}

func (scratch *recordScratch) payloadOf(length int) []byte {
	scratch.payload = slices.Grow(scratch.payload[:0], length)[:length]

	return scratch.payload
}

func (scratch *recordScratch) decode(
	payload []byte,
	columns []collection.ScalarColumn,
) (rowRecord, error) {
	if scratch.texts == nil {
		scratch.texts = make(map[string]string)
	}

	record, err := decodeRecord(payload, columns, scratch)
	if record.cells != nil {
		scratch.cells = record.cells
	}

	return record, err
}

func (reader *decoder) byteValue() byte {
	if reader.err != nil || len(reader.data) == 0 {
		reader.err = errMalformedRecord
		return 0
	}

	value := reader.data[0]
	reader.data = reader.data[1:]

	return value
}

func (reader *decoder) varint() int64 {
	if reader.err != nil {
		return 0
	}

	value, read := binary.Varint(reader.data)
	if read <= 0 {
		reader.err = errMalformedRecord
		return 0
	}

	reader.data = reader.data[read:]

	return value
}

func (reader *decoder) count(limit int64) int {
	value := reader.varint()
	if value < 0 || value > limit {
		reader.err = errMalformedRecord
		return 0
	}

	return int(value)
}

func (reader *decoder) int32Value() int32 {
	value := reader.varint()
	if value < math.MinInt32 || value > math.MaxInt32 {
		reader.err = errMalformedRecord
		return 0
	}

	return int32(value)
}

// textBytes returns a part of the data without a copy.
func (reader *decoder) textBytes() []byte {
	length := reader.count(int64(len(reader.data)))
	if reader.err != nil {
		return nil
	}

	value := reader.data[:length]
	reader.data = reader.data[length:]

	return value
}

func (reader *decoder) stringValue() string {
	return string(reader.textBytes())
}

func (reader *decoder) knownText(texts map[string]string) string {
	value := reader.textBytes()
	if reader.err != nil {
		return ""
	}

	// This lookup does not copy the bytes.
	if known, found := texts[string(value)]; found {
		return known
	}

	text := string(value)
	texts[text] = text

	return text
}

func decodeRecord(
	payload []byte,
	columns []collection.ScalarColumn,
	scratch *recordScratch,
) (rowRecord, error) {
	reader := &decoder{data: payload, err: nil}
	kind := reader.byteValue()
	record := emptyRecord(kind, reader.textBytes())
	if record.kind == recordDelete {
		return record, reader.err
	}

	if record.kind != recordUpsert || len(reader.data) < len(record.code)*8 {
		return record, errMalformedRecord
	}

	for word := range record.code {
		record.code[word] = binary.LittleEndian.Uint64(reader.data[word*8:])
	}

	reader.data = reader.data[len(record.code)*8:]
	record.relativePath = reader.textBytes()
	record.splitPart = reader.int32Value()
	record.splitRecorded = reader.byteValue() == 1
	record.dataOffset = int64(reader.count(math.MaxInt64))
	record.dataLength = int64(reader.count(math.MaxInt64))
	cellCount := reader.count(int64(len(columns)))
	if reader.err != nil {
		return record, reader.err
	}

	if cellCount < 0 || cellCount > len(columns) {
		return record, errMalformedRecord
	}

	record.cells = scratch.cells[:0]

	for range cellCount {
		column := reader.count(int64(len(columns) - 1))
		if reader.err != nil {
			return record, reader.err
		}

		columnType := columns[column].Type
		cell := storedCell{
			column: column,
			value: collection.ScalarValue{
				Type:   columnType,
				Null:   true,
				String: "",
				Bool:   false,
				Int64:  0,
			},
		}
		if reader.byteValue() == cellValue {
			cell.value.Null = false
			switch columnType {
			case collection.ScalarTypeString:
				cell.value.String = reader.knownText(scratch.texts)
			case collection.ScalarTypeBool:
				cell.value.Bool = reader.byteValue() == 1
			case collection.ScalarTypeInt64:
				cell.value.Int64 = reader.varint()
			default:
				return record, errMalformedRecord
			}
		}

		record.cells = append(record.cells, cell)
	}

	return record, reader.err
}

func encodeBlob(content string, metadata string) []byte {
	blob := make([]byte, 0, len(content)+len(metadata)+8)
	blob = appendText(blob, content)

	return appendText(blob, metadata)
}

func decodeBlob(blob []byte) (string, string, error) {
	reader := &decoder{data: blob, err: nil}
	content := reader.stringValue()
	metadata := reader.stringValue()

	return content, metadata, reader.err
}
