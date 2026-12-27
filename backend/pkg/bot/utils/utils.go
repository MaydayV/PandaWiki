package utils

import (
	"bytes"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer/html"
)

var botMarkdownConverter = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithRendererOptions(html.WithXHTML()),
)

func Markdown2HTML(md string) string {
	var body bytes.Buffer
	if err := botMarkdownConverter.Convert([]byte(md), &body); err != nil {
		return md
	}
	return "<!DOCTYPE html><html><head><meta charset=\"utf-8\"/></head><body>" + body.String() + "</body></html>"
}
