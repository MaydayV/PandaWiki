package rag

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/chaitin/panda-wiki/domain"
)

func TestEmbedTextsBatchesBy16AndValidatesDimension(t *testing.T) {
	var batchSizes []int
	s := &PGRAG{
		embeddingDim: 4,
		activeModels: map[domain.ModelType]*domain.Model{
			domain.ModelTypeEmbedding: {Model: "test-emb", Type: domain.ModelTypeEmbedding},
		},
		embedBatchFn: func(_ context.Context, _ *domain.Model, texts []string) ([][]float32, error) {
			batchSizes = append(batchSizes, len(texts))
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0, 0}
			}
			return out, nil
		},
	}

	inputs := make([]string, 35)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("chunk-%d", i)
	}
	vecs, err := s.embedTexts(context.Background(), inputs)
	require.NoError(t, err)
	assert.Len(t, vecs, 35)
	assert.Equal(t, []int{16, 16, 3}, batchSizes)
}

func TestValidateEmbeddingDimensionRejectsMismatch(t *testing.T) {
	s := &PGRAG{
		embeddingDim: 1024,
		embedBatchFn: func(_ context.Context, _ *domain.Model, texts []string) ([][]float32, error) {
			return [][]float32{make([]float32, 768)}, nil
		},
	}

	err := s.ValidateEmbeddingDimension(context.Background(), &domain.Model{
		Model: "wrong-dim-model",
		Type:  domain.ModelTypeEmbedding,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "768")
	assert.Contains(t, err.Error(), "1024")
}

func TestFuseRRFPrioritizesOverlapAndPreservesThresholdFloor(t *testing.T) {
	vec := []chunkCandidate{
		{ID: "c1", DocID: "d1", Content: "vector top", Similarity: 0.90},
		{ID: "c2", DocID: "d2", Content: "both hit", Similarity: 0.72},
		{ID: "c3", DocID: "d3", Content: "vector third", Similarity: 0.60},
	}
	kw := []chunkCandidate{
		{ID: "c2", DocID: "d2", Content: "both hit", Similarity: 0.45},
		{ID: "c4", DocID: "d4", Content: "keyword exact error code", Similarity: 0.18},
	}

	fused := fuseRRF(vec, kw, pgHybridRRFK, 10)
	require.Len(t, fused, 4)
	// c2 appears in both lists so its combined RRF score beats single-list #1 c1.
	assert.Equal(t, "c2", fused[0].ID)
	assert.Equal(t, 0.72, fused[0].Similarity)
	assert.Equal(t, "c1", fused[1].ID)
	// Keyword-only hit c4 keeps >= 0.25 similarity floor so default 0.2 threshold does not drop it.
	var c4 chunkCandidate
	for _, item := range fused {
		if item.ID == "c4" {
			c4 = item
		}
	}
	assert.GreaterOrEqual(t, c4.Similarity, 0.25)
}

func TestMergeLangCandidatesFallsBackGracefully(t *testing.T) {
	preferred := []chunkCandidate{
		{ID: "en-1", DocID: "d1", Content: "english chunk"},
	}
	fallback := []chunkCandidate{
		{ID: "en-1", DocID: "d1", Content: "duplicate"},
		{ID: "default-2", DocID: "d2", Content: "untranslated default chunk"},
	}
	merged := mergeLangCandidates(preferred, fallback, 5)
	require.Len(t, merged, 2)
	assert.Equal(t, "en-1", merged[0].ID)
	assert.Equal(t, "default-2", merged[1].ID)
}

func TestDetectQueryLanguageAndRewritePrompt(t *testing.T) {
	assert.Equal(t, "zh-CN", detectQueryLanguage("如何配置 GitHub 自动同步？"))
	assert.Equal(t, "en-US", detectQueryLanguage("How to configure hybrid search in PandaWiki?"))
	assert.Equal(t, "", detectQueryLanguage("12345"))
	assert.Contains(t, pgRewritePrompt, "preserve the exact language")
}
