package mirror

import (
	"encoding/json"
	"regexp"
	"strings"
)

var (
	jsonObjectStart = regexp.MustCompile(`\{[ \t\r\n]*"`)
	jsonLogLevel    = regexp.MustCompile(`(?i)^(?:trace|debug|info|notice|warn(?:ing)?|error|fatal|critical|panic)$`)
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

// Scan inline objects as well as JSON Lines. Walk nested objects in the same
// pass, so mixed arrays keep business values and nested objects are not
// repeatedly decoded. Replace with JSON strings to keep the surrounding JSON valid.
func redactJSON(value string) string {
	var result strings.Builder
	last, consumed := 0, 0
	for _, match := range jsonObjectStart.FindAllStringIndex(value, -1) {
		start := match[0]
		if start < consumed {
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
				edits = append(edits[:frame.firstEdit], jsonRedaction{frame.start, end, `"[已隐藏凭据]"`})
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
			edits = append(edits, jsonRedaction{start, end, `"[已隐藏凭据]"`})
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
