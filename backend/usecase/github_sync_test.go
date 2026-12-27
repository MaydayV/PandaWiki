package usecase

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/pkg/githubsync"
	pgrepo "github.com/chaitin/panda-wiki/repo/pg"
)

func TestShouldSkipSyncedFileChecksImageSHAAndPublishStatus(t *testing.T) {
	tree := map[string]githubsync.TreeEntry{
		"docs/guide.md":   {Path: "docs/guide.md", SHA: "md-sha-1", Type: "blob"},
		"docs/arch.png":   {Path: "docs/arch.png", SHA: "img-sha-2", Type: "blob"},
		"docs/stable.png": {Path: "docs/stable.png", SHA: "img-sha-1", Type: "blob"},
	}

	t.Run("unchanged md and unchanged image and published -> skip completely", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:         "n1",
			SHA:        "md-sha-1",
			Status:     int(domain.NodeStatusPublished),
			ImagesJSON: []byte(`{"docs/stable.png:img-sha-1":"/static-file/k1"}`),
		}
		skip, needsPublish := shouldSkipSyncedFile(node, "md-sha-1", tree, true)
		assert.True(t, skip)
		assert.False(t, needsPublish)
	})

	t.Run("unchanged md but replaced image SHA -> must re-sync (F11)", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:         "n1",
			SHA:        "md-sha-1",
			Status:     int(domain.NodeStatusPublished),
			ImagesJSON: []byte(`{"docs/arch.png:img-sha-old":"/static-file/k1"}`),
		}
		skip, needsPublish := shouldSkipSyncedFile(node, "md-sha-1", tree, true)
		assert.False(t, skip)
		assert.False(t, needsPublish)
	})

	t.Run("unchanged md and images but unpublished draft with autoPublish -> publish without re-fetch (F11)", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:         "n1",
			SHA:        "md-sha-1",
			Status:     int(domain.NodeStatusDraft),
			ImagesJSON: []byte(`{"docs/stable.png:img-sha-1":"/static-file/k1"}`),
		}
		skip, needsPublish := shouldSkipSyncedFile(node, "md-sha-1", tree, true)
		assert.True(t, skip)
		assert.True(t, needsPublish)
	})

	t.Run("changed md SHA -> must re-sync", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:     "n1",
			SHA:    "md-sha-old",
			Status: int(domain.NodeStatusPublished),
		}
		skip, needsPublish := shouldSkipSyncedFile(node, "md-sha-1", tree, true)
		assert.False(t, skip)
		assert.False(t, needsPublish)
	})

	t.Run("unchanged md but missing newly configured translation language -> enqueue only missing langs with overwrite=false (F10/R2-F10)", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:               "n1",
			SHA:              "md-sha-1",
			Status:           int(domain.NodeStatusPublished),
			ImagesJSON:       []byte(`{"docs/stable.png:img-sha-1":"/static-file/k1"}`),
			TranslationsJSON: []byte(`{"zh-CN":{"name":"指南","content":"正文"}}`),
		}
		d := evaluateSyncedFileSkip(node, "md-sha-1", tree, true, []string{"zh-CN", "en-US", "ja-JP"})
		assert.True(t, d.skipFetch)
		assert.False(t, d.needsPublish)
		assert.Equal(t, []string{"en-US", "ja-JP"}, d.missingTranslateLangs)

		task := buildSyncedTranslateTask(d.missingTranslateLangs, "src-key", false)
		assert.Equal(t, []string{"en-US", "ja-JP"}, task.langs)
		assert.False(t, task.overwrite)

		// When all configured target languages are present, no translate needed.
		node.TranslationsJSON = []byte(`{"zh-CN":{"name":"指南","content":"正文"},"en-US":{"name":"Guide","content":"Body"},"ja-JP":{"name":"ガイド","content":"本文"}}`)
		d2 := evaluateSyncedFileSkip(node, "md-sha-1", tree, true, []string{"zh-CN", "en-US", "ja-JP"})
		assert.True(t, d2.skipFetch)
		assert.Empty(t, d2.missingTranslateLangs)
	})

	t.Run("updated doc with existing non-empty AI summary preserves summary in SourceContentKey (R2-F9 + G3)", func(t *testing.T) {
		title := "Deploy Guide"
		newBody := "# Updated deploy body"
		existingSummary := "AI generated summary retained across git push"

		keyWithRealSummary := pgrepo.NodeSourceContentKey(title, newBody, existingSummary)
		keyWithEmptySummary := pgrepo.NodeSourceContentKey(title, newBody, "")
		assert.NotEqual(t, keyWithEmptySummary, keyWithRealSummary)

		task := buildSyncedTranslateTask([]string{"en-US"}, keyWithRealSummary, true)
		assert.Equal(t, keyWithRealSummary, task.sourceKey)
		assert.True(t, task.overwrite)
	})
}
