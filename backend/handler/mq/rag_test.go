package mq

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/chaitin/panda-wiki/domain"
)

func TestGroupUpdateDocID(t *testing.T) {
	tests := []struct {
		name           string
		latestDocID    string
		requestedDocID string
		want           string
	}{
		{
			name:           "prefer latest indexed release",
			latestDocID:    "latest-doc",
			requestedDocID: "requested-doc",
			want:           "latest-doc",
		},
		{
			name:           "fallback while latest release is not indexed",
			requestedDocID: "requested-doc",
			want:           "requested-doc",
		},
		{
			name: "no document available",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, groupUpdateDocID(tt.latestDocID, tt.requestedDocID))
		})
	}
}

func TestNodeReleaseVectorKeyTracksTranslations(t *testing.T) {
	k1 := nodeReleaseVectorKey("rel-1", "hello", nil)
	k2 := nodeReleaseVectorKey("rel-1", "hello", map[string]domain.NodeTranslationContent{
		"en-US": {Name: "Hello", Content: "world"},
	})
	k3 := nodeReleaseVectorKey("rel-1", "hello", map[string]domain.NodeTranslationContent{
		"en_us": {Name: "Hello", Content: "world"},
	})
	assert.NotEqual(t, k1, k2)
	assert.Equal(t, k2, k3)
}

func TestBuildTranslationIndexMap(t *testing.T) {
	m := buildTranslationIndexMap(map[string]domain.NodeTranslationContent{
		"en_us": {Name: "Guide", Content: "Body text"},
		"zh-CN": {Name: "指南", Content: "# 指南\n\n正文"},
		"ja-JP": {Name: "", Content: "   "},
	})
	require.Len(t, m, 2)
	assert.Equal(t, "# Guide\n\nBody text", m["en-US"])
	assert.Equal(t, "# 指南\n\n正文", m["zh-CN"])
}

func TestTranslateContentKeyIdempotent(t *testing.T) {
	node := &domain.Node{ID: "n1", Name: "Title", Content: "Body", Meta: domain.NodeMeta{Summary: "Sum"}}
	kA := translateContentKey(node, []string{"en-US", "zh-CN"})
	kB := translateContentKey(node, []string{"zh-CN", "en-US"})
	assert.Equal(t, kA, kB)

	nodeChanged := &domain.Node{ID: "n1", Name: "Title", Content: "Body v2", Meta: domain.NodeMeta{Summary: "Sum"}}
	assert.NotEqual(t, kA, translateContentKey(nodeChanged, []string{"en-US", "zh-CN"}))
}
