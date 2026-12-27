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
