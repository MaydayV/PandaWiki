package rag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"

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
	pgVectorTopK            = 30
	pgVectorRetrieveK       = 10
	pgEmbeddingBatchSize    = 16
	pgInsertChunkBatchSize  = 500
	pgHybridRRFK            = 60.0
	closedAnswerableGroupID = int64(-1)
	pgRewritePrompt         = "Rewrite the user's latest question into a standalone search query using the conversation history. Strictly preserve the exact language of the user's latest question (do not translate between Chinese and English or any other language). Output only the rewritten query with no explanation."
)

// RagChunkRow maps to the rag_chunks table; exported so transactional callers (F5) can prepare
// chunks/embeddings outside the DB transaction and commit them atomically with lease verification.
type RagChunkRow struct {
	ID        string          `gorm:"column:id;primaryKey"`
	DatasetID string          `gorm:"column:dataset_id"`
	DocID     string          `gorm:"column:doc_id"`
	Lang      string          `gorm:"column:lang;default:''"`
	Content   string          `gorm:"column:content"`
	Embedding pgvector.Vector `gorm:"column:embedding"`
	GroupIDs  pq.Int64Array   `gorm:"column:group_ids;type:int[]"`
	Tags      pq.StringArray  `gorm:"column:tags;type:text[]"`
	Seq       int             `gorm:"column:seq"`
}

func (RagChunkRow) TableName() string { return "rag_chunks" }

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
	// loadModeSettingFn allows unit tests to supply persisted model_mode without a live DB.
	loadModeSettingFn func(ctx context.Context) (*domain.ModelModeSetting, error)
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
	return s.DeleteKnowledgeBaseTx(s.db.WithContext(ctx), datasetID)
}

func (s *PGRAG) DeleteKnowledgeBaseTx(tx *gorm.DB, datasetID string) error {
	if datasetID == "" {
		return nil
	}
	return tx.Where("dataset_id = ?", datasetID).Delete(&RagChunkRow{}).Error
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
		Delete(&RagChunkRow{}).Error
}

// toPgDocumentGroupArray encodes document answerable ACL into rag_chunks.group_ids:
// - nil slice: Open/Public -> '{}' (matches every user)
// - non-nil empty slice: Closed / empty Partial -> '{-1}' (matches no user, F3)
// - positive IDs: Partial allowed groups -> '{id1,id2,...}'
func toPgDocumentGroupArray(groupIDs []int) pq.Int64Array {
	if groupIDs == nil {
		return pq.Int64Array{}
	}
	out := make(pq.Int64Array, 0, len(groupIDs))
	for _, id := range groupIDs {
		if id > 0 {
			out = append(out, int64(id))
		}
	}
	if len(out) == 0 {
		return pq.Int64Array{closedAnswerableGroupID}
	}
	return out
}

// toPgUserGroupArray encodes a querying user's auth group IDs as a non-nil array of positive IDs.
func toPgUserGroupArray(groupIDs []int) pq.Int64Array {
	out := make(pq.Int64Array, 0, len(groupIDs))
	for _, id := range groupIDs {
		if id > 0 {
			out = append(out, int64(id))
		}
	}
	return out
}

// toPgTagsArray guarantees a non-nil pq.StringArray so TEXT[] NOT NULL DEFAULT '{}' never receives SQL NULL (F1).
func toPgTagsArray(tags []string) pq.StringArray {
	out := make(pq.StringArray, len(tags))
	copy(out, tags)
	return out
}

func (s *PGRAG) UpdateDocumentGroupIDs(ctx context.Context, datasetID string, docID string, groupIds []int) error {
	groupArray := toPgDocumentGroupArray(groupIds)
	query := s.db.WithContext(ctx).Model(&RagChunkRow{})
	if strings.TrimSpace(docID) != "" {
		// doc_id 为 node_release 全局唯一 UUID：跨活跃库与重建 staging 库同步更新权限，
		// 避免切换数据集后新库仍保留旧权限（R2-F2）。
		query = query.Where("doc_id = ?", docID)
	} else {
		query = query.Where("dataset_id = ? AND doc_id = ?", datasetID, docID)
	}
	return query.Update("group_ids", groupArray).Error
}

// ApplyGroupIDsToRows 在落库短事务内按节点最新权限覆盖分片 ACL（R2-F2）。
func ApplyGroupIDsToRows(rows []RagChunkRow, groupIDs []int) {
	groupArray := toPgDocumentGroupArray(groupIDs)
	for i := range rows {
		rows[i].GroupIDs = groupArray
	}
}

type chunkDraft struct {
	lang    string
	content string
	seq     int
}

func (s *PGRAG) prepareMarkdownChunks(raw string) ([]string, error) {
	markdown := raw
	if utils.IsLikelyHTML(raw) {
		var err error
		markdown, err = s.mdConv.ConvertString(raw)
		if err != nil {
			return nil, fmt.Errorf("convert html to markdown failed: %w", err)
		}
	}
	chunks, err := SplitMarkdownChunks(markdown, s.chunkTokenLimit)
	if err != nil {
		return nil, fmt.Errorf("split markdown chunks failed: %w", err)
	}
	if len(chunks) == 0 {
		trimmed := strings.TrimSpace(markdown)
		if trimmed != "" {
			chunks = []string{trimmed}
		}
	}
	return chunks, nil
}

// PrepareUpsertRows runs HTML->MD conversion, chunking, batched embedding, and vector dimension
// validation completely outside any DB transaction.
func (s *PGRAG) PrepareUpsertRows(ctx context.Context, req *UpsertRecordsRequest) ([]RagChunkRow, error) {
	primaryLang := utils.NormalizeLanguageCode(req.Lang)
	primaryChunks, err := s.prepareMarkdownChunks(req.Content)
	if err != nil {
		return nil, err
	}

	drafts := make([]chunkDraft, 0, len(primaryChunks))
	for i, c := range primaryChunks {
		drafts = append(drafts, chunkDraft{lang: primaryLang, content: c, seq: i})
	}

	if len(req.Translations) > 0 {
		langKeys := make([]string, 0, len(req.Translations))
		for k := range req.Translations {
			langKeys = append(langKeys, k)
		}
		sort.Strings(langKeys)
		seenLang := map[string]struct{}{primaryLang: {}}
		for _, rawLang := range langKeys {
			lang := utils.NormalizeLanguageCode(rawLang)
			if lang == "" {
				continue
			}
			if _, dup := seenLang[lang]; dup {
				continue
			}
			trContent := strings.TrimSpace(req.Translations[rawLang])
			if trContent == "" {
				continue
			}
			trChunks, err := s.prepareMarkdownChunks(trContent)
			if err != nil {
				return nil, fmt.Errorf("prepare translation chunks (%s): %w", lang, err)
			}
			seenLang[lang] = struct{}{}
			for i, c := range trChunks {
				drafts = append(drafts, chunkDraft{lang: lang, content: c, seq: i})
			}
		}
	}

	if len(drafts) == 0 {
		return nil, nil
	}

	texts := make([]string, len(drafts))
	for i, d := range drafts {
		texts[i] = d.content
	}

	embeddings, err := s.embedTexts(ctx, texts)
	if err != nil {
		return nil, err
	}

	groupArray := toPgDocumentGroupArray(req.GroupIDs)
	tagArray := toPgTagsArray(req.Tags)

	rows := make([]RagChunkRow, 0, len(drafts))
	for i, d := range drafts {
		vec, err := toPgVector(embeddings[i], s.embeddingDim)
		if err != nil {
			return nil, err
		}
		rows = append(rows, RagChunkRow{
			ID:        uuid.NewString(),
			DatasetID: req.DatasetID,
			DocID:     req.DocID,
			Lang:      d.lang,
			Content:   d.content,
			Embedding: vec,
			GroupIDs:  groupArray,
			Tags:      tagArray,
			Seq:       d.seq,
		})
	}
	return rows, nil
}

// ReplaceDocChunksTx atomically deletes old chunks for docID and inserts new chunks in batches of 500 (F18).
func (s *PGRAG) ReplaceDocChunksTx(tx *gorm.DB, datasetID, docID string, rows []RagChunkRow) error {
	if err := s.DeleteRecordsTx(tx, datasetID, []string{docID}); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	if err := tx.CreateInBatches(&rows, pgInsertChunkBatchSize).Error; err != nil {
		return fmt.Errorf("insert rag chunks failed: %w", err)
	}
	return nil
}

func (s *PGRAG) UpsertRecords(ctx context.Context, req *UpsertRecordsRequest) (string, error) {
	rows, err := s.PrepareUpsertRows(ctx, req)
	if err != nil {
		return "", err
	}

	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.ReplaceDocChunksTx(tx, req.DatasetID, req.DocID, rows)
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

	preferredLang := utils.NormalizeLanguageCode(req.Lang)
	if preferredLang == "" {
		preferredLang = detectQueryLanguage(rewritten)
	}

	maxPerDoc := req.MaxChunksPerDoc
	if maxPerDoc <= 0 {
		maxPerDoc = 3
	}

	candidates, err := s.searchHybridWithLangFallback(ctx, req.DatasetID, rewritten, vec, req.GroupIDs, preferredLang, req.SimilarityThreshold, maxPerDoc, pgVectorTopK)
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
		Model(&RagChunkRow{}).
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
	model, err := s.resolveModel(ctx, domain.ModelTypeEmbedding)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return model, nil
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

func resolveAutoEndpoint(provider domain.ModelProvider, customBaseURL string) (domain.ModelProvider, string) {
	resolvedProvider := domain.ModelProviderBrandBaiZhiCloud
	defaultURL := consts.AutoModeBaseURL
	if provider == domain.ModelProviderBaiZhiCloudModelStore {
		resolvedProvider = domain.ModelProviderBaiZhiCloudModelStore
		defaultURL = consts.AutoModeModelStoreBaseURL
	}
	if custom := strings.TrimSpace(customBaseURL); custom != "" {
		return resolvedProvider, custom
	}
	return resolvedProvider, defaultURL
}

func (s *PGRAG) loadPersistedModeSetting(ctx context.Context) (*domain.ModelModeSetting, error) {
	if s.loadModeSettingFn != nil {
		return s.loadModeSettingFn(ctx)
	}
	if s.db == nil {
		return nil, nil
	}
	var setting domain.SystemSetting
	if err := s.db.WithContext(ctx).Where("key = ?", consts.SystemSettingModelMode).First(&setting).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var cfg domain.ModelModeSetting
	if err := json.Unmarshal(setting.Value, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// resolveModel 按运行态缓存 → 持久化自动模式配置（冷启动恢复，F7）→ 手动模型表顺序解析当前生效模型。
func (s *PGRAG) resolveModel(ctx context.Context, modelType domain.ModelType) (*domain.Model, error) {
	s.mu.RLock()
	active := s.activeModels[modelType]
	s.mu.RUnlock()
	if active != nil {
		cp := *active
		return &cp, nil
	}

	if modeCfg, err := s.loadPersistedModeSetting(ctx); err == nil &&
		modeCfg != nil &&
		modeCfg.Mode == consts.ModelSettingModeAuto &&
		modeCfg.AutoModeAPIKey != "" {
		modelName := consts.GetAutoModeDefaultModel(string(modelType))
		if modelType == domain.ModelTypeChat && strings.TrimSpace(modeCfg.ChatModel) != "" {
			modelName = strings.TrimSpace(modeCfg.ChatModel)
		}
		provider, baseURL := resolveAutoEndpoint(modeCfg.AutoModeProvider, modeCfg.AutoModeAPIBaseURL)
		m := &domain.Model{
			Model:    modelName,
			Type:     modelType,
			IsActive: true,
			BaseURL:  baseURL,
			APIKey:   modeCfg.AutoModeAPIKey,
			Provider: provider,
		}
		_ = s.UpsertModel(ctx, m)
		return m, nil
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
	model, err := s.resolveModel(ctx, domain.ModelTypeChat)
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

func (s *PGRAG) hybridEnabled() bool {
	if s.config == nil {
		return true
	}
	return s.config.RAG.PG.HybridSearch
}

// countEffectiveCandidates 统计同时满足相似度阈值与每文档上限（maxPerDoc）的有效候选数（R2-F17），
// 避免同一文档的 10 片弱译文看似填满配额，实则在单文档限额裁剪后仅剩 3 片却跳过了原文补召回。
func countEffectiveCandidates(candidates []chunkCandidate, threshold float64, maxPerDoc int) int {
	if maxPerDoc <= 0 {
		maxPerDoc = 3
	}
	docCount := make(map[string]int)
	valid := 0
	for _, c := range candidates {
		if threshold > 0 && c.Similarity < threshold {
			continue
		}
		if docCount[c.DocID] >= maxPerDoc {
			continue
		}
		docCount[c.DocID]++
		valid++
	}
	return valid
}

// searchHybridWithLangFallback 优先按目标语种执行混合召回（Vector + Keyword RRF），
// 当目标语种满足相似度阈值且经单文档限额去重后的有效候选不足时，优雅补召回默认语种并按质量合并，
// 避免同文档或弱译文占满名额阻塞强原文召回（F16 / R2-F17）。
func (s *PGRAG) searchHybridWithLangFallback(
	ctx context.Context,
	datasetID, query string,
	queryVec pgvector.Vector,
	groupIDs []int,
	preferredLang string,
	threshold float64,
	maxPerDoc int,
	limit int,
) ([]chunkCandidate, error) {
	if preferredLang == "" {
		primary, err := s.searchHybridForLang(ctx, datasetID, query, queryVec, groupIDs, "", true, limit)
		if err != nil {
			return nil, err
		}
		if len(primary) > 0 {
			return primary, nil
		}
		return s.searchHybridForLang(ctx, datasetID, query, queryVec, groupIDs, "", false, limit)
	}

	preferred, err := s.searchHybridForLang(ctx, datasetID, query, queryVec, groupIDs, preferredLang, true, limit)
	if err != nil {
		return nil, err
	}
	if countEffectiveCandidates(preferred, threshold, maxPerDoc) >= pgVectorRetrieveK {
		return preferred, nil
	}

	fallback, err := s.searchHybridForLang(ctx, datasetID, query, queryVec, groupIDs, "", true, limit)
	if err != nil {
		return nil, err
	}
	return combinePreferredAndFallback(preferred, fallback, threshold, maxPerDoc, limit), nil
}

func (s *PGRAG) searchHybridForLang(
	ctx context.Context,
	datasetID, query string,
	queryVec pgvector.Vector,
	groupIDs []int,
	lang string,
	filterByLang bool,
	limit int,
) ([]chunkCandidate, error) {
	vecCandidates, err := s.searchVector(ctx, datasetID, queryVec, groupIDs, lang, filterByLang, limit)
	if err != nil {
		return nil, err
	}
	if !s.hybridEnabled() {
		return vecCandidates, nil
	}
	kwCandidates, kwErr := s.searchKeyword(ctx, datasetID, query, groupIDs, lang, filterByLang, limit)
	if kwErr != nil {
		s.logger.Warn("keyword hybrid search failed, fallback to vector only", log.Error(kwErr))
		return vecCandidates, nil
	}
	if len(kwCandidates) == 0 {
		return vecCandidates, nil
	}
	return fuseRRF(vecCandidates, kwCandidates, pgHybridRRFK, limit), nil
}

func (s *PGRAG) searchVector(ctx context.Context, datasetID string, queryVec pgvector.Vector, groupIDs []int, lang string, filterByLang bool, limit int) ([]chunkCandidate, error) {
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

		userGroups := toPgUserGroupArray(groupIDs)
		var sqlText string
		var args []any
		if filterByLang {
			sqlText = `
SELECT id, doc_id, content, 1 - (embedding <=> ?) AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND lang = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
ORDER BY embedding <=> ?
LIMIT ?
`
			args = []any{queryVec, datasetID, lang, userGroups, queryVec, limit}
		} else {
			sqlText = `
SELECT id, doc_id, content, 1 - (embedding <=> ?) AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
ORDER BY embedding <=> ?
LIMIT ?
`
			args = []any{queryVec, datasetID, userGroups, queryVec, limit}
		}

		rows, err := tx.Raw(sqlText, args...).Rows()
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

// searchKeyword 执行基于 pg_trgm 的关键词召回；当 pg_trgm 未启用时通过 SAVEPOINT 优雅降级为 ILIKE 子串匹配。
func (s *PGRAG) searchKeyword(ctx context.Context, datasetID, query string, groupIDs []int, lang string, filterByLang bool, limit int) ([]chunkCandidate, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	escapedLike := "%" + escapeILIKEPattern(q) + "%"
	var candidates []chunkCandidate

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SAVEPOINT sp_pg_trgm`).Error; err != nil {
			return err
		}

		userGroups := toPgUserGroupArray(groupIDs)
		var trgmSQL string
		var trgmArgs []any
		if filterByLang {
			trgmSQL = `
SELECT id, doc_id, content, GREATEST(word_similarity(?, content), similarity(content, ?)) AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND lang = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
  AND (content ILIKE ? ESCAPE '\' OR ? <% content)
ORDER BY similarity DESC
LIMIT ?
`
			trgmArgs = []any{q, q, datasetID, lang, userGroups, escapedLike, q, limit}
		} else {
			trgmSQL = `
SELECT id, doc_id, content, GREATEST(word_similarity(?, content), similarity(content, ?)) AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
  AND (content ILIKE ? ESCAPE '\' OR ? <% content)
ORDER BY similarity DESC
LIMIT ?
`
			trgmArgs = []any{q, q, datasetID, userGroups, escapedLike, q, limit}
		}

		rows, err := tx.Raw(trgmSQL, trgmArgs...).Rows()
		if err == nil {
			defer rows.Close()
			candidates = make([]chunkCandidate, 0, limit)
			for rows.Next() {
				var item chunkCandidate
				if scanErr := rows.Scan(&item.ID, &item.DocID, &item.Content, &item.Similarity); scanErr != nil {
					return scanErr
				}
				candidates = append(candidates, item)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				return rowsErr
			}
			return tx.Exec(`RELEASE SAVEPOINT sp_pg_trgm`).Error
		}

		// pg_trgm 未安装或不可用：回滚到 SAVEPOINT 并降级为 ILIKE 精确子串匹配。
		if rbErr := tx.Exec(`ROLLBACK TO SAVEPOINT sp_pg_trgm`).Error; rbErr != nil {
			return rbErr
		}
		_ = tx.Exec(`RELEASE SAVEPOINT sp_pg_trgm`).Error

		var likeSQL string
		var likeArgs []any
		if filterByLang {
			likeSQL = `
SELECT id, doc_id, content, 0.5::float8 AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND lang = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
  AND content ILIKE ? ESCAPE '\'
LIMIT ?
`
			likeArgs = []any{datasetID, lang, userGroups, escapedLike, limit}
		} else {
			likeSQL = `
SELECT id, doc_id, content, 0.5::float8 AS similarity
FROM rag_chunks
WHERE dataset_id = ?
  AND (
    cardinality(group_ids) = 0
    OR group_ids && ?::int[]
  )
  AND content ILIKE ? ESCAPE '\'
LIMIT ?
`
			likeArgs = []any{datasetID, userGroups, escapedLike, limit}
		}

		likeRows, likeErr := tx.Raw(likeSQL, likeArgs...).Rows()
		if likeErr != nil {
			return likeErr
		}
		defer likeRows.Close()
		candidates = make([]chunkCandidate, 0, limit)
		for likeRows.Next() {
			var item chunkCandidate
			if scanErr := likeRows.Scan(&item.ID, &item.DocID, &item.Content, &item.Similarity); scanErr != nil {
				return scanErr
			}
			candidates = append(candidates, item)
		}
		return likeRows.Err()
	})
	if err != nil {
		return nil, err
	}
	return candidates, nil
}

// fuseRRF 使用 Reciprocal Rank Fusion (1 / (k + rank)) 融合向量与关键词召回列表，
// 保留可用于相似度阈值过滤的有效分值（不让 RRF 原始小分值被 0.2 阈值误杀）。
func fuseRRF(vectorCandidates, keywordCandidates []chunkCandidate, k float64, limit int) []chunkCandidate {
	if k <= 0 {
		k = pgHybridRRFK
	}
	type fusedItem struct {
		cand  chunkCandidate
		score float64
	}
	byID := make(map[string]*fusedItem, len(vectorCandidates)+len(keywordCandidates))

	for idx, c := range vectorCandidates {
		rank := float64(idx + 1)
		if entry, ok := byID[c.ID]; ok {
			entry.score += 1.0 / (k + rank)
			if c.Similarity > entry.cand.Similarity {
				entry.cand.Similarity = c.Similarity
			}
		} else {
			byID[c.ID] = &fusedItem{cand: c, score: 1.0 / (k + rank)}
		}
	}

	for idx, c := range keywordCandidates {
		rank := float64(idx + 1)
		kwSim := c.Similarity
		// 关键词命中的 trigram 分值通常低于 cosine，保底 0.25 避免无 reranker 时被 0.2 阈值过滤。
		if kwSim < 0.25 {
			kwSim = 0.25
		}
		if entry, ok := byID[c.ID]; ok {
			entry.score += 1.0 / (k + rank)
			if kwSim > entry.cand.Similarity {
				entry.cand.Similarity = kwSim
			}
		} else {
			c.Similarity = kwSim
			byID[c.ID] = &fusedItem{cand: c, score: 1.0 / (k + rank)}
		}
	}

	list := make([]*fusedItem, 0, len(byID))
	for _, item := range byID {
		list = append(list, item)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		if list[i].cand.Similarity != list[j].cand.Similarity {
			return list[i].cand.Similarity > list[j].cand.Similarity
		}
		return list[i].cand.ID < list[j].cand.ID
	})

	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	out := make([]chunkCandidate, len(list))
	for i, item := range list {
		out[i] = item.cand
	}
	return out
}

// combinePreferredAndFallback 先在单文档限额（maxPerDoc）内保留过阈值的目标语种命中，
// 再补充过阈值的默认语种命中，最后保留剩余低分候选供 reranker 兜底，
// 避免同文档多片或弱译文占满名额导致强原文被截断（F16 / R2-F17）。
func combinePreferredAndFallback(preferred, fallback []chunkCandidate, threshold float64, maxPerDoc, limit int) []chunkCandidate {
	if maxPerDoc <= 0 {
		maxPerDoc = 3
	}
	seen := make(map[string]struct{}, len(preferred)+len(fallback))
	docCount := make(map[string]int)
	out := make([]chunkCandidate, 0, len(preferred)+len(fallback))

	appendFiltered := func(items []chunkCandidate, wantAboveThreshold, enforcePerDoc bool) bool {
		for _, c := range items {
			if _, ok := seen[c.ID]; ok {
				continue
			}
			above := threshold <= 0 || c.Similarity >= threshold
			if above != wantAboveThreshold {
				continue
			}
			if enforcePerDoc && docCount[c.DocID] >= maxPerDoc {
				continue
			}
			seen[c.ID] = struct{}{}
			docCount[c.DocID]++
			out = append(out, c)
			if limit > 0 && len(out) >= limit {
				return true
			}
		}
		return false
	}

	if appendFiltered(preferred, true, true) {
		return out
	}
	if appendFiltered(fallback, true, true) {
		return out
	}
	if appendFiltered(preferred, false, false) {
		return out
	}
	_ = appendFiltered(fallback, false, false)
	return out
}

func mergeLangCandidates(preferred, fallback []chunkCandidate, limit int) []chunkCandidate {
	return combinePreferredAndFallback(preferred, fallback, 0, 3, limit)
}

func detectQueryLanguage(query string) string {
	var hasHan, hasLatin bool
	for _, r := range query {
		if unicode.Is(unicode.Han, r) {
			hasHan = true
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLatin = true
		}
	}
	if hasHan {
		return "zh-CN"
	}
	if hasLatin {
		return "en-US"
	}
	return ""
}

func escapeILIKEPattern(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

func (s *PGRAG) rerankChunks(ctx context.Context, query string, candidates []chunkCandidate) ([]chunkCandidate, error) {
	model, err := s.resolveModel(ctx, domain.ModelTypeRerank)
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
