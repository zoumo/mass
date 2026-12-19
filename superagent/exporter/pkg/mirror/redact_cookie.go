package mirror

import (
	"regexp"
	"strings"
)

const (
	hiddenCredential = "[已隐藏凭据]"
	cookieLabel      = `(?:set-)?cookie`
	cookieFold       = `\r?\n[ \t]+;?[ \t]*[A-Za-z0-9._-]+[ \t]*=[^\r\n]*`
)

var (
	headerArgument    = regexp.MustCompile(`(?m)(^|[ \t(>|\x60])(?:--header(?:=|[ \t]+)|-H[ \t]*)`)
	headerNameLiteral = strings.NewReplacer(`"`, "", "'", "", `\`, "", "\r", "", "\n", "")
	// A complete quoted HTTP header ends at its closing quote, unless the
	// argument continues immediately after it. Let the line rule handle those.
	quotedCookieHeader = regexp.MustCompile(`(?i)(?:"[ \t]*` + cookieLabel + `[ \t]*[:=](?:\\.|[^"\\\r\n])*(")|'[ \t]*` +
		cookieLabel + `[ \t]*[:=](?:\\.|[^'\\\r\n])*('))([ \t\x60)]|$)`)
	// The line rule also handles double-quoted labels whose values were not JSON.
	cookieHeader = regexp.MustCompile(`(?mi)(^|[ \t(>])(?:[\x60"'*_~]*` + cookieLabel + `[\x60'*_~]*[ \t]*[:=]|[\x60*_~]*"` +
		cookieLabel + `"[\x60*_~]*[ \t]*[:=])[^\r\n]*(?:` + cookieFold + `)*`)
	foldedCookieLine     = regexp.MustCompile(`^` + cookieFold)
	redactedCookieMember = regexp.MustCompile(`(?i)^([ \t(>]?[\x60*_~]*)"` + cookieLabel + `"` + jsonMemberSeparator +
		regexp.QuoteMeta(hiddenJSONCredential))
	delimited    = regexp.MustCompile(`\x60[^\x60\r\n]+\x60|\*\*[^*\r\n]+\*\*|__[^_\r\n]+__`)
	cookiePair   = regexp.MustCompile(`^[ \t\x60"']*[A-Za-z0-9!#$%&'*+.^_|~-]+[ \t]*=`)
	tableDivider = regexp.MustCompile(`^:?-+:?$`)
)

func isCookieName(name string) bool {
	return strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "Set-Cookie")
}

func redactCookies(value string) string {
	if !strings.Contains(strings.ToLower(value), "cookie") {
		return value
	}
	value = redactCookieArguments(value)
	if !strings.Contains(value, "|") {
		return redactCookieText(value)
	}
	lines := strings.Split(value, "\n")
	var chunks []string
	var columns []bool
	plain := 0
	for i, line := range lines {
		cells := markdownTableCells(line)
		outerPipe := strings.HasPrefix(strings.TrimSpace(line), "|")
		if len(cells) == 0 || len(cells) == 1 && !outerPipe {
			columns = nil
			continue
		}
		header := false
		if i+1 < len(lines) {
			next := markdownTableCells(lines[i+1])
			header = len(next) == len(cells) && isTableDivider(lines[i+1], next)
		}
		if !header && columns == nil && !outerPipe {
			continue
		}
		if plain < i {
			chunks = append(chunks, redactCookieText(strings.Join(lines[plain:i], "\n")))
		}
		switch {
		case header:
			columns = make([]bool, len(cells))
			for j, cell := range cells {
				columns[j] = isTableCookieLabel(line[cell.start:cell.end])
			}
		case !isTableDivider(line, cells):
			line = redactCookieRow(line, cells, columns)
		}
		chunks = append(chunks, line)
		plain = i + 1
	}
	if plain < len(lines) {
		chunks = append(chunks, redactCookieText(strings.Join(lines[plain:], "\n")))
	}
	return strings.Join(chunks, "\n")
}

func redactCookieArguments(value string) string {
	var result strings.Builder
	last := 0
	for _, match := range headerArgument.FindAllStringIndex(value, -1) {
		if match[0] < last {
			continue
		}
		start := match[1]
		end := start + headerArgumentEnd(value[start:])
		word := value[start:end]
		separator := strings.IndexAny(word, ":=")
		if separator < 0 || !isCookieName(strings.TrimSpace(headerNameLiteral.Replace(word[:separator]))) {
			continue
		}
		quote := byte('\'')
		if word[0] == '"' {
			quote = '"'
		}
		result.WriteString(value[last:start])
		result.WriteByte(quote)
		result.WriteString(hiddenCredential)
		result.WriteByte(quote)
		last = end
	}
	if last == 0 {
		return value
	}
	result.WriteString(value[last:])
	return result.String()
}

// Scan a literal shell word without evaluating it. Adjacent quoted, unquoted
// and escaped pieces belong to one argument. A Markdown backtick outside the
// argument ends the span, and an unmatched quote cannot consume the next line.
func headerArgumentEnd(value string) int {
	var quote byte
	for i := 0; i < len(value); i++ {
		ch := value[i]
		if ch == '\\' && quote != '\'' && i+1 < len(value) {
			i++
			if value[i] == '\r' && i+1 < len(value) && value[i+1] == '\n' {
				i++
			}
			continue
		}
		if ch == '\n' || ch == '\r' {
			return i
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
		case ' ', '\t', '|', '&', ';', '(', ')', '<', '>', '\x60':
			return i
		}
	}
	return len(value)
}

func redactCookieText(value string) string {
	value = quotedCookieHeader.ReplaceAllString(value, "${1}${2}"+hiddenCredential+"${1}${2}${3}")
	// Handle headers inside a code span or bold phrase before interpreting
	// trailing prose as part of a plain header line.
	value = delimited.ReplaceAllStringFunc(value, func(span string) string {
		width := 1
		if span[0] != '\x60' {
			width = 2
		}
		content := span[width : len(span)-width]
		if isCookieName(strings.Trim(content, " \t:=")) {
			// A formatted label can have its value outside the span.
			return span
		}
		content = redactCookieLines(content)
		return span[:width] + content + span[len(span)-width:]
	})
	return redactCookieLines(value)
}

func redactCookieLines(value string) string {
	var result strings.Builder
	last := 0
	for _, match := range cookieHeader.FindAllStringSubmatchIndex(value, -1) {
		start := match[0]
		// Match the entire member, not just the line where its key starts.
		jsonMember := redactedCookieMember.FindStringSubmatchIndex(value[start:])
		if len(jsonMember) >= 4 && hasCopiedJSONMemberBoundary(value[start:start+jsonMember[3]], value[start+jsonMember[1]:], true) {
			continue
		}
		result.WriteString(value[last:match[3]])
		result.WriteString(hiddenCredential)
		last = match[1]
	}
	if last == 0 {
		return value
	}
	result.WriteString(value[last:])
	return result.String()
}

// A closed quoted value may be followed by evidence on the same line.
// Outside public URLs, assignments and separators still indicate possible
// cookie parameters. In that case leave the field to full HTTP redaction.
func hasCookieEvidenceSuffix(suffix string) bool {
	if suffix == "" || suffix[0] != ' ' && suffix[0] != '\t' {
		return false
	}
	line := suffix
	if newline := strings.IndexAny(suffix, "\r\n"); newline >= 0 {
		if foldedCookieLine.MatchString(suffix[newline:]) {
			return false
		}
		line = suffix[:newline]
	}
	last := 0
	for _, loc := range httpURL.FindAllStringIndex(line, -1) {
		if strings.ContainsAny(line[last:loc[0]], "=;,") || !safeURL(line[loc[0]:loc[1]]) {
			return false
		}
		last = loc[1]
	}
	return !strings.ContainsAny(line[last:], "=;,")
}

type tableCell struct{ start, end int }

func redactCookieRow(line string, cells []tableCell, columns []bool) string {
	var row strings.Builder
	last := 0
	for i, cell := range cells {
		raw := line[cell.start:cell.end]
		body := strings.TrimSpace(raw)
		if body == "" {
			continue
		}
		horizontal := i < len(columns) && columns[i]
		vertical := i > 0 && isTableCookieLabel(line[cells[i-1].start:cells[i-1].end]) && cookiePair.MatchString(raw)
		switch {
		case horizontal || vertical:
			body = hiddenCredential
		case !isTableCookieLabel(body):
			body = redactCookieText(body)
		}
		if body == strings.TrimSpace(raw) {
			continue
		}
		start := cell.end - len(strings.TrimLeft(raw, " \t"))
		end := cell.start + len(strings.TrimRight(raw, " \t\r"))
		row.WriteString(line[last:start])
		row.WriteString(body)
		last = end
	}
	if last == 0 {
		return line
	}
	row.WriteString(line[last:])
	return row.String()
}

func markdownTableCells(line string) []tableCell {
	if !strings.Contains(line, "|") {
		return nil
	}
	var cells []tableCell
	start := 0
	escaped := false
	for i, b := range []byte(line) {
		if b == '|' && !escaped {
			cells = append(cells, tableCell{start, i})
			start = i + 1
		}
		escaped = b == '\\' && !escaped
	}
	cells = append(cells, tableCell{start, len(line)})
	if strings.TrimSpace(line[:cells[0].end]) == "" {
		cells = cells[1:]
	}
	if len(cells) > 0 && strings.TrimSpace(line[cells[len(cells)-1].start:]) == "" {
		cells = cells[:len(cells)-1]
	}
	return cells
}

func isTableDivider(line string, cells []tableCell) bool {
	for _, cell := range cells {
		if !tableDivider.MatchString(strings.TrimSpace(line[cell.start:cell.end])) {
			return false
		}
	}
	return len(cells) > 0
}

func isTableCookieLabel(value string) bool {
	return isCookieName(strings.Trim(value, " \t\r:`*_~\"'"))
}
