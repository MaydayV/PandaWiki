package utils

import (
	"strings"
	"testing"
)

func TestMarkdown2HTML(t *testing.T) {
	got := Markdown2HTML("# Hello\n\n- item 1\n- item 2\n")
	if !strings.Contains(got, "<!DOCTYPE html>") {
		t.Fatalf("expected complete HTML document, got %q", got)
	}
	if !strings.Contains(got, "<h1>Hello</h1>") {
		t.Fatalf("expected rendered heading, got %q", got)
	}
	if !strings.Contains(got, "<li>item 1</li>") {
		t.Fatalf("expected rendered list item, got %q", got)
	}
}
