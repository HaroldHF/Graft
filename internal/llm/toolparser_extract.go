package llm

import (
	"encoding/json"
	"strings"
)

type extractedToolBlock struct {
	source  ToolCallSource
	payload string
}

// extractContentCandidate scans assistant message.content across deterministic
// fallback stages (<tool_call> tags, line-anchored markdown JSON code fences,
// bare JSON objects, and prose-embedded JSON envelopes) while tracking JSON
// string state so embedded fences or XML tags inside string literals never
// truncate tool payloads, and mixed/multiple tool calls fail closed with
// ErrConcatenatedJSON.
func extractContentCandidate(content string) ([]byte, ToolCallSource, bool, error) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil, ToolCallSourceNone, false, nil
	}

	blocks, outsideProse, errSource, extractErr := scanStructuredBlocks(trimmed)
	if extractErr != nil {
		return nil, errSource, true, extractErr
	}

	if len(blocks) > 1 {
		return nil, blocks[0].source, true, multipleBlocksError(blocks)
	}

	if len(blocks) == 1 {
		blk := blocks[0]
		if _, count, concatErr := extractEmbeddedEnvelopes(outsideProse); concatErr != nil || count > 0 {
			return nil, blk.source, true, &ParseError{
				Source: blk.source,
				Reason: "multiple tool calls detected in a single turn",
				Err:    ErrConcatenatedJSON,
			}
		}
		if blk.source == ToolCallSourceXMLTag && blk.payload == "" {
			return nil, ToolCallSourceXMLTag, true, &ParseError{
				Source: ToolCallSourceXMLTag,
				Reason: "empty <tool_call> payload",
			}
		}
		return []byte(blk.payload), blk.source, true, nil
	}

	// Stage 3: Bare JSON object in content.
	if strings.HasPrefix(trimmed, "{") {
		return []byte(trimmed), ToolCallSourceRawJSON, true, nil
	}

	// Stage 4: Prose preamble (and optional trailing prose) around a JSON tool-call envelope.
	candidate, count, concatErr := extractEmbeddedEnvelopes(outsideProse)
	if concatErr != nil {
		return nil, ToolCallSourceRawJSON, true, concatErr
	}
	if count == 1 {
		return []byte(candidate), ToolCallSourceRawJSON, true, nil
	}

	return nil, ToolCallSourceNone, false, nil
}

func multipleBlocksError(blocks []extractedToolBlock) error {
	allXML := true
	allFenced := true
	for _, b := range blocks {
		if b.source != ToolCallSourceXMLTag {
			allXML = false
		}
		if b.source != ToolCallSourceFencedJSON {
			allFenced = false
		}
	}
	switch {
	case allXML:
		return &ParseError{
			Source: ToolCallSourceXMLTag,
			Reason: "multiple <tool_call> blocks in a single turn",
			Err:    ErrConcatenatedJSON,
		}
	case allFenced:
		return &ParseError{
			Source: ToolCallSourceFencedJSON,
			Reason: "multiple fenced JSON tool calls in a single turn",
			Err:    ErrConcatenatedJSON,
		}
	default:
		return &ParseError{
			Source: blocks[0].source,
			Reason: "multiple tool calls detected in a single turn",
			Err:    ErrConcatenatedJSON,
		}
	}
}

func scanStructuredBlocks(s string) ([]extractedToolBlock, string, ToolCallSource, error) {
	var blocks []extractedToolBlock
	var prose strings.Builder
	prose.Grow(len(s))

	i := 0
	for i < len(s) {
		atLineStart := i == 0 || s[i-1] == '\n'

		if atLineStart {
			if fenceChar, fenceLen, infoRaw, lineEnd, ok := matchOpeningFenceLine(s, i); ok {
				lang := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(infoRaw, "\r")))
				if lineEnd == len(s) {
					if lang == "json" {
						return nil, "", ToolCallSourceFencedJSON, &ParseError{
							Source: ToolCallSourceFencedJSON,
							Reason: "unterminated markdown JSON code fence",
						}
					}
					break
				}
				bodyStart := lineEnd + 1
				bodyTrimmed := strings.TrimLeft(s[bodyStart:], " \t\r\n")
				isJSONFence := lang == "json" || (lang == "" && strings.HasPrefix(bodyTrimmed, "{"))

				bodyEnd, afterClose, closed := findClosingFence(s, bodyStart, fenceChar, fenceLen, isJSONFence)
				if !closed {
					if isJSONFence {
						return nil, "", ToolCallSourceFencedJSON, &ParseError{
							Source: ToolCallSourceFencedJSON,
							Reason: "unterminated markdown JSON code fence",
						}
					}
					break
				}
				if isJSONFence {
					blocks = append(blocks, extractedToolBlock{
						source:  ToolCallSourceFencedJSON,
						payload: strings.TrimSpace(s[bodyStart:bodyEnd]),
					})
				}
				prose.WriteByte('\n')
				i = afterClose
				continue
			}
		}

		if strings.HasPrefix(s[i:], xmlOpenTag) && isXMLToolCallOpen(s, i) {
			afterOpen := i + len(xmlOpenTag)
			closePos, closed := findXMLCloseTag(s, afterOpen)
			if !closed {
				return nil, "", ToolCallSourceXMLTag, &ParseError{
					Source: ToolCallSourceXMLTag,
					Reason: "unclosed <tool_call> tag",
				}
			}
			blocks = append(blocks, extractedToolBlock{
				source:  ToolCallSourceXMLTag,
				payload: strings.TrimSpace(s[afterOpen:closePos]),
			})
			prose.WriteByte('\n')
			i = closePos + len(xmlCloseTag)
			continue
		}

		prose.WriteByte(s[i])
		i++
	}

	return blocks, prose.String(), ToolCallSourceNone, nil
}

func matchOpeningFenceLine(s string, lineStart int) (byte, int, string, int, bool) {
	p := skipHorizontalSpace(s, lineStart)
	if p >= len(s) || (s[p] != '`' && s[p] != '~') {
		return 0, 0, "", 0, false
	}
	fenceChar := s[p]
	fenceLen := countByteRun(s, p, fenceChar)
	if fenceLen < 3 {
		return 0, 0, "", 0, false
	}
	lineEnd := len(s)
	if nl := strings.IndexByte(s[p+fenceLen:], '\n'); nl >= 0 {
		lineEnd = p + fenceLen + nl
	}
	infoRaw := s[p+fenceLen : lineEnd]
	// CommonMark §4.5: backtick code fence info strings cannot contain backticks.
	if fenceChar == '`' && strings.ContainsRune(infoRaw, '`') {
		return 0, 0, "", 0, false
	}
	return fenceChar, fenceLen, infoRaw, lineEnd, true
}

func findClosingFence(s string, bodyStart int, fenceChar byte, minFenceLen int, trackJSONStrings bool) (int, int, bool) {
	inString := false
	escaped := false
	pos := bodyStart

	for pos < len(s) {
		atLineStart := pos == bodyStart || s[pos-1] == '\n'
		if atLineStart && !inString {
			if afterLine, ok := matchClosingFenceLine(s, pos, fenceChar, minFenceLen); ok {
				return pos, afterLine, true
			}
		}

		if !trackJSONStrings {
			nl := strings.IndexByte(s[pos:], '\n')
			if nl < 0 {
				break
			}
			pos += nl + 1
			continue
		}

		b := s[pos]
		if !inString {
			if b == '"' {
				inString = true
			}
		} else if escaped {
			escaped = false
		} else {
			switch b {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
		}
		pos++
	}
	return -1, -1, false
}

func matchClosingFenceLine(s string, lineStart int, fenceChar byte, minFenceLen int) (int, bool) {
	p := skipHorizontalSpace(s, lineStart)
	if p >= len(s) || s[p] != fenceChar {
		return 0, false
	}
	runLen := countByteRun(s, p, fenceChar)
	if runLen < minFenceLen {
		return 0, false
	}
	lineEnd := len(s)
	if nl := strings.IndexByte(s[p+runLen:], '\n'); nl >= 0 {
		lineEnd = p + runLen + nl
	}
	trailing := s[p+runLen : lineEnd]
	for i := 0; i < len(trailing); i++ {
		if trailing[i] != ' ' && trailing[i] != '\t' && trailing[i] != '\r' {
			return 0, false
		}
	}
	if lineEnd < len(s) {
		return lineEnd + 1, true
	}
	return lineEnd, true
}

func isXMLToolCallOpen(s string, openPos int) bool {
	if openPos > 0 && s[openPos-1] == '`' {
		return false
	}
	afterOpen := openPos + len(xmlOpenTag)
	if afterOpen < len(s) && s[afterOpen] == '`' {
		return false
	}
	rest := strings.TrimLeft(s[afterOpen:], " \t\r\n")
	if rest == "" || rest[0] == '{' || strings.HasPrefix(rest, xmlCloseTag) {
		return true
	}
	_, hasClose := findXMLCloseTag(s, afterOpen)
	return hasClose
}

func findXMLCloseTag(s string, start int) (int, bool) {
	inString := false
	escaped := false
	for pos := start; pos < len(s); pos++ {
		if !inString && strings.HasPrefix(s[pos:], xmlCloseTag) {
			return pos, true
		}
		b := s[pos]
		if !inString {
			if b == '"' {
				inString = true
			}
			continue
		}
		if escaped {
			escaped = false
			continue
		}
		switch b {
		case '\\':
			escaped = true
		case '"':
			inString = false
		}
	}
	return -1, false
}

// extractEmbeddedEnvelopes scans prose for JSON tool-call envelopes starting with
// "name", "arguments", "id", or "function", ignoring non-JSON prose braces (such
// as {"name": string}) and non-tool JSON examples (such as {"name": "Alice"})
// while rejecting multiple envelopes or concatenated JSON values with
// ErrConcatenatedJSON.
func extractEmbeddedEnvelopes(s string) (string, int, error) {
	var found []string
	offset := 0

	for offset < len(s) {
		idx := strings.IndexByte(s[offset:], '{')
		if idx < 0 {
			break
		}
		pos := offset + idx
		if !hasEnvelopeKeyPrefix(s[pos+1:]) {
			offset = pos + 1
			continue
		}

		end, balanced := extractBalancedJSONObject(s, pos)
		if !balanced {
			if looksLikeToolEnvelopeAttempt(s[pos:]) {
				found = append(found, strings.TrimSpace(s[pos:]))
				break
			}
			offset = pos + 1
			continue
		}

		objSlice := s[pos:end]
		kind := classifyEmbeddedObject(objSlice)
		switch kind {
		case embeddedNotTool:
			offset = pos + 1
			continue
		case embeddedNonToolJSON:
			offset = end
			continue
		case embeddedToolCandidate:
			found = append(found, objSlice)
			if len(found) > 1 {
				return "", len(found), &ParseError{
					Source: ToolCallSourceRawJSON,
					Reason: "multiple concatenated JSON values detected in a single response",
					Err:    ErrConcatenatedJSON,
				}
			}
			after := strings.TrimLeft(s[end:], " \t\r\n")
			if strings.HasPrefix(after, "{") || strings.HasPrefix(after, "[") {
				return "", 2, &ParseError{
					Source: ToolCallSourceRawJSON,
					Reason: "multiple concatenated JSON values detected in a single response",
					Err:    ErrConcatenatedJSON,
				}
			}
			offset = end
		}
	}

	if len(found) > 1 {
		return "", len(found), &ParseError{
			Source: ToolCallSourceRawJSON,
			Reason: "multiple concatenated JSON values detected in a single response",
			Err:    ErrConcatenatedJSON,
		}
	}
	if len(found) == 1 {
		return found[0], 1, nil
	}
	return "", 0, nil
}

func hasEnvelopeKeyPrefix(afterOpenBrace string) bool {
	trimmed := strings.TrimLeft(afterOpenBrace, " \t\r\n")
	for _, key := range []string{`"name"`, `"arguments"`, `"id"`, `"function"`} {
		if len(trimmed) >= len(key) && strings.EqualFold(trimmed[:len(key)], key) {
			rest := strings.TrimLeft(trimmed[len(key):], " \t\r\n")
			if strings.HasPrefix(rest, ":") {
				return true
			}
		}
	}
	return false
}

type embeddedClass uint8

const (
	embeddedNotTool embeddedClass = iota
	embeddedNonToolJSON
	embeddedToolCandidate
)

func classifyEmbeddedObject(objSlice string) embeddedClass {
	sanitized, _ := SanitizeJSONControlChars([]byte(objSlice))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(sanitized, &fields); err != nil {
		if looksLikeToolEnvelopeAttempt(objSlice) {
			return embeddedToolCandidate
		}
		return embeddedNotTool
	}
	hasName := false
	hasArgs := false
	hasFunc := false
	for k := range fields {
		switch {
		case strings.EqualFold(k, "name"):
			hasName = true
		case strings.EqualFold(k, "arguments"):
			hasArgs = true
		case strings.EqualFold(k, "function"):
			hasFunc = true
		}
	}
	if hasFunc || (hasName && hasArgs) {
		return embeddedToolCandidate
	}
	return embeddedNonToolJSON
}

func looksLikeToolEnvelopeAttempt(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, `"arguments"`) || strings.Contains(lower, `"function"`)
}

func extractBalancedJSONObject(s string, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false

	for i := start; i < len(s); i++ {
		b := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch b {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return -1, false
}

func skipHorizontalSpace(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos
}

func countByteRun(s string, pos int, ch byte) int {
	n := 0
	for pos+n < len(s) && s[pos+n] == ch {
		n++
	}
	return n
}
