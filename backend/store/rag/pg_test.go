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

func TestToPgTagsArrayNeverNil(t *testing.T) {
	arr := toPgTagsArray(nil)
	val, err := arr.Value()
	require.NoError(t, err)
	assert.Equal(t, "{}", val)
}

func TestToPgGroupArraysDistinguishOpenClosedAndPartialACL(t *testing.T) {
	// nil = Open/Public -> '{}'
	openArr := toPgDocumentGroupArray(nil)
	openVal, err := openArr.Value()
	require.NoError(t, err)
	assert.Equal(t, "{}", openVal)

	// non-nil empty = Closed / empty Partial -> '{-1}'
	closedArr := toPgDocumentGroupArray([]int{})
	closedVal, err := closedArr.Value()
	require.NoError(t, err)
	assert.Equal(t, "{-1}", closedVal)

	// specific groups -> '{2,5}'
	partialArr := toPgDocumentGroupArray([]int{2, -1, 5})
	partialVal, err := partialArr.Value()
	require.NoError(t, err)
	assert.Equal(t, "{2,5}", partialVal)

	// user groups: strip negative/sentinel IDs and never nil
	userEmpty := toPgUserGroupArray(nil)
	userEmptyVal, err := userEmpty.Value()
	require.NoError(t, err)
	assert.Equal(t, "{}", userEmptyVal)

	userSpoof := toPgUserGroupArray([]int{-1, 0, 7})
	userSpoofVal, err := userSpoof.Value()
	require.NoError(t, err)
	assert.Equal(t, "{7}", userSpoofVal)
}

func TestCombinePreferredAndFallbackRescuesStrongDefaultOverWeakTranslations(t *testing.T) {
	weakTranslated := make([]chunkCandidate, 10)
	for i := range weakTranslated {
		weakTranslated[i] = chunkCandidate{
			ID:         fmt.Sprintf("weak-tr-%d", i),
			DocID:      fmt.Sprintf("doc-tr-%d", i),
			Content:    "weak translation",
			Similarity: 0.12,
		}
	}
	strongDefault := []chunkCandidate{
		{ID: "strong-src", DocID: "doc-src", Content: "exact source match", Similarity: 0.85},
	}

	merged := combinePreferredAndFallback(weakTranslated, strongDefault, 0.2, 3, 10)
	require.NotEmpty(t, merged)
	assert.Equal(t, "strong-src", merged[0].ID)
}

func TestPerDocCapTriggersFallbackAndRescuesStrongSourceOverSameDocTranslations(t *testing.T) {
	sameDocTranslated := make([]chunkCandidate, 10)
	for i := range sameDocTranslated {
		sameDocTranslated[i] = chunkCandidate{
			ID:         fmt.Sprintf("same-doc-tr-%d", i),
			DocID:      "doc-same",
			Content:    "same doc translation chunk",
			Similarity: 0.35,
		}
	}
	strongDefault := []chunkCandidate{
		{ID: "strong-src", DocID: "doc-src", Content: "exact source match", Similarity: 0.92},
	}

	// 10 chunks from 1 doc collapse to 3 under maxPerDoc=3, which is < pgVectorRetrieveK(10) -> must fallback.
	assert.Equal(t, 3, countEffectiveCandidates(sameDocTranslated, 0.2, 3))

	merged := combinePreferredAndFallback(sameDocTranslated, strongDefault, 0.2, 3, 10)
	var foundStrong bool
	for _, c := range merged {
		if c.ID == "strong-src" {
			foundStrong = true
			break
		}
	}
	assert.True(t, foundStrong, "strong source chunk must be included after per-doc cap on same-doc translations")
}

type stubManualModelProvider struct {
	manualEmbedding *domain.Model
	manualRerank    *domain.Model
}

func (s *stubManualModelProvider) GetModelByType(_ context.Context, modelType domain.ModelType) (*domain.Model, error) {
	if modelType == domain.ModelTypeEmbedding {
		return s.manualEmbedding, nil
	}
	return s.manualRerank, nil
}

func (s *stubManualModelProvider) GetChatModel(_ context.Context) (*domain.Model, error) {
	return nil, nil
}

func TestPGRAGColdStartRestoresAutoModeModels(t *testing.T) {
	s := &PGRAG{
		activeModels: map[domain.ModelType]*domain.Model{},
		models: &stubManualModelProvider{
			manualEmbedding: &domain.Model{Model: "manual-emb", Provider: "openai"},
			manualRerank:    &domain.Model{Model: "manual-rerank", Provider: "openai"},
		},
		loadModeSettingFn: func(_ context.Context) (*domain.ModelModeSetting, error) {
			return &domain.ModelModeSetting{
				Mode:               "auto",
				AutoModeAPIKey:     "sk-auto",
				AutoModeProvider:   domain.ModelProviderBaiZhiCloudModelStore,
				AutoModeAPIBaseURL: "https://custom.auto/v1",
			}, nil
		},
	}

	emb, err := s.resolveModel(context.Background(), domain.ModelTypeEmbedding)
	require.NoError(t, err)
	assert.Equal(t, "sk-auto", emb.APIKey)
	assert.Equal(t, "https://custom.auto/v1", emb.BaseURL)
	assert.NotEqual(t, "manual-emb", emb.Model)

	rr, err := s.resolveModel(context.Background(), domain.ModelTypeRerank)
	require.NoError(t, err)
	assert.Equal(t, "sk-auto", rr.APIKey)
	assert.NotEqual(t, "manual-rerank", rr.Model)
}
