package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const redactionMarker = "[redacted]"

// Walk the encoded frame in wire order to preserve duplicate members and
// numbers. Only event.native.raw allows replacing boolean and null literals.
func redactNativeFrame(body []byte, tokens []string) (string, error) {
	var replacements []string
	for _, token := range tokens {
		if token == "" {
			continue
		}
		replacements = append(replacements, token, redactionMarker)
		encoded, err := json.Marshal(token)
		if err != nil {
			return "", err
		}
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != token {
			replacements = append(replacements, escaped, redactionMarker)
		}
	}
	if len(replacements) == 0 {
		return string(body), nil
	}

	replace := strings.NewReplacer(replacements...)
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	nativePath := [...]string{"event", "native", "raw"}
	var depth int
	var pathDepth int // Number of open objects reached through nativePath.
	var nextOnPath bool
	var output strings.Builder
	var offset int64
	var escapedNeedles map[byte][]string
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			output.Write(body[offset:])
			return output.String(), nil
		}
		if err != nil {
			return "", err
		}
		end := decoder.InputOffset()
		entersPath := nextOnPath
		nextOnPath = false
		inRaw := pathDepth == len(nativePath)

		var redacted string
		switch value := token.(type) {
		case json.Delim:
			switch value {
			case '{', '[':
				depth++
				if value == '{' && entersPath {
					pathDepth++
				}
			case '}', ']':
				depth--
				pathDepth = min(pathDepth, max(0, depth-1))
			}
			continue
		case string:
			// The frame came from json.Marshal, so an object key is followed by
			// a colon without intervening whitespace.
			nextOnPath = !inRaw && depth == pathDepth+1 &&
				value == nativePath[pathDepth] && end < int64(len(body)) && body[end] == ':'
			redacted = replace.Replace(value)
			if redacted == value {
				continue
			}
			// Between token offsets, the decoder may have skipped a comma or colon.
			start += int64(bytes.IndexByte(body[start:end], '"'))
			if inRaw && !bytes.Equal(body[start+1:end-1], []byte(value)) {
				if escapedNeedles == nil {
					escapedNeedles = make(map[byte][]string)
					for i := 0; i < len(replacements); i += 2 {
						needle := replacements[i]
						if utf8.ValidString(needle) {
							escapedNeedles[needle[0]] = append(escapedNeedles[needle[0]], needle)
						}
					}
				}
				output.Write(body[offset : start+1])
				writeRedactedEscapedString(&output, body[start+1:end-1], value, escapedNeedles)
				offset = end - 1 // Leave the closing quote in the frame.
				continue
			}
		case json.Number:
			if replace.Replace(value.String()) == value.String() {
				continue
			}
			// A partial replacement would produce an invalid number.
			start = end - int64(len(value))
			redacted = redactionMarker
		case bool, nil:
			if !inRaw {
				continue
			}
			literal := "null"
			if value, ok := token.(bool); ok {
				literal = strconv.FormatBool(value)
			}
			if !slices.Contains(tokens, literal) {
				continue
			}
			start = end - int64(len(literal))
			redacted = redactionMarker
		default:
			continue
		}
		encoded, err := json.Marshal(redacted)
		if err != nil {
			return "", err
		}
		output.Write(body[offset:start])
		output.Write(encoded)
		offset = end
	}
}

// Map decoded UTF-8 boundaries back to the original JSON string contents.
// Go decodes a lone surrogate as U+FFFD. Copy that escape directly and keep
// matching within the runs on each side, where the decoded text is lossless.
func writeRedactedEscapedString(output *strings.Builder, raw []byte, value string, needles map[byte][]string) {
	offsets := make([]int, len(value)+1)
	var wireOffset, runStart int
	for i, r := range value {
		offsets[i] = wireOffset
		if raw[wireOffset] != '\\' {
			_, size := utf8.DecodeRune(raw[wireOffset:])
			wireOffset += size
			continue
		}
		if raw[wireOffset+1] != 'u' {
			wireOffset += 2
			continue
		}
		wireOffset += 6
		if r > 0xFFFF {
			wireOffset += 6 // The decoder combined a surrogate pair.
		} else if r == utf8.RuneError {
			codeUnit, _ := strconv.ParseUint(string(raw[wireOffset-4:wireOffset]), 16, 16)
			if utf16.IsSurrogate(rune(codeUnit)) {
				writeRedactedStringRun(output, raw, value[runStart:i], offsets[runStart:i+1], needles)
				output.Write(raw[wireOffset-6 : wireOffset])
				runStart = i + utf8.RuneLen(r)
			}
		}
	}
	offsets[len(value)] = wireOffset
	writeRedactedStringRun(output, raw, value[runStart:], offsets[runStart:], needles)
}

func writeRedactedStringRun(output *strings.Builder, raw []byte, value string, offsets []int, needles map[byte][]string) {
	var from int
	for at := range value {
		if at < from {
			continue
		}
		// Match in the same order as strings.Replacer when needles overlap.
		for _, needle := range needles[value[at]] {
			if strings.HasPrefix(value[at:], needle) {
				output.Write(raw[offsets[from]:offsets[at]])
				output.WriteString(redactionMarker)
				from = at + len(needle)
				break
			}
		}
	}
	output.Write(raw[offsets[from]:offsets[len(value)]])
}
