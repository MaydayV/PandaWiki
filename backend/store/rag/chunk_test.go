package rag

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chaitin/panda-wiki/utils"
	"github.com/pkoukk/tiktoken-go"
)

func TestSplitMarkdownChunks(t *testing.T) {
	tiktoken.SetBpeLoader(&utils.Localloader{})

	chunks, err := SplitMarkdownChunks("# Title\n\nparagraph one.\n\n## Section\n\nparagraph two.", 512)
	if err != nil {
		t.Fatalf("SplitMarkdownChunks failed: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d: %#v", len(chunks), chunks)
	}
	if !strings.Contains(chunks[0], "# Title") {
		t.Fatalf("first chunk should contain title section")
	}
	if !strings.Contains(chunks[1], "# Title") || !strings.Contains(chunks[1], "## Section") {
		t.Fatalf("child section should preserve parent heading breadcrumb, got: %q", chunks[1])
	}
}

func TestSplitMarkdownChunksIgnoresCodeBlockComments(t *testing.T) {
	tiktoken.SetBpeLoader(&utils.Localloader{})

	md := strings.Join([]string{
		"# Setup",
		"",
		"```bash",
		"# This is a bash comment, not a heading",
		"echo hello",
		"## Another comment",
		"```",
		"",
		"~~~python",
		"# Python comment",
		"print('ok')",
		"~~~",
		"",
		"## Usage",
		"",
		"Run the command.",
	}, "\n")

	chunks, err := SplitMarkdownChunks(md, 512)
	if err != nil {
		t.Fatalf("SplitMarkdownChunks failed: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks (code comments must not split), got %d: %#v", len(chunks), chunks)
	}
	if !strings.Contains(chunks[0], "# This is a bash comment") || !strings.Contains(chunks[0], "# Python comment") {
		t.Fatalf("first chunk should keep code blocks intact, got: %q", chunks[0])
	}
	if !strings.Contains(chunks[1], "# Setup") || !strings.Contains(chunks[1], "## Usage") {
		t.Fatalf("second chunk should carry breadcrumb from # Setup, got: %q", chunks[1])
	}
}

func TestSplitMarkdownChunksTokenOverlap(t *testing.T) {
	tiktoken.SetBpeLoader(&utils.Localloader{})

	words := make([]string, 60)
	for i := range words {
		words[i] = "tokenword" + strings.Repeat("x", i%3)
	}
	text := strings.Join(words, " ")

	chunks, err := SplitMarkdownChunks(text, 20)
	if err != nil {
		t.Fatalf("SplitMarkdownChunks failed: %v", err)
	}
	if len(chunks) < 3 {
		t.Fatalf("expected multiple overlapped chunks, got %d", len(chunks))
	}
	// Adjacent chunks should share overlapping tokens at the boundary.
	firstWords := strings.Fields(chunks[0])
	secondWords := strings.Fields(chunks[1])
	lastOfFirst := firstWords[len(firstWords)-1]
	if !strings.Contains(chunks[1], lastOfFirst) && secondWords[0] != lastOfFirst {
		t.Fatalf("expected ~10%% overlap between chunk 0 (%q) and chunk 1 (%q)", chunks[0], chunks[1])
	}
}

func TestSplitMarkdownChunksPreservesValidUTF8ForChineseAndEmoji(t *testing.T) {
	tiktoken.SetBpeLoader(&utils.Localloader{})

	text := strings.Repeat("端侧向量检索与多语言部署指南🚀🎉🔥测试片段，", 20)
	for _, limit := range []int{5, 7, 11} {
		chunks, err := SplitMarkdownChunks(text, limit)
		if err != nil {
			t.Fatalf("SplitMarkdownChunks(limit=%d) failed: %v", limit, err)
		}
		if len(chunks) < 2 {
			t.Fatalf("expected multiple chunks for limit=%d, got %d", limit, len(chunks))
		}
		for idx, ch := range chunks {
			if !utf8.ValidString(ch) {
				t.Fatalf("chunk %d (limit=%d) is invalid UTF-8: %q", idx, limit, ch)
			}
			if strings.ContainsRune(ch, utf8.RuneError) {
				t.Fatalf("chunk %d (limit=%d) contains U+FFFD replacement rune: %q", idx, limit, ch)
			}
		}
	}
}

func TestSplitByTokenLimitDoesNotDropChineseOrEmojiCharacters(t *testing.T) {
	tiktoken.SetBpeLoader(&utils.Localloader{})

	cases := []struct {
		name      string
		input     string
		limit     int
		minChunks int
	}{
		{name: "repro limit=5 does not drop trailing emoji", input: "中中中中🚀", limit: 5, minChunks: 1},
		{name: "tight limit=3 splits across CJK and emoji", input: "中中中中🚀", limit: 3, minChunks: 2},
		{name: "multi-chunk limit=5 preserves all CJK and emoji", input: "中中中中🚀中中中中🚀", limit: 5, minChunks: 2},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chunks, err := splitByTokenLimit(tc.input, tc.limit)
			if err != nil {
				t.Fatalf("splitByTokenLimit failed: %v", err)
			}
			if len(chunks) < tc.minChunks {
				t.Fatalf("expected >= %d chunks, got %d (%q)", tc.minChunks, len(chunks), chunks)
			}
			for idx, ch := range chunks {
				if !utf8.ValidString(ch) {
					t.Fatalf("chunk %d is invalid UTF-8: %q", idx, ch)
				}
			}
			if got := strings.Join(chunks, ""); got != tc.input {
				t.Fatalf("expected lossless reconstruction %q, got %q (chunks=%q)", tc.input, got, chunks)
			}
		})
	}
}

func TestSplitMarkdownChunksEmpty(t *testing.T) {
	chunks, err := SplitMarkdownChunks("   ", 512)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("expected no chunks for empty input")
	}
}
