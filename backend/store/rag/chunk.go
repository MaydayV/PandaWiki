package rag

import (
	"strings"
	"unicode/utf8"

	"github.com/pkoukk/tiktoken-go"
)

const defaultChunkTokenLimit = 512

// SplitMarkdownChunks splits markdown by headings (ignoring headings inside fenced code blocks),
// preserves ancestor heading breadcrumbs on each section, and splits long sections with ~10% token overlap.
func SplitMarkdownChunks(markdown string, maxTokens int) ([]string, error) {
	if maxTokens <= 0 {
		maxTokens = defaultChunkTokenLimit
	}
	text := strings.TrimSpace(markdown)
	if text == "" {
		return nil, nil
	}

	sections := splitMarkdownSections(text)
	chunks := make([]string, 0, len(sections))
	for _, section := range sections {
		section = strings.TrimSpace(section)
		if section == "" {
			continue
		}
		parts, err := splitByTokenLimit(section, maxTokens)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, parts...)
	}
	return chunks, nil
}

type headingEntry struct {
	level int
	text  string
}

func splitMarkdownSections(markdown string) []string {
	lines := strings.Split(markdown, "\n")
	var sections []string
	var current strings.Builder
	var stack []headingEntry

	var inFence bool
	var fenceChar byte
	var fenceLen int

	var currentBreadcrumb string

	flush := func() {
		body := strings.TrimSpace(current.String())
		current.Reset()
		if body == "" {
			return
		}
		if currentBreadcrumb != "" {
			sections = append(sections, currentBreadcrumb+"\n"+body)
		} else {
			sections = append(sections, body)
		}
	}

	for _, line := range lines {
		if char, n, ok := parseFenceLine(line); ok {
			if !inFence {
				inFence = true
				fenceChar = char
				fenceLen = n
			} else if char == fenceChar && n >= fenceLen && isClosingFence(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			current.WriteString(line)
			current.WriteByte('\n')
			continue
		}

		if !inFence {
			if level, title, ok := parseATXHeading(line); ok {
				if current.Len() > 0 {
					flush()
				}
				// Pop headings at the same or deeper level, then push this heading.
				for len(stack) > 0 && stack[len(stack)-1].level >= level {
					stack = stack[:len(stack)-1]
				}
				currentBreadcrumb = formatHeadingBreadcrumb(stack)
				stack = append(stack, headingEntry{level: level, text: title})
				current.WriteString(line)
				current.WriteByte('\n')
				continue
			}
		}

		current.WriteString(line)
		current.WriteByte('\n')
	}
	flush()
	if len(sections) == 0 {
		return []string{markdown}
	}
	return sections
}

// parseFenceLine detects CommonMark fenced code block delimiters (``` or ~~~) with up to 3 leading spaces.
func parseFenceLine(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " ")
	leadingSpaces := len(line) - len(trimmed)
	if leadingSpaces > 3 || len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks (CommonMark spec).
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, fenceChar byte, minLen int) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

// parseATXHeading parses a CommonMark ATX heading (# .. ###### followed by whitespace or EOL).
func parseATXHeading(line string) (int, string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) == 0 || trimmed[0] != '#' {
		return 0, "", false
	}
	level := 0
	for level < len(trimmed) && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level > 6 {
		return 0, "", false
	}
	rest := trimmed[level:]
	if len(rest) > 0 && rest[0] != ' ' && rest[0] != '\t' {
		return 0, "", false
	}
	title := strings.TrimSpace(strings.TrimRight(rest, "# \t"))
	return level, title, true
}

func formatHeadingBreadcrumb(ancestors []headingEntry) string {
	if len(ancestors) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ancestors))
	for _, h := range ancestors {
		if h.text == "" {
			continue
		}
		parts = append(parts, strings.Repeat("#", h.level)+" "+h.text)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " > ")
}

func splitByTokenLimit(text string, maxTokens int) ([]string, error) {
	encoding, err := tiktoken.GetEncoding("cl100k_base")
	if err != nil {
		return nil, err
	}
	tokens := encoding.Encode(text, nil, nil)
	if len(tokens) <= maxTokens {
		return []string{text}, nil
	}

	// ~10% sliding overlap keeps boundary context intact while ensuring strict forward progress
	// and aligning slice boundaries to valid multi-byte UTF-8 rune boundaries (F19).
	overlap := maxTokens / 10
	step := maxTokens - overlap
	if step < 1 {
		step = 1
	}

	sourceHasReplacement := strings.ContainsRune(text, utf8.RuneError)
	result := make([]string, 0, (len(tokens)+step-1)/step)

	for i := 0; i < len(tokens); {
		// Align start forward past any partial leading UTF-8 bytes if needed.
		start := i
		end := start + maxTokens
		if end > len(tokens) {
			end = len(tokens)
		}

		// Extend end by up to 3 BPE tokens to complete any split multi-byte UTF-8 sequence.
		decoded := encoding.Decode(tokens[start:end])
		for !sourceHasReplacement && end < len(tokens) && end < start+maxTokens+3 && strings.HasSuffix(decoded, string(utf8.RuneError)) {
			end++
			decoded = encoding.Decode(tokens[start:end])
		}
		if !sourceHasReplacement {
			decoded = strings.TrimLeft(decoded, string(utf8.RuneError))
			decoded = strings.TrimRight(decoded, string(utf8.RuneError))
		}
		if decoded != "" && utf8.ValidString(decoded) {
			result = append(result, decoded)
		}
		if end >= len(tokens) {
			break
		}

		next := i + step
		// Advance next past a split multi-byte UTF-8 prefix while preserving strict monotonic progress.
		if !sourceHasReplacement {
			for next < end && next < len(tokens) && strings.HasPrefix(encoding.Decode(tokens[next:end]), string(utf8.RuneError)) {
				next++
			}
		}
		if next <= i {
			next = i + 1
		}
		i = next
	}
	return result, nil
}
