package mirror

import (
	"encoding/json"
	"regexp"
	"strings"
)

var (
	jsonRedactionStart = regexp.MustCompile(`(?i)\{[ \t\r\n]*"|"` + cookieLabel + `"` + jsonMemberSeparator)
	jsonMemberName     = regexp.MustCompile(`^"(?:\\.|[^"\\\r\n])*"` + jsonMemberSeparator)
	jsonLogLevel       = regexp.MustCompile(`(?i)^(?:trace|debug|info|notice|warn(?:ing)?|error|fatal|critical|panic)$`)
)

const (
	hiddenJSONCredential = `"` + hiddenCredential + `"`
	jsonMemberSeparator  = `[ \t\r\n]*:[ \t\r\n]*`
)

type jsonRedaction struct {
	start, end  int
	replacement string
}

type jsonFrame struct {
	start, firstEdit int
	kind             json.Delim
	key              string
	hasKey, cookie   bool
	logLevel, logMsg bool
}

// Scan inline objects, JSON Lines and copied Cookie members. Walk nested
// objects in the same pass, so mixed arrays keep business values. Replace
// redacted values with JSON strings to keep the surrounding JSON valid.
func redactJSON(value string) string {
	var result strings.Builder
	last, consumed := 0, 0
	for _, match := range jsonRedactionStart.FindAllStringIndex(value, -1) {
		start := match[0]
		if start < consumed {
			continue
		}
		if value[start] == '"' {
			// A member copied without its enclosing object still has one
			// complete JSON value. Stop before any neighboring members or prose.
			valueStart := match[1]
			decoder := json.NewDecoder(strings.NewReader(value[valueStart:]))
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				continue
			}
			end := valueStart + int(decoder.InputOffset())
			if !hasCopiedJSONMemberBoundary(value[:start], value[end:], raw[0] == '"') {
				// Decode can accept just a prefix, for example true in
				// trueSession=... . Leave the original header to HTTP redaction.
				continue
			}
			consumed = end
			result.WriteString(value[last:valueStart])
			result.WriteString(hiddenJSONCredential)
			last = consumed
			continue
		}
		edits, end := scanJSONObject(value[start:])
		consumed = start + end
		for _, edit := range edits {
			result.WriteString(value[last : start+edit.start])
			result.WriteString(edit.replacement)
			last = start + edit.end
		}
	}
	if last == 0 {
		return value
	}
	result.WriteString(value[last:])
	return result.String()
}

// A copied primitive needs a structural boundary. A quoted value also has
// an explicit closing quote, so separate prose may follow it. A decoder
// offset alone cannot distinguish a primitive from part of an HTTP cookie name.
func hasCopiedJSONMemberBoundary(prefix, suffix string, quoted bool) bool {
	originalSuffix := suffix
	suffix = strings.TrimLeft(suffix, " \t")
	if strings.HasPrefix(suffix, ",") {
		suffix = strings.TrimLeft(suffix[1:], " \t")
		if jsonMemberName.MatchString(suffix) {
			return true
		}
	}
	if suffix == "" || suffix[0] == '}' {
		return true
	}
	if suffix[0] == '\r' || suffix[0] == '\n' {
		return !foldedCookieLine.MatchString(suffix)
	}
	if suffix[0] != '\x60' {
		return quoted && hasCookieEvidenceSuffix(originalSuffix)
	}
	open := strings.LastIndexAny(prefix, "\x60\r\n")
	if open < 0 || prefix[open] != '\x60' {
		return false
	}
	openRun := 1
	for open-openRun >= 0 && prefix[open-openRun] == '\x60' {
		openRun++
	}
	after := strings.TrimLeft(suffix, "\x60")
	return len(suffix)-len(after) == openRun &&
		(after == "" || strings.ContainsRune(" \t\r\n.,;:!?)]}>", rune(after[0])))
}

func scanJSONObject(source string) ([]jsonRedaction, int) {
	decoder := json.NewDecoder(strings.NewReader(source))
	decoder.UseNumber()
	var stack []jsonFrame
	var edits []jsonRedaction
	for {
		before := int(decoder.InputOffset())
		token, err := decoder.Token()
		end := int(decoder.InputOffset())
		if err != nil {
			// Keep redactions for complete members before malformed text.
			return edits, end
		}
		delim, _ := token.(json.Delim)
		if delim == '}' || delim == ']' {
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			switch {
			case frame.cookie:
				edits = append(edits[:frame.firstEdit], jsonRedaction{frame.start, end, hiddenJSONCredential})
			case frame.logLevel && frame.logMsg:
				edits = append(edits[:frame.firstEdit], jsonRedaction{frame.start, end, `"[已隐藏运行日志]"`})
			}
			if len(stack) == 0 {
				return edits, end
			}
			continue
		}

		var cookie bool
		if len(stack) > 0 {
			frame := &stack[len(stack)-1]
			if frame.kind == '{' {
				if !frame.hasKey {
					frame.key, _ = token.(string)
					frame.hasKey = true
					continue
				}
				frame.hasKey = false
				cookie = isCookieName(frame.key)
				switch strings.ToLower(frame.key) {
				case "level", "levelname", "severity":
					frame.logLevel = frame.logLevel || isJSONLogLevel(token)
				case "msg", "message":
					_, isString := token.(string)
					frame.logMsg = frame.logMsg || isString
				}
			}
		}
		if delim == '{' || delim == '[' {
			stack = append(stack, jsonFrame{start: end - 1, firstEdit: len(edits), kind: delim, cookie: cookie})
		} else if cookie {
			_, payload, _ := strings.Cut(source[before:end], ":")
			start := end - len(strings.TrimLeft(payload, " \t\r\n"))
			edits = append(edits, jsonRedaction{start, end, hiddenJSONCredential})
		}
	}
}

func isJSONLogLevel(token json.Token) bool {
	switch token := token.(type) {
	case string:
		return jsonLogLevel.MatchString(token)
	case json.Number:
		switch token.String() {
		case "10", "20", "30", "40", "50", "60":
			return true
		}
	}
	return false
}
