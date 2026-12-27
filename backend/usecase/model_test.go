package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	modelkitDomain "github.com/chaitin/ModelKit/v2/domain"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/store/rag"
)

type fakeModelRepo struct {
	models map[domain.ModelType]*domain.Model
	byID   map[string]*domain.Model
}

func (f *fakeModelRepo) Create(_ context.Context, model *domain.Model) error {
	cp := *model
	f.models[model.Type] = &cp
	f.byID[model.ID] = &cp
	return nil
}

func (f *fakeModelRepo) GetList(_ context.Context) ([]*domain.ModelListItem, error) { return nil, nil }

func (f *fakeModelRepo) Update(_ context.Context, req *domain.UpdateModelReq) error {
	m := f.byID[req.ID]
	if m == nil {
		m = &domain.Model{ID: req.ID}
		f.byID[req.ID] = m
	}
	m.Provider = req.Provider
	m.Model = req.Model
	m.BaseURL = req.BaseURL
	m.APIKey = req.APIKey
	m.APIVersion = req.APIVersion
	m.Type = req.Type
	if req.IsActive != nil {
		m.IsActive = *req.IsActive
	}
	f.models[req.Type] = m
	return nil
}

func (f *fakeModelRepo) Updates(_ context.Context, modelID string, updateMap map[string]interface{}) error {
	if m, ok := f.byID[modelID]; ok {
		if active, ok := updateMap["is_active"].(bool); ok {
			m.IsActive = active
		}
	}
	return nil
}

func (f *fakeModelRepo) GetChatModel(ctx context.Context) (*domain.Model, error) {
	return f.GetModelByType(ctx, domain.ModelTypeChat)
}

func (f *fakeModelRepo) GetModelByType(_ context.Context, modelType domain.ModelType) (*domain.Model, error) {
	if m, ok := f.models[modelType]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeModelRepo) GetModelByID(_ context.Context, modelID string) (*domain.Model, error) {
	if m, ok := f.byID[modelID]; ok {
		cp := *m
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeModelRepo) UpdateUsage(_ context.Context, _ string, _ *schema.TokenUsage) error {
	return nil
}

type fakeSystemSettingRepo struct {
	raw []byte
}

func (f *fakeSystemSettingRepo) GetSystemSetting(_ context.Context, _ consts.SystemSettingKey) (*domain.SystemSetting, error) {
	return &domain.SystemSetting{Key: consts.SystemSettingModelMode, Value: f.raw}, nil
}

func (f *fakeSystemSettingRepo) UpdateSystemSetting(_ context.Context, _, value string) error {
	f.raw = []byte(value)
	return nil
}

type fakeKBStore struct {
	kbs         []*domain.KnowledgeBaseListItem
	updatedPair map[string]string
}

func (f *fakeKBStore) GetKnowledgeBaseList(_ context.Context) ([]*domain.KnowledgeBaseListItem, error) {
	return f.kbs, nil
}

func (f *fakeKBStore) UpdateDatasetID(_ context.Context, kbID, datasetID string) error {
	if f.updatedPair == nil {
		f.updatedPair = make(map[string]string)
	}
	f.updatedPair[kbID] = datasetID
	for _, kb := range f.kbs {
		if kb.ID == kbID {
			kb.DatasetID = datasetID
		}
	}
	return nil
}

type fakeNodeCursorStore struct {
	releases []*domain.NodeRelease
}

func (f *fakeNodeCursorStore) TraverseNodesByCursor(_ context.Context, cb func(*domain.NodeRelease) error) error {
	for _, r := range f.releases {
		if err := cb(r); err != nil {
			return err
		}
	}
	return nil
}

type fakeRAGPublisher struct {
	published []*domain.NodeReleaseVectorRequest
	failNext  bool
}

func (f *fakeRAGPublisher) AsyncUpdateNodeReleaseVector(_ context.Context, reqs []*domain.NodeReleaseVectorRequest) error {
	if f.failNext {
		f.failNext = false
		return errors.New("transient enqueue error")
	}
	f.published = append(f.published, reqs...)
	return nil
}

type fakeRAGStore struct {
	defaultEmbedding *domain.Model
	upsertedModels   map[domain.ModelType]*domain.Model
	validateErr      error
	createdDatasets  int
	deletedDatasets  []string
}

func (f *fakeRAGStore) CreateKnowledgeBase(_ context.Context) (string, error) {
	f.createdDatasets++
	return "ds-new", nil
}
func (f *fakeRAGStore) UpsertRecords(_ context.Context, _ *rag.UpsertRecordsRequest) (string, error) {
	return "", nil
}
func (f *fakeRAGStore) QueryRecords(_ context.Context, _ *rag.QueryRecordsRequest) (string, []*domain.NodeContentChunk, error) {
	return "", nil, nil
}
func (f *fakeRAGStore) DeleteRecords(_ context.Context, _ string, _ []string) error { return nil }
func (f *fakeRAGStore) DeleteKnowledgeBase(_ context.Context, datasetID string) error {
	f.deletedDatasets = append(f.deletedDatasets, datasetID)
	return nil
}
func (f *fakeRAGStore) UpdateDocumentGroupIDs(_ context.Context, _, _ string, _ []int) error {
	return nil
}
func (f *fakeRAGStore) ListDocuments(_ context.Context, _ string, _ []string) ([]rag.Document, error) {
	return nil, nil
}
func (f *fakeRAGStore) GetDefaultEmbeddingModel(_ context.Context) (*domain.Model, error) {
	return f.defaultEmbedding, nil
}
func (f *fakeRAGStore) GetModelList(_ context.Context) ([]*domain.Model, error) { return nil, nil }
func (f *fakeRAGStore) AddModel(_ context.Context, m *domain.Model) (string, error) {
	return m.ID, nil
}
func (f *fakeRAGStore) UpdateModel(_ context.Context, _ *domain.Model) error { return nil }
func (f *fakeRAGStore) UpsertModel(_ context.Context, m *domain.Model) error {
	if f.upsertedModels == nil {
		f.upsertedModels = make(map[domain.ModelType]*domain.Model)
	}
	cp := *m
	f.upsertedModels[m.Type] = &cp
	if m.Type == domain.ModelTypeEmbedding {
		f.defaultEmbedding = &cp
	}
	return nil
}
func (f *fakeRAGStore) DeleteModel(_ context.Context, _ *domain.Model) error { return nil }
func (f *fakeRAGStore) ValidateEmbeddingDimension(_ context.Context, _ *domain.Model) error {
	return f.validateErr
}

func newTestModelUsecase(setting storedModelSetting, ragStore *fakeRAGStore) (*ModelUsecase, *fakeSystemSettingRepo, *fakeRAGPublisher, *fakeModelRepo) {
	raw, _ := json.Marshal(setting)
	settingRepo := &fakeSystemSettingRepo{raw: raw}
	pub := &fakeRAGPublisher{}
	modelRepo := &fakeModelRepo{
		models: map[domain.ModelType]*domain.Model{
			domain.ModelTypeChat:      {ID: "m-chat", Type: domain.ModelTypeChat, Model: "chat-1", Provider: "openai", BaseURL: "https://api.example.com", IsActive: true},
			domain.ModelTypeEmbedding: {ID: "m-emb", Type: domain.ModelTypeEmbedding, Model: "bge-m3", Provider: "openai", BaseURL: "https://api.example.com", IsActive: true},
			domain.ModelTypeRerank:    {ID: "m-rr", Type: domain.ModelTypeRerank, Model: "rerank-1", Provider: "openai", BaseURL: "https://api.example.com", IsActive: true},
			domain.ModelTypeAnalysis:  {ID: "m-ana", Type: domain.ModelTypeAnalysis, Model: "ana-1", Provider: "openai", BaseURL: "https://api.example.com", IsActive: true},
		},
		byID: map[string]*domain.Model{},
	}
	for _, m := range modelRepo.models {
		modelRepo.byID[m.ID] = m
	}

	u := &ModelUsecase{
		modelRepo:         modelRepo,
		logger:            log.NewLogger(&config.Config{}),
		nodeRepo:          &fakeNodeCursorStore{releases: []*domain.NodeRelease{{ID: "nr-1", KBID: "kb-1"}}},
		ragRepo:           pub,
		ragStore:          ragStore,
		kbRepo:            &fakeKBStore{kbs: []*domain.KnowledgeBaseListItem{{ID: "kb-1", DatasetID: "ds-old"}}},
		systemSettingRepo: settingRepo,
		checkModelFn: func(_ context.Context, _ *modelkitDomain.CheckModelReq) (*modelkitDomain.CheckModelResp, error) {
			return &modelkitDomain.CheckModelResp{}, nil
		},
	}
	return u, settingRepo, pub, modelRepo
}

func TestSwitchModeDoesNotRebuildWhenEmbeddingUnchanged(t *testing.T) {
	ragStore := &fakeRAGStore{
		defaultEmbedding: &domain.Model{
			Model:    consts.GetAutoModeDefaultModel(string(domain.ModelTypeEmbedding)),
			Provider: domain.ModelProviderBaiZhiCloudModelStore,
			BaseURL:  consts.AutoModeModelStoreBaseURL,
			Type:     domain.ModelTypeEmbedding,
		},
	}
	u, _, pub, _ := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{
			Mode:             consts.ModelSettingModeAuto,
			AutoModeAPIKey:   "old-key",
			AutoModeProvider: domain.ModelProviderBaiZhiCloudModelStore,
			ChatModel:        "deepseek-v4-flash",
		},
		ActiveEmbedding: embeddingIdentityFromModel(ragStore.defaultEmbedding),
	}, ragStore)

	// Switching chat model and rotating API key must NOT delete datasets or trigger rebuild.
	err := u.SwitchMode(context.Background(), &domain.SwitchModeReq{
		Mode:             string(consts.ModelSettingModeAuto),
		AutoModeAPIKey:   "new-key",
		AutoModeProvider: domain.ModelProviderBaiZhiCloudModelStore,
		ChatModel:        "qwen3.5-flash",
	})
	require.NoError(t, err)
	assert.Empty(t, ragStore.deletedDatasets)
	assert.Empty(t, pub.published)
}

func TestUpdateEmbeddingRejectsDimensionMismatchWithoutDeletingDatasets(t *testing.T) {
	ragStore := &fakeRAGStore{
		validateErr: errors.New("embedding dimension mismatch: got 1536 want 1024"),
	}
	u, settingRepo, pub, modelRepo := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{Mode: consts.ModelSettingModeManual},
		ActiveEmbedding: &embeddingIdentity{
			Model:    "bge-m3",
			Provider: "openai",
			BaseURL:  "https://api.example.com",
		},
	}, ragStore)

	err := u.Update(context.Background(), &domain.UpdateModelReq{
		ID: "m-emb",
		BaseModelInfo: domain.BaseModelInfo{
			Provider: "openai",
			Model:    "text-embedding-3-small",
			BaseURL:  "https://api.example.com",
			Type:     domain.ModelTypeEmbedding,
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1536")
	assert.Empty(t, ragStore.deletedDatasets)
	assert.Empty(t, pub.published)
	// F8: modelRepo must NOT be mutated when dimension validation fails.
	assert.Equal(t, "bge-m3", modelRepo.byID["m-emb"].Model)

	var persisted storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &persisted))
	assert.Nil(t, persisted.Rebuild)
}

func TestEmbeddingRebuildPersistsAndResumesWithSameRequestID(t *testing.T) {
	ragStore := &fakeRAGStore{}
	u, settingRepo, pub, _ := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{Mode: consts.ModelSettingModeManual},
		ActiveEmbedding: &embeddingIdentity{
			Model:    "bge-m3",
			Provider: "openai",
			BaseURL:  "https://api.example.com",
		},
	}, ragStore)

	// Simulate crash/failure during publish after staging datasets were created.
	pub.failNext = true
	err := u.Update(context.Background(), &domain.UpdateModelReq{
		ID: "m-emb",
		BaseModelInfo: domain.BaseModelInfo{
			Provider: "openai",
			Model:    "bge-large-zh-v1.5",
			BaseURL:  "https://api.example.com",
			Type:     domain.ModelTypeEmbedding,
		},
	})
	require.Error(t, err)
	assert.Equal(t, 1, ragStore.createdDatasets)
	// F6: old dataset must NOT be deleted before rebuild finishes.
	assert.Empty(t, ragStore.deletedDatasets)

	var mid storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &mid))
	require.NotNil(t, mid.Rebuild)
	assert.True(t, mid.Rebuild.DatasetsReady)
	firstRequestID := mid.Rebuild.RequestID
	require.NotEmpty(t, firstRequestID)

	// Retry saving mode/model: must resume without recreating staging datasets and reuse the exact RequestID.
	err = u.SwitchMode(context.Background(), &domain.SwitchModeReq{
		Mode: string(consts.ModelSettingModeManual),
	})
	require.NoError(t, err)
	assert.Equal(t, 1, ragStore.createdDatasets)
	require.Len(t, pub.published, 2)
	assert.Equal(t, "upsert", pub.published[0].Action)
	assert.Equal(t, "ds-new", pub.published[0].DatasetID)
	assert.Equal(t, firstRequestID, pub.published[0].RequestID)
	assert.Equal(t, "switch_dataset", pub.published[1].Action)
	assert.Equal(t, "ds-old", pub.published[1].OldDatasetID)
	assert.Equal(t, firstRequestID, pub.published[1].RequestID)

	// R2-F6: Rebuild stays persisted (Enqueued=true) until switch_dataset actually commits for all KBs.
	var enqueued storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &enqueued))
	require.NotNil(t, enqueued.Rebuild)
	assert.True(t, enqueued.Rebuild.Enqueued)
	assert.Equal(t, firstRequestID, enqueued.Rebuild.RequestID)
	assert.Equal(t, "bge-m3", enqueued.ActiveEmbedding.Model)

	// Generation check accepts active generation and rejects stale ones.
	valid, err := u.ValidateEmbeddingRebuildGeneration(context.Background(), firstRequestID, "kb-1", "ds-new")
	require.NoError(t, err)
	assert.True(t, valid)
	stale, err := u.ValidateEmbeddingRebuildGeneration(context.Background(), "old-req-id", "kb-1", "ds-new")
	require.NoError(t, err)
	assert.False(t, stale)

	// Completing switch_dataset for kb-1 finalizes ActiveEmbedding and clears Rebuild.
	require.NoError(t, u.CompleteEmbeddingRebuildForKB(context.Background(), firstRequestID, "kb-1"))

	var after storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &after))
	assert.Nil(t, after.Rebuild)
	require.NotNil(t, after.ActiveEmbedding)
	assert.Equal(t, "bge-large-zh-v1.5", after.ActiveEmbedding.Model)
}

func TestSwitchModeRejectsWrongDimensionWithoutPersistingMode(t *testing.T) {
	ragStore := &fakeRAGStore{
		validateErr: errors.New("embedding dimension mismatch: got 768 want 1024"),
	}
	u, settingRepo, pub, _ := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{
			Mode:           consts.ModelSettingModeAuto,
			AutoModeAPIKey: "auto-key",
		},
		ActiveEmbedding: &embeddingIdentity{
			Model:    consts.GetAutoModeDefaultModel(string(domain.ModelTypeEmbedding)),
			Provider: domain.ModelProviderBrandBaiZhiCloud,
			BaseURL:  consts.AutoModeBaseURL,
		},
	}, ragStore)

	// Switching from auto to manual with wrong-dimension embedding must fail BEFORE persisting manual mode (R2-F5).
	err := u.SwitchMode(context.Background(), &domain.SwitchModeReq{
		Mode: string(consts.ModelSettingModeManual),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "768")
	assert.Empty(t, pub.published)

	var persisted storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &persisted))
	assert.Equal(t, consts.ModelSettingModeAuto, persisted.Mode)
}

func TestRecoverPendingRebuildPreservesCustomChatModel(t *testing.T) {
	ragStore := &fakeRAGStore{}
	autoEmb := &embeddingIdentity{
		Model:    consts.GetAutoModeDefaultModel(string(domain.ModelTypeEmbedding)),
		Provider: domain.ModelProviderBaiZhiCloudModelStore,
		BaseURL:  consts.AutoModeModelStoreBaseURL,
	}
	u, _, _, _ := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{
			Mode:             consts.ModelSettingModeAuto,
			AutoModeAPIKey:   "auto-key",
			AutoModeProvider: domain.ModelProviderBaiZhiCloudModelStore,
			ChatModel:        "qwen3.5-custom-rewrite",
		},
		ActiveEmbedding: autoEmb,
	}, ragStore)

	require.NoError(t, u.RecoverPendingRebuild(context.Background()))
	require.NotNil(t, ragStore.upsertedModels[domain.ModelTypeChat])
	assert.Equal(t, "qwen3.5-custom-rewrite", ragStore.upsertedModels[domain.ModelTypeChat].Model)
}

func TestEmbeddingRebuildSwitchBackToOldModelIssuesFreshRequestID(t *testing.T) {
	ragStore := &fakeRAGStore{}
	u, settingRepo, pub, _ := newTestModelUsecase(storedModelSetting{
		ModelModeSetting: domain.ModelModeSetting{Mode: consts.ModelSettingModeManual},
		ActiveEmbedding: &embeddingIdentity{
			Model:    "bge-m3",
			Provider: "openai",
			BaseURL:  "https://api.example.com",
		},
	}, ragStore)

	// Start A -> B, fail during publish after staging B's dataset.
	pub.failNext = true
	err := u.Update(context.Background(), &domain.UpdateModelReq{
		ID: "m-emb",
		BaseModelInfo: domain.BaseModelInfo{
			Provider: "openai",
			Model:    "bge-large-zh-v1.5",
			BaseURL:  "https://api.example.com",
			Type:     domain.ModelTypeEmbedding,
		},
	})
	require.Error(t, err)

	var mid storedModelSetting
	require.NoError(t, json.Unmarshal(settingRepo.raw, &mid))
	require.NotNil(t, mid.Rebuild)
	requestIDForB := mid.Rebuild.RequestID

	// Now switch back to A (bge-m3): MUST NOT reuse B's RequestID (F9).
	err = u.Update(context.Background(), &domain.UpdateModelReq{
		ID: "m-emb",
		BaseModelInfo: domain.BaseModelInfo{
			Provider: "openai",
			Model:    "bge-m3",
			BaseURL:  "https://api.example.com",
			Type:     domain.ModelTypeEmbedding,
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, pub.published)
	assert.NotEqual(t, requestIDForB, pub.published[0].RequestID)
}
