package domain

import (
	"database/sql/driver"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeMetaValueReceiverPreservesInternalFields(t *testing.T) {
	original := NodeMeta{
		Summary: "summary",
		GitHubSync: &NodeGitHubSync{
			Repo:   "owner/repo",
			Path:   "docs/guide.md",
			SHA:    "abc123",
			Images: map[string]string{"img.png:sha1": "/static-file/k1"},
		},
		LastSummaryContentKey: "summary-content-key",
		LastSummaryRequestID:  "summary-request-id",
		LastVectorContentKey:  "vector-content-key",
		LastVectorRequestID:   "vector-request-id",
	}

	// Pass NodeMeta by value (as GORM does for struct fields and map[string]any{"meta": node.Meta}).
	var valuer driver.Valuer = original
	value, err := valuer.Value()
	require.NoError(t, err)

	data, ok := value.([]byte)
	require.True(t, ok)
	assert.JSONEq(t, `{
		"summary": "summary",
		"emoji": "",
		"content_type": "",
		"github_sync": {
			"repo": "owner/repo",
			"path": "docs/guide.md",
			"sha": "abc123",
			"images": {"img.png:sha1": "/static-file/k1"}
		},
		"last_summary_content_key": "summary-content-key",
		"last_summary_request_id": "summary-request-id",
		"last_vector_content_key": "vector-content-key",
		"last_vector_request_id": "vector-request-id"
	}`, string(data))

	var decoded NodeMeta
	require.NoError(t, decoded.Scan(data))
	assert.Equal(t, original, decoded)
}

func TestNodeMetaInternalKeysAreNotExposed(t *testing.T) {
	node := Node{
		ID:   "node-1",
		Name: "Doc",
		Meta: NodeMeta{
			Summary: "summary",
			GitHubSync: &NodeGitHubSync{
				Repo: "owner/repo",
				Path: "docs/guide.md",
				SHA:  "abc123",
			},
			LastSummaryContentKey: "summary-content-key",
			LastSummaryRequestID:  "summary-request-id",
			LastVectorContentKey:  "vector-content-key",
			LastVectorRequestID:   "vector-request-id",
		},
	}

	metaData, err := json.Marshal(node.Meta)
	require.NoError(t, err)
	assert.JSONEq(t, `{"summary":"summary","emoji":"","content_type":""}`, string(metaData))

	nodeData, err := json.Marshal(node)
	require.NoError(t, err)
	for _, hiddenKey := range []string{
		"github_sync",
		"last_summary_content_key",
		"last_summary_request_id",
		"last_vector_content_key",
		"last_vector_request_id",
	} {
		assert.NotContains(t, string(nodeData), hiddenKey)
	}
}
