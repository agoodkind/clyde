package adapter

import (
	"bytes"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
)

const (
	passthroughMaxJSONDepth       = 64
	passthroughMaxJSONStringBytes = 64
)

type passthroughSSEUsageParser struct {
	json                  passthroughUsageJSONParser
	terminalUsage         Usage
	streamPrefix          [3]byte
	streamPrefixLength    int
	streamPrefixResolved  bool
	lineKind              passthroughSSELineKind
	lineName              [5]byte
	lineNameLength        int
	lineNameTooLong       bool
	lineHeaderComplete    bool
	lineValueStarted      bool
	eventName             [len(passthroughIncompleteResponseEvent)]byte
	eventNameLength       int
	eventNameTooLong      bool
	eventTerminal         passthroughTerminalEvent
	skipFollowingLineFeed bool
	completedResponse     func([]byte)
	eventData             []byte
	eventDataTruncated    bool
}

func newPassthroughSSEUsageParser() *passthroughSSEUsageParser {
	var parser passthroughSSEUsageParser
	parser.resetLine()

	return &parser
}

func (p *passthroughSSEUsageParser) Write(chunk []byte) {
	for _, current := range chunk {
		p.consumeStreamByte(current)
	}
}

func (p *passthroughSSEUsageParser) consumeStreamByte(current byte) {
	if p.streamPrefixResolved {
		p.consumeByte(current)
		return
	}

	p.streamPrefix[p.streamPrefixLength] = current
	p.streamPrefixLength++
	if p.streamPrefixLength == len(p.streamPrefix) {
		p.resolveStreamPrefix()
	}
}

func (p *passthroughSSEUsageParser) resolveStreamPrefix() {
	if p.streamPrefixResolved {
		return
	}

	p.streamPrefixResolved = true
	if p.streamPrefixLength == len(p.streamPrefix) && p.streamPrefix == [3]byte{0xef, 0xbb, 0xbf} {
		return
	}

	for i := range p.streamPrefixLength {
		p.consumeByte(p.streamPrefix[i])
	}
}

func (p *passthroughSSEUsageParser) consumeByte(current byte) {
	if p.skipFollowingLineFeed {
		p.skipFollowingLineFeed = false
		if current == '\n' {
			return
		}
	}

	if current == '\r' {
		p.finishLine()
		p.skipFollowingLineFeed = true

		return
	}

	if current == '\n' {
		p.finishLine()
		return
	}

	if !p.lineHeaderComplete {
		p.consumeLineNameByte(current)
		return
	}

	p.consumeLineValueByte(current)
}

func (p *passthroughSSEUsageParser) consumeLineNameByte(current byte) {
	if current == ':' {
		p.lineHeaderComplete = true
		p.lineKind = p.currentLineKind()

		return
	}

	if p.lineNameLength < len(p.lineName) {
		p.lineName[p.lineNameLength] = current
	} else {
		p.lineNameTooLong = true
	}

	p.lineNameLength++
}

func (p *passthroughSSEUsageParser) currentLineKind() passthroughSSELineKind {
	if p.lineNameTooLong {
		return passthroughSSELineUnknown
	}

	name := p.lineName[:p.lineNameLength]
	if bytes.Equal(name, []byte("data")) {
		return passthroughSSELineData
	}

	if bytes.Equal(name, []byte("event")) {
		return passthroughSSELineEvent
	}

	return passthroughSSELineUnknown
}

func (p *passthroughSSEUsageParser) consumeLineValueByte(current byte) {
	if !p.lineValueStarted {
		p.lineValueStarted = true
		if current == ' ' {
			return
		}
	}

	switch p.lineKind {
	case passthroughSSELineData:
		p.consumeDataByte(current)
	case passthroughSSELineEvent:
		p.consumeEventNameByte(current)
	case passthroughSSELineUnknown:
	}
}

func (p *passthroughSSEUsageParser) consumeEventNameByte(current byte) {
	if p.eventNameLength < len(p.eventName) {
		p.eventName[p.eventNameLength] = current
	} else {
		p.eventNameTooLong = true
	}

	p.eventNameLength++
}

func (p *passthroughSSEUsageParser) finishLine() {
	if !p.lineHeaderComplete && p.lineNameLength == 0 {
		p.finishEvent()
		p.resetLine()

		return
	}

	if !p.lineHeaderComplete {
		p.lineKind = p.currentLineKind()
	}

	switch p.lineKind {
	case passthroughSSELineData:
		p.consumeDataByte('\n')
	case passthroughSSELineEvent:
		if p.eventNameTooLong {
			p.eventTerminal = passthroughTerminalEventNone
		} else {
			p.eventTerminal = passthroughTerminalEventForName(p.eventName[:p.eventNameLength])
		}
	case passthroughSSELineUnknown:
	}

	p.resetLine()
}

func (p *passthroughSSEUsageParser) finishEvent() {
	p.json.Finish()
	if p.eventTerminal != passthroughTerminalEventNone && p.json.terminal == p.eventTerminal &&
		p.json.Valid() {
		p.terminalUsage = p.json.usage
	}

	if p.completedResponse != nil && p.json.Valid() && !p.eventDataTruncated &&
		p.json.terminal == passthroughTerminalEventCompleted &&
		p.eventTerminal != passthroughTerminalEventIncomplete {
		p.completedResponse(p.eventData)
	}

	p.json.Reset()
	p.eventTerminal = passthroughTerminalEventNone
	p.eventData = p.eventData[:0]
	p.eventDataTruncated = false
}

func (p *passthroughSSEUsageParser) resetLine() {
	p.lineKind = passthroughSSELineUnknown
	p.lineNameLength = 0
	p.lineNameTooLong = false
	p.lineHeaderComplete = false
	p.lineValueStarted = false
	p.eventNameLength = 0
	p.eventNameTooLong = false
}

func (p *passthroughSSEUsageParser) Usage() Usage {
	p.resolveStreamPrefix()
	if p.lineHeaderComplete || p.lineNameLength > 0 {
		p.finishLine()
	}

	if p.eventTerminal != passthroughTerminalEventNone || p.json.hasContent() {
		p.finishEvent()
	}

	return p.terminalUsage
}

func (p *passthroughSSEUsageParser) consumeDataByte(current byte) {
	p.json.consumeByte(current)
	if p.completedResponse == nil || p.eventDataTruncated {
		return
	}

	if len(p.eventData) == maxResponsesResponseBodyBytes {
		p.eventDataTruncated = true
		return
	}

	p.eventData = append(p.eventData, current)
}

type passthroughJSONMode uint8

const (
	passthroughJSONNormal passthroughJSONMode = iota
	passthroughJSONString
	passthroughJSONNumber
	passthroughJSONLiteral
)

type passthroughJSONContainer uint8

const (
	passthroughJSONObject passthroughJSONContainer = iota
	passthroughJSONArray
)

type passthroughJSONObjectState uint8

const (
	passthroughJSONObjectKeyOrEnd passthroughJSONObjectState = iota
	passthroughJSONObjectKey
	passthroughJSONObjectColon
	passthroughJSONObjectValue
	passthroughJSONObjectCommaOrEnd
)

type passthroughJSONArrayState uint8

const (
	passthroughJSONArrayValueOrEnd passthroughJSONArrayState = iota
	passthroughJSONArrayValue
	passthroughJSONArrayCommaOrEnd
)

type passthroughJSONRootState uint8

const (
	passthroughJSONRootValue passthroughJSONRootState = iota
	passthroughJSONRootComplete
)

type passthroughJSONNumberState uint8

const (
	passthroughJSONNumberMinus passthroughJSONNumberState = iota
	passthroughJSONNumberZero
	passthroughJSONNumberInteger
	passthroughJSONNumberFractionStart
	passthroughJSONNumberFraction
	passthroughJSONNumberExponentStart
	passthroughJSONNumberExponentSign
	passthroughJSONNumberExponent
)

type passthroughUsageKey uint8

const (
	passthroughUsageKeyNone passthroughUsageKey = iota
	passthroughUsageKeyResponse
	passthroughUsageKeyUsage
	passthroughUsageKeyInputTokens
	passthroughUsageKeyOutputTokens
	passthroughUsageKeyTotalTokens
	passthroughUsageKeyInputTokensDetails
	passthroughUsageKeyCachedTokens
	passthroughUsageKeyCacheWriteTokens
	passthroughUsageKeyOutputTokensDetails
	passthroughUsageKeyReasoningTokens
	passthroughUsageKeyType
)

type passthroughJSONFrame struct {
	container   passthroughJSONContainer
	pathKey     passthroughUsageKey
	currentKey  passthroughUsageKey
	objectState passthroughJSONObjectState
	arrayState  passthroughJSONArrayState
}

type passthroughUsageJSONParser struct {
	frames              [passthroughMaxJSONDepth]passthroughJSONFrame
	depth               int
	overflowDepth       int
	mode                passthroughJSONMode
	rootState           passthroughJSONRootState
	numberState         passthroughJSONNumberState
	number              int
	numberFits          bool
	numberNegative      bool
	stringBuffer        [passthroughMaxJSONStringBytes]byte
	stringLength        int
	stringTooLong       bool
	stringEscaped       bool
	stringEscape        bool
	stringUnicodeDigits int
	stringIsKey         bool
	literalBuffer       [5]byte
	literalLength       int
	invalid             bool
	terminal            passthroughTerminalEvent
	usage               Usage
	contentSeen         bool
}

func (p *passthroughUsageJSONParser) consumeByte(current byte) {
	p.contentSeen = true
	switch p.mode {
	case passthroughJSONNormal:
		p.consumeNormalByte(current)
	case passthroughJSONString:
		p.consumeStringByte(current)
	case passthroughJSONNumber:
		p.consumeNumberByte(current)
	case passthroughJSONLiteral:
		p.consumeLiteralByte(current)
	}
}

func (p *passthroughUsageJSONParser) consumeNormalByte(current byte) {
	if isPassthroughJSONWhitespace(current) {
		return
	}

	switch current {
	case '{':
		p.enterContainer(passthroughJSONObject)
	case '[':
		p.enterContainer(passthroughJSONArray)
	case '}', ']':
		p.leaveContainer(current)
	case ',':
		p.consumeComma()
	case ':':
		p.consumeColon()
	case '"':
		p.beginString()
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		p.beginNumber(current)
	default:
		p.beginLiteral(current)
	}
}

func isPassthroughJSONWhitespace(current byte) bool {
	switch current {
	case ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

func (p *passthroughUsageJSONParser) beginString() {
	p.stringLength = 0
	p.stringTooLong = false
	p.stringEscaped = false
	p.stringEscape = false
	p.stringUnicodeDigits = 0
	p.stringIsKey = p.expectsObjectKey()
	if !p.stringIsKey {
		p.clearSupersededStructuralUsage()
		if !p.beginValue() {
			p.invalid = true
		}
	}

	p.mode = passthroughJSONString
}

func (p *passthroughUsageJSONParser) consumeStringByte(current byte) {
	if p.stringUnicodeDigits > 0 {
		if !isPassthroughJSONHex(current) {
			p.invalid = true
		}

		p.stringUnicodeDigits--

		return
	}

	if p.stringEscape {
		p.stringEscape = false
		p.stringEscaped = true
		if current == 'u' {
			p.stringUnicodeDigits = 4
			return
		}

		if !isPassthroughJSONEscape(current) {
			p.invalid = true
		}

		return
	}

	if current == '\\' {
		p.stringEscape = true
		p.stringEscaped = true

		return
	}

	if current == '"' {
		p.finishString()
		p.mode = passthroughJSONNormal

		return
	}

	if current < 0x20 {
		p.invalid = true
		return
	}

	p.appendStringByte(current)
}

func isPassthroughJSONHex(current byte) bool {
	return (current >= '0' && current <= '9') || (current >= 'a' && current <= 'f') ||
		(current >= 'A' && current <= 'F')
}

func isPassthroughJSONEscape(current byte) bool {
	switch current {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	default:
		return false
	}
}

func (p *passthroughUsageJSONParser) appendStringByte(current byte) {
	if p.stringLength < len(p.stringBuffer) {
		p.stringBuffer[p.stringLength] = current
	} else {
		p.stringTooLong = true
	}

	p.stringLength++
}

func (p *passthroughUsageJSONParser) finishString() {
	if p.stringEscape || p.stringUnicodeDigits != 0 {
		p.invalid = true
	}

	if p.stringIsKey {
		p.setObjectKey()
		return
	}

	if p.currentValueIsRootType() {
		p.terminal = passthroughTerminalEventNone
		if !p.stringEscaped && !p.stringTooLong {
			p.terminal = passthroughTerminalEventForName(p.stringBuffer[:p.stringLength])
		}
	}

	if p.isRootUsageCounter() {
		p.invalid = true
	}

	p.completeScalar()
}

func (p *passthroughUsageJSONParser) beginNumber(current byte) {
	if p.currentValueIsRootType() {
		p.terminal = passthroughTerminalEventNone
	}

	p.clearSupersededStructuralUsage()
	if !p.beginValue() {
		p.invalid = true
	}

	p.number = 0
	p.numberFits = true
	p.numberNegative = current == '-'
	switch current {
	case '-':
		p.numberState = passthroughJSONNumberMinus
	case '0':
		p.numberState = passthroughJSONNumberZero
		p.appendNumberDigit(current)
	default:
		p.numberState = passthroughJSONNumberInteger
		p.appendNumberDigit(current)
	}

	p.mode = passthroughJSONNumber
}

func (p *passthroughUsageJSONParser) consumeNumberByte(current byte) {
	if isPassthroughJSONValueDelimiter(current) {
		p.finishNumber()
		p.mode = passthroughJSONNormal
		p.consumeNormalByte(current)

		return
	}

	switch p.numberState {
	case passthroughJSONNumberMinus:
		p.consumeNumberAfterMinus(current)
	case passthroughJSONNumberZero:
		p.consumeNumberAfterZero(current)
	case passthroughJSONNumberInteger:
		p.consumeNumberAfterInteger(current)
	case passthroughJSONNumberFractionStart:
		p.consumeNumberAfterFractionStart(current)
	case passthroughJSONNumberFraction:
		p.consumeNumberAfterFraction(current)
	case passthroughJSONNumberExponentStart:
		p.consumeNumberAfterExponentStart(current)
	case passthroughJSONNumberExponentSign:
		p.consumeNumberAfterExponentSign(current)
	case passthroughJSONNumberExponent:
		p.consumeNumberAfterExponent(current)
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterMinus(current byte) {
	switch {
	case current == '0':
		p.numberState = passthroughJSONNumberZero
		p.appendNumberDigit(current)
	case current >= '1' && current <= '9':
		p.numberState = passthroughJSONNumberInteger
		p.appendNumberDigit(current)
	default:
		p.invalid = true
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterZero(current byte) {
	switch current {
	case '.':
		p.numberState = passthroughJSONNumberFractionStart
	case 'e', 'E':
		p.numberState = passthroughJSONNumberExponentStart
	default:
		p.invalid = true
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterInteger(current byte) {
	switch {
	case current >= '0' && current <= '9':
		p.appendNumberDigit(current)
	case current == '.':
		p.numberState = passthroughJSONNumberFractionStart
	case current == 'e' || current == 'E':
		p.numberState = passthroughJSONNumberExponentStart
	default:
		p.invalid = true
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterFractionStart(current byte) {
	if current >= '0' && current <= '9' {
		p.numberState = passthroughJSONNumberFraction
		return
	}

	p.invalid = true
}

func (p *passthroughUsageJSONParser) consumeNumberAfterFraction(current byte) {
	switch {
	case current >= '0' && current <= '9':
	case current == 'e' || current == 'E':
		p.numberState = passthroughJSONNumberExponentStart
	default:
		p.invalid = true
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterExponentStart(current byte) {
	switch {
	case current == '+' || current == '-':
		p.numberState = passthroughJSONNumberExponentSign
	case current >= '0' && current <= '9':
		p.numberState = passthroughJSONNumberExponent
	default:
		p.invalid = true
	}
}

func (p *passthroughUsageJSONParser) consumeNumberAfterExponentSign(current byte) {
	if current >= '0' && current <= '9' {
		p.numberState = passthroughJSONNumberExponent
		return
	}

	p.invalid = true
}

func (p *passthroughUsageJSONParser) consumeNumberAfterExponent(current byte) {
	if current < '0' || current > '9' {
		p.invalid = true
	}
}

func isPassthroughJSONValueDelimiter(current byte) bool {
	return isPassthroughJSONWhitespace(current) || current == ',' || current == '}' ||
		current == ']'
}

func (p *passthroughUsageJSONParser) appendNumberDigit(current byte) {
	digit := int(current - '0')
	maxInt := int(^uint(0) >> 1)
	if p.number > (maxInt-digit)/10 {
		p.numberFits = false
		return
	}

	p.number = p.number*10 + digit
}

func (p *passthroughUsageJSONParser) finishNumber() {
	if !p.numberIsComplete() {
		p.invalid = true
	}

	if p.isRootUsageCounter() && (!p.numberIsInteger() || !p.numberFits || p.numberNegative) {
		p.invalid = true
	}

	if p.numberIsInteger() && p.numberFits && !p.numberNegative {
		p.recordUsageNumber(p.number)
	}

	p.completeScalar()
}

func (p *passthroughUsageJSONParser) isRootUsageCounter() bool {
	return p.usageCounter() != passthroughUsageKeyNone
}

func (p *passthroughUsageJSONParser) numberIsComplete() bool {
	switch p.numberState {
	case passthroughJSONNumberZero,
		passthroughJSONNumberInteger,
		passthroughJSONNumberFraction,
		passthroughJSONNumberExponent:
		return true
	case passthroughJSONNumberMinus,
		passthroughJSONNumberFractionStart,
		passthroughJSONNumberExponentStart,
		passthroughJSONNumberExponentSign:
		return false
	default:
		return false
	}
}

func (p *passthroughUsageJSONParser) numberIsInteger() bool {
	return p.numberState == passthroughJSONNumberZero ||
		p.numberState == passthroughJSONNumberInteger
}

func (p *passthroughUsageJSONParser) beginLiteral(current byte) {
	if p.currentValueIsRootType() {
		p.terminal = passthroughTerminalEventNone
	}

	p.clearSupersededStructuralUsage()
	if !p.beginValue() {
		p.invalid = true
	}

	p.literalLength = 0
	p.appendLiteralByte(current)
	p.mode = passthroughJSONLiteral
}

func (p *passthroughUsageJSONParser) consumeLiteralByte(current byte) {
	if isPassthroughJSONValueDelimiter(current) {
		p.finishLiteral()
		p.mode = passthroughJSONNormal
		p.consumeNormalByte(current)

		return
	}

	p.appendLiteralByte(current)
}

func (p *passthroughUsageJSONParser) appendLiteralByte(current byte) {
	if p.literalLength < len(p.literalBuffer) {
		p.literalBuffer[p.literalLength] = current
	} else {
		p.invalid = true
	}

	p.literalLength++
}

func (p *passthroughUsageJSONParser) finishLiteral() {
	if p.literalLength > len(p.literalBuffer) {
		p.invalid = true
	} else {
		literal := p.literalBuffer[:p.literalLength]
		if !bytes.Equal(literal, []byte("true")) && !bytes.Equal(literal, []byte("false")) &&
			!bytes.Equal(literal, []byte("null")) {
			p.invalid = true
		}
	}

	if p.isRootUsageCounter() {
		p.invalid = true
	}

	p.completeScalar()
}

func (p *passthroughUsageJSONParser) enterContainer(container passthroughJSONContainer) {
	if p.currentValueIsRootType() {
		p.terminal = passthroughTerminalEventNone
	}

	p.clearSupersededStructuralUsage()
	if p.isRootUsageCounter() {
		p.invalid = true
	}

	if !p.beginValue() {
		p.invalid = true
	}

	if p.overflowDepth > 0 {
		p.overflowDepth++
		return
	}

	var pathKey passthroughUsageKey
	if p.depth > 0 {
		parent := &p.frames[p.depth-1]
		if parent.container == passthroughJSONObject {
			pathKey = parent.currentKey
			parent.currentKey = passthroughUsageKeyNone
		}
	}

	if p.depth == len(p.frames) {
		p.invalid = true
		p.overflowDepth = 1

		return
	}

	p.frames[p.depth] = passthroughJSONFrame{
		container:   container,
		pathKey:     pathKey,
		currentKey:  passthroughUsageKeyNone,
		objectState: passthroughJSONObjectKeyOrEnd,
		arrayState:  passthroughJSONArrayValueOrEnd,
	}
	p.depth++
}

func (p *passthroughUsageJSONParser) leaveContainer(current byte) {
	if p.overflowDepth > 0 {
		p.overflowDepth--
		return
	}

	if p.depth == 0 {
		p.invalid = true
		return
	}

	frame := p.frames[p.depth-1]
	if (current == '}' && frame.container != passthroughJSONObject) ||
		(current == ']' && frame.container != passthroughJSONArray) {
		p.invalid = true
		return
	}

	if !frame.canClose() {
		p.invalid = true
		return
	}

	p.depth--
}

func (f passthroughJSONFrame) canClose() bool {
	if f.container == passthroughJSONObject {
		return f.objectState == passthroughJSONObjectKeyOrEnd ||
			f.objectState == passthroughJSONObjectCommaOrEnd
	}

	return f.arrayState == passthroughJSONArrayValueOrEnd ||
		f.arrayState == passthroughJSONArrayCommaOrEnd
}

func (p *passthroughUsageJSONParser) consumeComma() {
	if p.depth == 0 || p.overflowDepth > 0 {
		p.invalid = true
		return
	}

	frame := &p.frames[p.depth-1]
	if frame.container == passthroughJSONObject {
		if frame.objectState != passthroughJSONObjectCommaOrEnd {
			p.invalid = true
			return
		}

		frame.objectState = passthroughJSONObjectKey

		return
	}

	if frame.arrayState != passthroughJSONArrayCommaOrEnd {
		p.invalid = true
		return
	}

	frame.arrayState = passthroughJSONArrayValue
}

func (p *passthroughUsageJSONParser) consumeColon() {
	if p.depth == 0 || p.overflowDepth > 0 {
		p.invalid = true
		return
	}

	frame := &p.frames[p.depth-1]
	if frame.container != passthroughJSONObject || frame.objectState != passthroughJSONObjectColon {
		p.invalid = true
		return
	}

	frame.objectState = passthroughJSONObjectValue
}

func (p *passthroughUsageJSONParser) expectsObjectKey() bool {
	if p.depth == 0 || p.overflowDepth > 0 {
		return false
	}

	frame := p.frames[p.depth-1]

	return frame.container == passthroughJSONObject &&
		(frame.objectState == passthroughJSONObjectKeyOrEnd || frame.objectState == passthroughJSONObjectKey)
}

func (p *passthroughUsageJSONParser) setObjectKey() {
	if !p.expectsObjectKey() {
		p.invalid = true
		return
	}

	frame := &p.frames[p.depth-1]
	frame.currentKey = p.currentStringKey()
	frame.objectState = passthroughJSONObjectColon
}

func (p *passthroughUsageJSONParser) currentStringKey() passthroughUsageKey {
	if p.stringEscaped || p.stringTooLong {
		return passthroughUsageKeyNone
	}

	return passthroughUsageKeyFor(p.stringBuffer[:p.stringLength])
}

func passthroughUsageKeyFor(value []byte) passthroughUsageKey {
	switch {
	case bytes.Equal(value, []byte("response")):
		return passthroughUsageKeyResponse
	case bytes.Equal(value, []byte("usage")):
		return passthroughUsageKeyUsage
	case bytes.Equal(value, []byte("input_tokens")):
		return passthroughUsageKeyInputTokens
	case bytes.Equal(value, []byte("output_tokens")):
		return passthroughUsageKeyOutputTokens
	case bytes.Equal(value, []byte("total_tokens")):
		return passthroughUsageKeyTotalTokens
	case bytes.Equal(value, []byte("input_tokens_details")):
		return passthroughUsageKeyInputTokensDetails
	case bytes.Equal(value, []byte("cache_write_tokens")):
		return passthroughUsageKeyCacheWriteTokens
	case bytes.Equal(value, []byte("output_tokens_details")):
		return passthroughUsageKeyOutputTokensDetails
	case bytes.Equal(value, []byte("reasoning_tokens")):
		return passthroughUsageKeyReasoningTokens
	case bytes.Equal(value, []byte("cached_tokens")):
		return passthroughUsageKeyCachedTokens
	case bytes.Equal(value, []byte("type")):
		return passthroughUsageKeyType
	default:
		return passthroughUsageKeyNone
	}
}

func (p *passthroughUsageJSONParser) beginValue() bool {
	if p.depth == 0 {
		if p.rootState != passthroughJSONRootValue {
			return false
		}

		p.rootState = passthroughJSONRootComplete

		return true
	}

	if p.overflowDepth > 0 {
		return true
	}

	frame := &p.frames[p.depth-1]
	if frame.container == passthroughJSONObject && frame.objectState == passthroughJSONObjectValue {
		frame.objectState = passthroughJSONObjectCommaOrEnd
		return true
	}

	if frame.container == passthroughJSONArray &&
		(frame.arrayState == passthroughJSONArrayValueOrEnd || frame.arrayState == passthroughJSONArrayValue) {
		frame.arrayState = passthroughJSONArrayCommaOrEnd
		return true
	}

	return false
}

func (p *passthroughUsageJSONParser) completeScalar() {
	if p.depth == 0 || p.overflowDepth > 0 {
		return
	}

	frame := &p.frames[p.depth-1]
	if frame.container == passthroughJSONObject {
		frame.currentKey = passthroughUsageKeyNone
	}
}

func (p *passthroughUsageJSONParser) currentValueIsRootType() bool {
	if p.depth != 1 || p.overflowDepth > 0 {
		return false
	}

	frame := p.frames[0]

	return frame.container == passthroughJSONObject && frame.currentKey == passthroughUsageKeyType
}

func (p *passthroughUsageJSONParser) clearSupersededStructuralUsage() {
	if p.currentRootResponseValue() || p.currentRootUsageValue() {
		var usage Usage
		p.usage = usage

		return
	}

	if p.depth == usageDepth && p.inResponseUsage() {
		if p.frames[2].currentKey == passthroughUsageKeyInputTokensDetails {
			p.usage.PromptTokensDetails = nil
		}

		if p.frames[2].currentKey == passthroughUsageKeyOutputTokensDetails {
			p.usage.CompletionTokensDetails = nil
		}
	}
}

func (p *passthroughUsageJSONParser) currentRootResponseValue() bool {
	if p.depth != 1 || p.overflowDepth > 0 {
		return false
	}

	root := p.frames[0]

	return root.container == passthroughJSONObject && root.pathKey == passthroughUsageKeyNone &&
		root.currentKey == passthroughUsageKeyResponse
}

func (p *passthroughUsageJSONParser) currentRootUsageValue() bool {
	if p.depth != 2 || p.overflowDepth > 0 {
		return false
	}

	root := p.frames[0]
	response := p.frames[1]

	return root.container == passthroughJSONObject && root.pathKey == passthroughUsageKeyNone &&
		response.container == passthroughJSONObject && response.pathKey == passthroughUsageKeyResponse &&
		response.currentKey == passthroughUsageKeyUsage
}

func (p *passthroughUsageJSONParser) recordUsageNumber(value int) {
	switch p.usageCounter() {
	case passthroughUsageKeyInputTokens:
		p.usage.InputTokens = value
		p.usage.PromptTokens = value
	case passthroughUsageKeyOutputTokens:
		p.usage.OutputTokens = value
		p.usage.CompletionTokens = value
	case passthroughUsageKeyTotalTokens:
		p.usage.TotalTokens = value
	case passthroughUsageKeyReasoningTokens:
		p.usage.CompletionTokensDetails = &adapteropenai.CompletionTokensDetails{
			ReasoningTokens: value,
		}
	case passthroughUsageKeyCachedTokens, passthroughUsageKeyCacheWriteTokens:
		if p.usage.PromptTokensDetails == nil {
			p.usage.PromptTokensDetails = new(PromptTokensDetails)
		}

		if p.frames[3].currentKey == passthroughUsageKeyCachedTokens {
			p.usage.PromptTokensDetails.CachedTokens = value
		} else {
			p.usage.PromptTokensDetails.CacheWriteTokens = &value
		}
	case passthroughUsageKeyNone, passthroughUsageKeyResponse, passthroughUsageKeyUsage,
		passthroughUsageKeyInputTokensDetails, passthroughUsageKeyOutputTokensDetails, passthroughUsageKeyType:
	}
}

func (p *passthroughUsageJSONParser) Finish() {
	switch p.mode {
	case passthroughJSONString:
		p.invalid = true
	case passthroughJSONNumber:
		p.finishNumber()
	case passthroughJSONLiteral:
		p.finishLiteral()
	case passthroughJSONNormal:
	}

	p.mode = passthroughJSONNormal
}

func (p *passthroughUsageJSONParser) Valid() bool {
	return !p.invalid && p.overflowDepth == 0 && p.depth == 0 &&
		p.rootState == passthroughJSONRootComplete
}

func (p *passthroughUsageJSONParser) Reset() {
	var frames [passthroughMaxJSONDepth]passthroughJSONFrame
	var usage Usage
	p.frames = frames
	p.depth = 0
	p.overflowDepth = 0
	p.mode = passthroughJSONNormal
	p.rootState = passthroughJSONRootValue
	p.numberState = passthroughJSONNumberMinus
	p.number = 0
	p.numberFits = false
	p.numberNegative = false
	p.stringLength = 0
	p.stringTooLong = false
	p.stringEscaped = false
	p.stringEscape = false
	p.stringUnicodeDigits = 0
	p.stringIsKey = false
	p.literalLength = 0
	p.invalid = false
	p.terminal = passthroughTerminalEventNone
	p.usage = usage
	p.contentSeen = false
}

const usageDepth = 3

func (p *passthroughUsageJSONParser) inResponseUsage() bool {
	return p.overflowDepth == 0 && p.depth >= usageDepth &&
		p.frames[0].container == passthroughJSONObject && p.frames[0].pathKey == passthroughUsageKeyNone &&
		p.frames[1].container == passthroughJSONObject && p.frames[1].pathKey == passthroughUsageKeyResponse &&
		p.frames[2].container == passthroughJSONObject && p.frames[2].pathKey == passthroughUsageKeyUsage
}

func (p *passthroughUsageJSONParser) usageCounter() passthroughUsageKey {
	if !p.inResponseUsage() {
		return passthroughUsageKeyNone
	}

	if p.depth == usageDepth {
		key := p.frames[2].currentKey
		if key == passthroughUsageKeyInputTokens || key == passthroughUsageKeyOutputTokens ||
			key == passthroughUsageKeyTotalTokens {
			return key
		}
	}

	if p.depth == usageDepth+1 && p.frames[3].container == passthroughJSONObject {
		details := p.frames[3]
		if details.pathKey == passthroughUsageKeyInputTokensDetails &&
			(details.currentKey == passthroughUsageKeyCachedTokens ||
				details.currentKey == passthroughUsageKeyCacheWriteTokens) {
			return details.currentKey
		}

		if details.pathKey == passthroughUsageKeyOutputTokensDetails &&
			details.currentKey == passthroughUsageKeyReasoningTokens {
			return details.currentKey
		}
	}

	return passthroughUsageKeyNone
}

func (p *passthroughUsageJSONParser) hasContent() bool {
	return p.contentSeen
}
