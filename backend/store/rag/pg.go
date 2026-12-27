package rag

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	modelkitDomain "github.com/chaitin/ModelKit/v2/domain"
	modelkit "github.com/chaitin/ModelKit/v2/usecase"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/pgvector/pgvector-go"
	"github.com/samber/lo"
	"gorm.io/gorm"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	storepg "github.com/chaitin/panda-wiki/store/pg"
	"github.com/chaitin/panda-wiki/utils"
)

const (
	pgVectorTopK         = 30
	pgVectorRetrieveK    = 10
	pgEmbeddingBatchSize = 16
	pgRewritePrompt      = "根据对话历史，将用户的最新问题改写为适合知识库检索的独立查询。只输出改写后的查询，不要解释。"
)

type ragChunkRow struct {
	ID        string          `gorm:"column:id;primaryKey"`
	DatasetID string          `gorm:"column:dataset_id"`
	DocID     string          `gorm:"column:doc_id"`
	Content   string          `gorm:"column:content"`
	Embedding pgvector.Vector `gorm:"column:embedding"`
	GroupIDs  pq.Int64Array   `gorm:"column:group_ids;type:int[]"`
	Tags      pq.StringArray  `gorm:"column:tags;type:text[]"`
	Seq       int             `gorm:"column:seq"`
}

func (ragChunkRow) TableName() string { return "rag_chunks" }

type chunkCandidate struct {
	ID         string
	Content    string
	DocID      string
	Similarity float64
}

type PGRAG struct {
	db              *gorm.DB
	logger          *log.Logger
	mdConv          *converter.Converter
	models          ModelProvider
	modelkit        *modelkit.ModelKit
	config          *config.Config
	chunkTokenLimit int
	embeddingDim    int

	mu           sync.RWMutex
	activeModels map[domain.ModelType]*domain.Model
	// embedBatchFn overrides modelkit embedding calls in unit tests.
	embedBatchFn func(ctx context.Context, model *domain.Model, texts []string) ([][]float32, error)
}

func NewPGRAG(config *config.Config, logger *log.Logger, db *storepg.DB, models ModelProvider) (*PGRAG, error) {
	return &PGRAG{
		db:              db.DB,
		logger:          logger.WithModule("store.rag.pg"),
		mdConv:          NewHTML2MDConverter(),
		models:          models,
		modelkit:        modelkit.NewModelKit(logger.Logger),
		config:          config,
		chunkTokenLimit: config.RAG.PG.ChunkTokenLimit,
		embeddingDim:    config.RAG.PG.EmbeddingDim,
		activeModels:    make(map[domain.ModelType]*domain.Model),
	}, nil
}

func (s *PGRAG) CreateKnowledgeBase(ctx context.Context) (string, error) {
	return uuid.NewString(), nil
}

func (s *PGRAG) DeleteKnowledgeBase(ctx context.Context, datasetID string) error {
	return s.db.WithContext(ctx).Where("dataset_id = ?", datasetID).Delete(&ragChunkRow{}).Error
}

func (s *PGRAG) DeleteRecords(ctx context.Context, datasetID string, docIDs []string) error {
	return s.DeleteRecordsTx(s.db.WithContext(ctx), datasetID, docIDs)
}

// DeleteRecordsTx deletes chunks within the caller-supplied GORM transaction.
func (s *PGRAG) DeleteRecordsTx(tx *gorm.DB, datasetID string, docIDs []string) error {
	if len(docIDs) == 0 {
		return nil
	}
	return tx.
		Where("dataset_id = ? AND doc_id IN ?", datasetID, docIDs).
		Delete(&ragChunkRow{}).Error
}

func (s *PGRAG) UpdateDocumentGroupIDs(ctx context.Context, datasetID string, docID string, groupIds []int) error {
	groupArray := make(pq.Int64Array, len(groupIds))
	for i, id := range groupIds {
		groupArray[i] = int64(id)
	}
	return s.db.WithContext(ctx).
		Model(&ragChunkRow{}).
		Where("dataset_id = ? AND doc_id = ?", datasetID, docID).
		Update("group_ids", groupArray).Error
}

func (s *PGRAG) UpsertRecords(ctx context.Context, req *UpsertRecordsRequest) (string, error) {
	markdown := req.Content
	if utils.IsLikelyHTML(req.Content) {
		var err error
		markdown, err = s.mdConv.ConvertString(req.Content)
		if err != nil {
			return "", fmt.Errorf("convert html to markdown failed: %w", err)
		}
	}

	chunks, err := SplitMarkdownChunks(markdown, s.chunkTokenLimit)
	if err != nil {
		return "", fmt.Errorf("split markdown chunks failed: %w", err)
	}
	if len(chunks) == 0 {
		trimmed := strings.TrimSpace(markdown)
		if trimmed == "" {
			// Empty document: remove stale chunks if any.
			if err := s.DeleteRecords(ctx, req.DatasetID, []string{req.DocID}); err != nil {
				return "", err
			}
			return req.DocID, nil
		}
		chunks = []string{trimmed}
	}

	// Compute embeddings and validate dimensions outside the DB transaction so failures
	// or dimension mismatches never delete existing indexed chunks.
	embeddings, err := s.embedTexts(ctx, chunks)
	if err != nil {
		return "", err
	}

	groupArray := make(pq.Int64Array, len(req.GroupIDs))
	for i, id := range req.GroupIDs {
		groupArray[i] = int64(id)
	}
	tagArray := pq.StringArray(req.Tags)

	rows := make([]ragChunkRow, 0, len(chunks))
	for i, content := range chunks {
		vec, err := toPgVector(embeddings[i], s.embeddingDim)
		if err != nil {
			return "", err
		}
		rows = append(rows, ragChunkRow{
			ID:        uuid.NewString(),
			DatasetID: req.DatasetID,
			DocID:     req.DocID,
			Content:   content,
			Embedding: vec,
			GroupIDs:  groupArray,
			Tags:      tagArray,
			Seq:       i,
		})
	}

	// Atomically swap old chunks for new chunks in one short transaction.
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.DeleteRecordsTx(tx, req.DatasetID, []string{req.DocID}); err != nil {
			return err
		}
		if err := tx.Create(&rows).Error; err != nil {
			return fmt.Errorf("insert rag chunks failed: %w", err)
		}
		return nil
	}); err != nil {
		return "", err
	}
	return req.DocID, nil
}

func (s *PGRAG) QueryRecords(ctx context.Context, req *QueryRecordsRequest) (string, []*domain.NodeContentChunk, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return query, nil, nil
	}

	rewritten := query
	if len(req.HistoryMsgs) > 0 {
		var err error
		rewritten, err = s.rewriteQuery(ctx, req.HistoryMsgs, query)
		if err != nil {
			s.logger.Warn("rewrite query failed, fallback to original", log.Error(err))
			rewritten = query
		}
	}

	queryEmbedding, err := s.embedTexts(ctx, []string{rewritten})
	if err != nil {
		return rewritten, nil, err
	}
	vec, err := toPgVector(queryEmbedding[0], s.embeddingDim)
	if err != nil {
		return rewritten, nil, err
	}

	candidates, err := s.searchVector(ctx, req.DatasetID, vec, req.GroupIDs, pgVectorTopK)
	if err != nil {
		return rewritten, nil, err
	}
	if len(candidates) == 0 {
		return rewritten, nil, nil
	}

	reranked, err := s.rerankChunks(ctx, rewritten, candidates)
	if err != nil {
		s.logger.Warn("rerank failed, fallback to vector order", log.Error(err))
		reranked = candidates
	}

	filtered := make([]chunkCandidate, 0, len(reranked))
	for _, item := range reranked {
		if req.SimilarityThreshold > 0 && item.Similarity < req.SimilarityThreshold {
			continue
		}
		filtered = append(filtered, item)
	}

	maxPerDoc := req.MaxChunksPerDoc
	if maxPerDoc <= 0 {
		maxPerDoc = 3
	}
	docCount := make(map[string]int)
	result := make([]*domain.NodeContentChunk, 0, pgVectorRetrieveK)
	for _, item := range filtered {
		if docCount[item.DocID] >= maxPerDoc {
			continue
		}
		result = append(result, &domain.NodeContentChunk{
			ID:      item.ID,
			Content: item.Content,
			DocID:   item.DocID,
		})
		docCount[item.DocID]++
		if len(result) >= pgVectorRetrieveK {
			break
		}
	}

	return rewritten, result, nil
}

func (s *PGRAG) ListDocuments(ctx context.Context, datasetID string, documentIDs []string) ([]Document, error) {
	if len(documentIDs) == 0 {
		return nil, nil
	}
	type docAgg struct {
		DocID string
		Count int64
	}
	var rows []docAgg
	if err := s.db.WithContext(ctx).
		Model(&ragChunkRow{}).
		Select("doc_id, COUNT(*) as count").
		Where("dataset_id = ? AND doc_id IN ?", datasetID, documentIDs).
		Group("doc_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}

	countMap := lo.SliceToMap(rows, func(item docAgg) (string, int64) {
		return item.DocID, item.Count
	})

	docs := make([]Document, 0, len(documentIDs))
	for _, docID := range documentIDs {
		status := string(consts.NodeRagStatusPending)
		msg := "waiting for embedding"
		if countMap[docID] > 0 {
			status = string(consts.NodeRagStatusSucceeded)
			msg = "indexed in pgvector"
		}
		docs = append(docs, Document{
			ID:          docID,
			DatasetID:   datasetID,
			Status:      status,
			ProgressMsg: msg,
			MetaData:    DocumentMetadata{},
		})
	}
	return docs, nil
}

func (s *PGRAG) GetDefaultEmbeddingModel(ctx context.Context) (*domain.Model, error) {
	s.mu.RLock()
	active := s.activeModels[domain.ModelTypeEmbedding]
	s.mu.RUnlock()
	if active != nil {
		cp := *active
		return &cp, nil
	}
	if s.models == nil {
		return nil, nil
	}
	model, err := s.models.GetModelByType(ctx, domain.ModelTypeEmbedding)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if model == nil {
		return nil, nil
	}
	cp := *model
	return &cp, nil
}

// ValidateEmbeddingDimension probes the target embedding model with a single short text
// and verifies the returned vector dimension matches the rag_chunks vector column.
func (s *PGRAG) ValidateEmbeddingDimension(ctx context.Context, model *domain.Model) error {
	if model == nil {
		return fmt.Errorf("embedding model is nil")
	}
	if s.embeddingDim <= 0 {
		return nil
	}
	vecs, err := s.embedTextsWithModel(ctx, model, []string{"dimension check"})
	if err != nil {
		return fmt.Errorf("probe embedding model failed: %w", err)
	}
	if len(vecs) != 1 {
		return fmt.Errorf("embedding probe returned %d vectors, want 1", len(vecs))
	}
	if _, err := toPgVector(vecs[0], s.embeddingDim); err != nil {
		return err
	}
	return nil
}

func (s *PGRAG) GetModelList(ctx context.Context) ([]*domain.Model, error) {
	return nil, nil
}

func (s *PGRAG) AddModel(ctx context.Context, model *domain.Model) (string, error) {
	if model == nil {
		return "", nil
	}
	if err := s.UpsertModel(ctx, model); err != nil {
		return "", err
	}
	return model.ID, nil
}

func (s *PGRAG) UpdateModel(ctx context.Context, model *domain.Model) error {
	return s.UpsertModel(ctx, model)
}

func (s *PGRAG) UpsertModel(ctx context.Context, model *domain.Model) error {
	if model == nil {
		return nil
	}
	cp := *model
	s.mu.Lock()
	if s.activeModels == nil {
		s.activeModels = make(map[domain.ModelType]*domain.Model)
	}
	s.activeModels[model.Type] = &cp
	s.mu.Unlock()
	return nil
}

func (s *PGRAG) DeleteModel(ctx context.Context, model *domain.Model) error {
	if model == nil {
		return nil
	}
	s.mu.Lock()
	delete(s.activeModels, model.Type)
	s.mu.Unlock()
	return nil
}

func (s *PGRAG) resolveModel(ctx context.Context, modelType domain.ModelType) (*domain.Model, error) {
	s.mu.RLock()
	active := s.activeModels[modelType]
	s.mu.RUnlock()
	if active != nil {
		cp := *active
		return &cp, nil
	}
	if s.models == nil {
		return nil, fmt.Errorf("model provider is not configured")
	}
	if modelType == domain.ModelTypeChat {
		return s.models.GetChatModel(ctx)
	}
	return s.models.GetModelByType(ctx, modelType)
}

func (s *PGRAG) embedTexts(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	model, err := s.resolveModel(ctx, domain.ModelTypeEmbedding)
	if err != nil {
		return nil, fmt.Errorf("get embedding model failed: %w", err)
	}
	return s.embedTextsWithModel(ctx, model, texts)
}

func (s *PGRAG) embedTextsWithModel(ctx context.Context, model *domain.Model, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, 0, len(texts))

	if s.embedBatchFn != nil {
		for start := 0; start < len(texts); start += pgEmbeddingBatchSize {
			end := start + pgEmbeddingBatchSize
			if end > len(texts) {
				end = len(texts)
			}
			batch := texts[start:end]
			vecs, err := s.embedBatchFn(ctx, model, batch)
			if err != nil {
				return nil, fmt.Errorf("embed texts failed: %w", err)
			}
			if len(vecs) != len(batch) {
				return nil, fmt.Errorf("embedding count mismatch: got %d want %d", len(vecs), len(batch))
			}
			for _, v := range vecs {
				if s.embeddingDim > 0 && len(v) != s.embeddingDim {
					return nil, fmt.Errorf("embedding dimension mismatch: got %d want %d", len(v), s.embeddingDim)
				}
			}
			out = append(out, vecs...)
		}
		return out, nil
	}

	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return nil, err
	}
	embedder, err := s.modelkit.GetEmbedder(ctx, modelkitModel)
	if err != nil {
		return nil, fmt.Errorf("get embedder failed: %w", err)
	}

	for start := 0; start < len(texts); start += pgEmbeddingBatchSize {
		end := start + pgEmbeddingBatchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := texts[start:end]
		resp, err := s.modelkit.UseEmbedder(ctx, embedder, batch)
		if err != nil {
			return nil, fmt.Errorf("embed texts failed: %w", err)
		}
		if len(resp.Embeddings) != len(batch) {
			return nil, fmt.Errorf("embedding count mismatch: got %d want %d", len(resp.Embeddings), len(batch))
		}
		for _, item := range resp.Embeddings {
			if s.embeddingDim > 0 && len(item.Embedding) != s.embeddingDim {
				return nil, fmt.Errorf("embedding dimension mismatch: got %d want %d", len(item.Embedding), s.embeddingDim)
			}
			vec := make([]float32, len(item.Embedding))
			for j, v := range item.Embedding {
				vec[j] = float32(v)
			}
			out = append(out, vec)
		}
	}
	return out, nil
}

func (s *PGRAG) rewriteQuery(ctx context.Context, history []*schema.Message, query string) (string, error) {
	model, err := s.models.GetChatModel(ctx)
	if err != nil {
		return query, err
	}
	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return query, err
	}
	chatModel, err := s.modelkit.GetChatModel(ctx, modelkitModel)
	if err != nil {
		return query, err
	}

	msgs := []*schema.Message{schema.SystemMessage(pgRewritePrompt)}
	for _, item := range history {
		switch item.Role {
		case schema.User, schema.Assistant:
			msgs = append(msgs, item)
		}
	}
	msgs = append(msgs, schema.UserMessage(query))

	resp, err := chatModel.Generate(ctx, msgs)
	if err != nil {
		return query, err
	}
	rewritten := strings.TrimSpace(resp.Content)
	if rewritten == "" {
		return query, nil
	}
	return rewritten, nil
}

func (s *PGRAG) searchVector(ctx context.Context, datasetID string, queryVec pgvector.Vector, groupIDs []int, limit int) ([]chunkCandidate, error) {
	var candidates []chunkCandidate
	// 必须在事务内执行：SET LOCAL 只作用于当前事务，连接池回收后不影响其他查询
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// dataset/group 过滤条件无法下推 HNSW 索引（pgvector 后过滤），
		// 默认 ef_search=40 在多知识库混存时会"欠返回"甚至返回 0 条。
		// iterative_scan=relaxed_order 允许索引扫描补足 LIMIT；参数在
		// pgvector <0.8 不存在，用 SAVEPOINT 隔离失败防止污染整个 PG 事务。
		for _, stmt := range []string{
			`SET LOCAL hnsw.iterative_scan = 'relaxed_order'`,
			`SET LOCAL hnsw.ef_search = 100`,
		} {
			if err := tx.Exec(`SAVEPOINT sp_hnsw_tuning`).Error; err != nil {
				return err
			}
			if err := tx.Exec(stmt).Error; err != nil {
				if rbErr := tx.Exec(`ROLLBACK TO SAVEPOINT sp_hnsw_tuning`).Error; rbErr != nil {
					return rbErr
				}
				_ = tx.Exec(`RELEASE SAVEPOINT sp_hnsw_tuning`).Error
				s.logger.Warn("pgvector hnsw tuning unavailable, using defaults", log.Error(err))
				continue
			}
			if err := tx.Exec(`RELEASE SAVEPOINT sp_hnsw_tuning`).Error; err != nil {
				return err
			}
		}

		rows, err := tx.Raw(`
SELECT id, doc_id, content, 1 - (embedding <=> ?) AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND (
    cardinality(group_ids) = 0
    OR cardinality(?::int[]) = 0
    OR group_ids && ?::int[]
  )
ORDER BY embedding <=> ?
LIMIT ?
`, queryVec, datasetID, pq.Array(groupIDs), pq.Array(groupIDs), queryVec, limit).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()

		candidates = make([]chunkCandidate, 0, limit)
		for rows.Next() {
			var item chunkCandidate
			if err := rows.Scan(&item.ID, &item.DocID, &item.Content, &item.Similarity); err != nil {
				return err
			}
			candidates = append(candidates, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return candidates, nil
}

func (s *PGRAG) rerankChunks(ctx context.Context, query string, candidates []chunkCandidate) ([]chunkCandidate, error) {
	model, err := s.models.GetModelByType(ctx, domain.ModelTypeRerank)
	if err != nil {
		return candidates, err
	}
	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return candidates, err
	}
	reranker, err := s.modelkit.GetReranker(ctx, modelkitModel)
	if err != nil {
		return candidates, err
	}

	documents := lo.Map(candidates, func(item chunkCandidate, _ int) string {
		return item.Content
	})
	resp, err := reranker.Rerank(ctx, modelkitDomain.RerankRequest{
		Query:           query,
		Documents:       documents,
		ReturnDocuments: false,
	})
	if err != nil {
		return candidates, err
	}

	reranked := make([]chunkCandidate, 0, len(resp.Results))
	for _, result := range resp.Results {
		if result.Index < 0 || result.Index >= len(candidates) {
			continue
		}
		item := candidates[result.Index]
		item.Similarity = result.RelevanceScore
		reranked = append(reranked, item)
	}
	if len(reranked) == 0 {
		return candidates, nil
	}
	return reranked, nil
}

func toPgVector(values []float32, dim int) (pgvector.Vector, error) {
	if len(values) == 0 {
		return pgvector.Vector{}, fmt.Errorf("empty embedding vector")
	}
	if dim > 0 && len(values) != dim {
		return pgvector.Vector{}, fmt.Errorf("embedding dimension mismatch: got %d want %d", len(values), dim)
	}
	float64s := make([]float32, len(values))
	copy(float64s, values)
	norm := float32(0)
	for _, v := range float64s {
		norm += v * v
	}
	if norm > 0 {
		norm = float32(1 / math.Sqrt(float64(norm)))
		for i := range float64s {
			float64s[i] *= norm
		}
	}
	return pgvector.NewVector(float64s), nil
}
