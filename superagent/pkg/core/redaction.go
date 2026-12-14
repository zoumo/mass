package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
)

const redactionMarker = "[redacted]"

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
