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

	t.Run("unchanged md but missing newly configured translation language -> enqueue translate (F10)", func(t *testing.T) {
		node := pgrepo.GitHubSyncedNode{
			ID:               "n1",
			SHA:              "md-sha-1",
			Status:           int(domain.NodeStatusPublished),
			ImagesJSON:       []byte(`{"docs/stable.png:img-sha-1":"/static-file/k1"}`),
			TranslationsJSON: []byte(`{"zh-CN":{"name":"指南","content":"正文"}}`),
		}
		d := evaluateSyncedFileSkip(node, "md-sha-1", tree, true, []string{"zh-CN", "en-US"})
		assert.True(t, d.skipFetch)
		assert.False(t, d.needsPublish)
		assert.True(t, d.needsTranslate)

		// When all configured target languages are present, no translate needed.
		node.TranslationsJSON = []byte(`{"zh-CN":{"name":"指南","content":"正文"},"en-US":{"name":"Guide","content":"Body"}}`)
		d2 := evaluateSyncedFileSkip(node, "md-sha-1", tree, true, []string{"zh-CN", "en-US"})
		assert.True(t, d2.skipFetch)
		assert.False(t, d2.needsTranslate)
	})
}
