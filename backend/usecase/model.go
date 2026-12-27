package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"gorm.io/gorm"

	modelkitDomain "github.com/chaitin/ModelKit/v2/domain"
	modelkit "github.com/chaitin/ModelKit/v2/usecase"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/repo/mq"
	"github.com/chaitin/panda-wiki/repo/pg"
	"github.com/chaitin/panda-wiki/store/rag"
)

// storedModelSetting 仅存储在 system_settings 中，不改变 mode-setting API 接口结构。
type storedModelSetting struct {
	domain.ModelModeSetting
	ActiveEmbedding *embeddingIdentity `json:"active_embedding,omitempty"`
	Rebuild         *embeddingRebuild  `json:"embedding_rebuild,omitempty"`
}

type embeddingIdentity struct {
	Model      string               `json:"model"`
	Provider   domain.ModelProvider `json:"provider"`
	BaseURL    string               `json:"base_url"`
	APIVersion string               `json:"api_version,omitempty"`
}

type embeddingRebuild struct {
	RequestID     string             `json:"request_id"`
	DatasetsReady bool               `json:"datasets_ready"`
	Target        *embeddingIdentity `json:"target,omitempty"`
}

type modelRepoStore interface {
	Create(ctx context.Context, model *domain.Model) error
	GetList(ctx context.Context) ([]*domain.ModelListItem, error)
	Update(ctx context.Context, req *domain.UpdateModelReq) error
	Updates(ctx context.Context, modelID string, updateMap map[string]interface{}) error
	GetChatModel(ctx context.Context) (*domain.Model, error)
	GetModelByType(ctx context.Context, modelType domain.ModelType) (*domain.Model, error)
	GetModelByID(ctx context.Context, modelID string) (*domain.Model, error)
	UpdateUsage(ctx context.Context, modelID string, usage *schema.TokenUsage) error
}

type modelNodeCursorStore interface {
	TraverseNodesByCursor(ctx context.Context, callback func(*domain.NodeRelease) error) error
}

type modelRAGPublisher interface {
	AsyncUpdateNodeReleaseVector(ctx context.Context, request []*domain.NodeReleaseVectorRequest) error
}

type modelKBStore interface {
	GetKnowledgeBaseList(ctx context.Context) ([]*domain.KnowledgeBaseListItem, error)
	UpdateDatasetID(ctx context.Context, kbID, datasetID string) error
}

type modelSystemSettingStore interface {
	GetSystemSetting(ctx context.Context, key consts.SystemSettingKey) (*domain.SystemSetting, error)
	UpdateSystemSetting(ctx context.Context, key, value string) error
}

type ModelUsecase struct {
	// 串行化同一 API 进程的配置写入，避免模式保存覆盖重建进度。
	configMu          sync.Mutex
	modelRepo         modelRepoStore
	logger            *log.Logger
	config            *config.Config
	nodeRepo          modelNodeCursorStore
	ragRepo           modelRAGPublisher
	ragStore          rag.RAGService
	kbRepo            modelKBStore
	systemSettingRepo modelSystemSettingStore
	modelkit          *modelkit.ModelKit
	checkModelFn      func(ctx context.Context, req *modelkitDomain.CheckModelReq) (*modelkitDomain.CheckModelResp, error)
}

func NewModelUsecase(modelRepo *pg.ModelRepository, nodeRepo *pg.NodeRepository, ragRepo *mq.RAGRepository, ragStore rag.RAGService, logger *log.Logger, config *config.Config, kbRepo *pg.KnowledgeBaseRepository, settingRepo *pg.SystemSettingRepo) *ModelUsecase {
	mk := modelkit.NewModelKit(logger.Logger)
	u := &ModelUsecase{
		modelRepo:         modelRepo,
		logger:            logger.WithModule("usecase.model"),
		config:            config,
		nodeRepo:          nodeRepo,
		ragRepo:           ragRepo,
		ragStore:          ragStore,
		kbRepo:            kbRepo,
		systemSettingRepo: settingRepo,
		modelkit:          mk,
		checkModelFn:      mk.CheckModel,
	}
	return u
}

func autoModeProviderAndBaseURL(provider domain.ModelProvider) (domain.ModelProvider, string) {
	if provider == domain.ModelProviderBaiZhiCloudModelStore {
		return domain.ModelProviderBaiZhiCloudModelStore, consts.AutoModeModelStoreBaseURL
	}
	return domain.ModelProviderBrandBaiZhiCloud, consts.AutoModeBaseURL
}

// resolveAutoModeEndpoint 解析自动模式供应商与 BaseURL。
// 乘风版：若配置了自定义 AutoModeAPIBaseURL，则优先生效；否则使用供应商默认地址。
func resolveAutoModeEndpoint(provider domain.ModelProvider, customBaseURL string) (domain.ModelProvider, string) {
	resolvedProvider, defaultURL := autoModeProviderAndBaseURL(provider)
	customBaseURL = strings.TrimSpace(customBaseURL)
	if customBaseURL != "" {
		return resolvedProvider, customBaseURL
	}
	return resolvedProvider, defaultURL
}

func (u *ModelUsecase) Create(ctx context.Context, model *domain.Model) error {
	u.configMu.Lock()
	defer u.configMu.Unlock()

	if err := u.modelRepo.Create(ctx, model); err != nil {
		return err
	}
	if model.Type == domain.ModelTypeEmbedding {
		return u.syncManualEmbeddingModel(ctx, model, nil)
	}
	return nil
}

func (u *ModelUsecase) GetList(ctx context.Context) ([]*domain.ModelListItem, error) {
	return u.modelRepo.GetList(ctx)
}

func (u *ModelUsecase) replaceEmbeddingDatasets(ctx context.Context) error {
	kbList, err := u.kbRepo.GetKnowledgeBaseList(ctx)
	if err != nil {
		return fmt.Errorf("get knowledge base list failed: %w", err)
	}
	for _, kb := range kbList {
		newDatasetID, err := u.ragStore.CreateKnowledgeBase(ctx)
		if err != nil {
			return fmt.Errorf("create new dataset failed: %w", err)
		}
		if err := u.kbRepo.UpdateDatasetID(ctx, kb.ID, newDatasetID); err != nil {
			return fmt.Errorf("update knowledge base dataset id failed: %w", err)
		}
		if err := u.ragStore.DeleteKnowledgeBase(ctx, kb.DatasetID); err != nil {
			return fmt.Errorf("delete old dataset failed: %w", err)
		}
	}
	return nil
}

func (u *ModelUsecase) publishEmbeddingRebuild(ctx context.Context, requestID string) error {
	return u.nodeRepo.TraverseNodesByCursor(ctx, func(nodeRelease *domain.NodeRelease) error {
		nodeContentVectorRequests := []*domain.NodeReleaseVectorRequest{
			{
				KBID:          nodeRelease.KBID,
				NodeReleaseID: nodeRelease.ID,
				Action:        "upsert",
				// 切换 embedding 模型后全量重建，必须绕过内容级幂等检查。
				Force:     true,
				RequestID: requestID,
			},
		}
		return u.ragRepo.AsyncUpdateNodeReleaseVector(ctx, nodeContentVectorRequests)
	})
}

func (u *ModelUsecase) Update(ctx context.Context, req *domain.UpdateModelReq) error {
	u.configMu.Lock()
	defer u.configMu.Unlock()

	var prevModel *domain.Model
	if req.Type == domain.ModelTypeEmbedding {
		if existing, err := u.modelRepo.GetModelByID(ctx, req.ID); err == nil {
			prevModel = existing
		}
	}

	if err := u.modelRepo.Update(ctx, req); err != nil {
		return err
	}
	model, err := u.modelRepo.GetModelByID(ctx, req.ID)
	if err != nil {
		return err
	}
	if model.Type == domain.ModelTypeEmbedding {
		return u.syncManualEmbeddingModel(ctx, model, prevModel)
	}
	return u.ragStore.UpsertModel(ctx, model)
}

// 自动模式下编辑手动 embedding 仅保存配置，应用手动模式时再同步。
func (u *ModelUsecase) syncManualEmbeddingModel(ctx context.Context, model *domain.Model, prevHint *domain.Model) error {
	setting, err := u.GetModelModeSetting(ctx)
	if err != nil {
		return err
	}
	if setting.Mode != consts.ModelSettingModeManual {
		return nil
	}
	return u.syncEmbeddingModel(ctx, model, prevHint)
}

func embeddingIdentityFromModel(m *domain.Model) *embeddingIdentity {
	if m == nil {
		return nil
	}
	return &embeddingIdentity{
		Model:      m.Model,
		Provider:   m.Provider,
		BaseURL:    strings.TrimRight(m.BaseURL, "/"),
		APIVersion: m.APIVersion,
	}
}

func (e *embeddingIdentity) toModel() *domain.Model {
	if e == nil {
		return nil
	}
	return &domain.Model{
		Model:      e.Model,
		Provider:   e.Provider,
		BaseURL:    e.BaseURL,
		APIVersion: e.APIVersion,
		Type:       domain.ModelTypeEmbedding,
	}
}

// embedding 身份不包含凭据和对话参数；更换密钥不改变已有向量。
func embeddingModelChanged(old, next *domain.Model) bool {
	if old == nil {
		// 首次配置没有旧向量空间需要重建。
		return false
	}
	return old.Model != next.Model || old.Provider != next.Provider ||
		strings.TrimRight(old.BaseURL, "/") != strings.TrimRight(next.BaseURL, "/") ||
		old.APIVersion != next.APIVersion
}

func (u *ModelUsecase) syncEmbeddingModel(ctx context.Context, model *domain.Model, prevHint *domain.Model) error {
	setting, err := u.loadModelSetting(ctx)
	if err != nil {
		return err
	}

	var old *domain.Model
	if setting.ActiveEmbedding != nil {
		old = setting.ActiveEmbedding.toModel()
	} else if prevHint != nil {
		old = prevHint
	} else {
		old, err = u.ragStore.GetDefaultEmbeddingModel(ctx)
		if err != nil {
			return fmt.Errorf("get current embedding model: %w", err)
		}
	}

	changed := embeddingModelChanged(old, model)
	resumingSameTarget := setting.Rebuild != nil && setting.Rebuild.Target != nil &&
		!embeddingModelChanged(setting.Rebuild.Target.toModel(), model)

	if changed && !resumingSameTarget {
		// 本地 PGRAG 固定 vector 列维度：先校验新模型真实输出维度，不匹配严禁写入 rebuild 或删旧索引。
		if validator, ok := u.ragStore.(rag.EmbeddingDimensionValidator); ok {
			if err := validator.ValidateEmbeddingDimension(ctx, model); err != nil {
				return fmt.Errorf("validate embedding model dimension: %w", err)
			}
		}
		// 先持久化 rebuild 状态，再修改生效模型与重建 dataset。即使中途中断，下次保存可继续恢复。
		setting.Rebuild = &embeddingRebuild{
			RequestID: uuid.NewString(),
			Target:    embeddingIdentityFromModel(model),
		}
		if err := u.saveModelSetting(ctx, setting); err != nil {
			return err
		}
	}

	if err := u.ragStore.UpsertModel(ctx, model); err != nil {
		return fmt.Errorf("sync embedding model: %w", err)
	}

	job := setting.Rebuild
	if job == nil {
		// 首次或未变更时记录当前生效的 embedding 身份，供跨重启比对。
		nextIdentity := embeddingIdentityFromModel(model)
		if setting.ActiveEmbedding == nil || embeddingModelChanged(setting.ActiveEmbedding.toModel(), model) {
			setting.ActiveEmbedding = nextIdentity
			return u.saveModelSetting(ctx, setting)
		}
		return nil
	}

	u.logger.Info("rebuilding embedding records", log.String("request_id", job.RequestID))
	if !job.DatasetsReady {
		if err := u.replaceEmbeddingDatasets(ctx); err != nil {
			return err
		}
		job.DatasetsReady = true
		if err := u.saveModelSetting(ctx, setting); err != nil {
			return err
		}
	}
	// 重试复用同一请求 ID，已完成的文档由消费者按请求去重。
	if err := u.publishEmbeddingRebuild(ctx, job.RequestID); err != nil {
		return fmt.Errorf("publish embedding rebuild: %w", err)
	}
	setting.Rebuild = nil
	setting.ActiveEmbedding = embeddingIdentityFromModel(model)
	return u.saveModelSetting(ctx, setting)
}

func (u *ModelUsecase) GetChatModel(ctx context.Context) (*domain.Model, error) {
	var model *domain.Model
	modelModeSetting, err := u.GetModelModeSetting(ctx)
	// 获取不到模型模式时，使用手动模式, 不返回错误
	if err != nil {
		u.logger.Error("get model mode setting failed, use manual mode", log.Error(err))
	}
	if err == nil && modelModeSetting.Mode == consts.ModelSettingModeAuto && modelModeSetting.AutoModeAPIKey != "" {
		modelName := modelModeSetting.ChatModel
		if modelName == "" {
			modelName = string(consts.AutoModeDefaultChatModel)
		}
		provider, baseURL := resolveAutoModeEndpoint(modelModeSetting.AutoModeProvider, modelModeSetting.AutoModeAPIBaseURL)
		model = &domain.Model{
			Model:    modelName,
			Type:     domain.ModelTypeChat,
			IsActive: true,
			BaseURL:  baseURL,
			APIKey:   modelModeSetting.AutoModeAPIKey,
			Provider: provider,
		}
		return model, nil
	}
	model, err = u.modelRepo.GetChatModel(ctx)
	if err != nil {
		return nil, err
	}

	return model, nil
}

func (u *ModelUsecase) GetModelByType(ctx context.Context, modelType domain.ModelType) (*domain.Model, error) {
	return u.modelRepo.GetModelByType(ctx, modelType)
}

func (u *ModelUsecase) UpdateUsage(ctx context.Context, modelID string, usage *schema.TokenUsage) error {
	return u.modelRepo.UpdateUsage(ctx, modelID, usage)
}

func (u *ModelUsecase) SwitchMode(ctx context.Context, req *domain.SwitchModeReq) error {
	u.configMu.Lock()
	defer u.configMu.Unlock()

	switch consts.ModelSettingMode(req.Mode) {
	case consts.ModelSettingModeAuto:
		if req.AutoModeAPIKey == "" {
			return fmt.Errorf("auto mode api key is required")
		}
		modelName := req.ChatModel
		if modelName == "" {
			modelName = consts.GetAutoModeDefaultModel(string(domain.ModelTypeChat))
		}
		provider, baseURL := resolveAutoModeEndpoint(req.AutoModeProvider, req.AutoModeAPIBaseURL)
		// 检查 API Key 是否有效
		check, err := u.checkModelFn(ctx, &modelkitDomain.CheckModelReq{
			Provider: string(provider),
			Model:    modelName,
			BaseURL:  baseURL,
			APIKey:   req.AutoModeAPIKey,
			Type:     string(domain.ModelTypeChat),
		})
		if err != nil {
			return fmt.Errorf("百智云模型 API Key 检查失败: %w", err)
		}
		if check.Error != "" {
			return fmt.Errorf("百智云模型 API Key 检查失败: %s", check.Error)
		}
	case consts.ModelSettingModeManual:
		needModelTypes := []domain.ModelType{
			domain.ModelTypeChat,
			domain.ModelTypeEmbedding,
			domain.ModelTypeRerank,
			domain.ModelTypeAnalysis,
		}
		for _, modelType := range needModelTypes {
			model, err := u.modelRepo.GetModelByType(ctx, modelType)
			if err != nil {
				return fmt.Errorf("需要配置 %s 模型", modelType)
			}

			if !model.IsActive {
				if err := u.modelRepo.Updates(ctx, model.ID, map[string]any{
					"is_active": true,
				}); err != nil {
					return err
				}
			}
		}
	default:
		return fmt.Errorf("invalid req mode: %s", req.Mode)
	}

	modelModeSetting, err := u.updateModeSettingConfig(
		ctx,
		req.Mode,
		req.AutoModeAPIKey,
		req.AutoModeProvider,
		req.ChatModel,
		strings.TrimSpace(req.AutoModeAPIBaseURL),
	)
	if err != nil {
		return err
	}

	if err := u.updateRAGModelsByMode(
		ctx,
		req.Mode,
		modelModeSetting.AutoModeAPIKey,
		modelModeSetting.AutoModeProvider,
		modelModeSetting.AutoModeAPIBaseURL,
	); err != nil {
		return err
	}

	return nil
}

// updateModeSettingConfig 读取当前设置并更新，然后持久化（保留 ActiveEmbedding 与 Rebuild 状态）。
func (u *ModelUsecase) updateModeSettingConfig(
	ctx context.Context,
	mode, apiKey string,
	provider domain.ModelProvider,
	chatModel, autoModeAPIBaseURL string,
) (*domain.ModelModeSetting, error) {
	config, err := u.loadModelSetting(ctx)
	if err != nil {
		return nil, err
	}

	if apiKey != "" {
		config.AutoModeAPIKey = apiKey
	}
	if provider != "" {
		config.AutoModeProvider = provider
	}
	if chatModel != "" {
		config.ChatModel = chatModel
	}
	if autoModeAPIBaseURL != "" {
		config.AutoModeAPIBaseURL = autoModeAPIBaseURL
	}
	if mode != "" {
		config.Mode = consts.ModelSettingMode(mode)
	}

	config.IsManualEmbeddingUpdated = false
	if err := u.saveModelSetting(ctx, config); err != nil {
		return nil, err
	}
	return &config.ModelModeSetting, nil
}

func (u *ModelUsecase) saveModelSetting(ctx context.Context, config *storedModelSetting) error {
	updatedValue, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal updated model setting: %w", err)
	}
	if err := u.systemSettingRepo.UpdateSystemSetting(ctx, string(consts.SystemSettingModelMode), string(updatedValue)); err != nil {
		return fmt.Errorf("failed to update model setting: %w", err)
	}
	return nil
}

func (u *ModelUsecase) GetModelModeSetting(ctx context.Context) (domain.ModelModeSetting, error) {
	config, err := u.loadModelSetting(ctx)
	if err != nil {
		return domain.ModelModeSetting{}, err
	}
	if config.Mode == "" {
		return domain.ModelModeSetting{}, fmt.Errorf("model mode setting is invalid")
	}
	return config.ModelModeSetting, nil
}

func (u *ModelUsecase) loadModelSetting(ctx context.Context) (*storedModelSetting, error) {
	setting, err := u.systemSettingRepo.GetSystemSetting(ctx, consts.SystemSettingModelMode)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("failed to get model mode setting: %w", err)
		}
		return nil, fmt.Errorf("failed to get model mode setting: %w", err)
	}
	var config storedModelSetting
	if err := json.Unmarshal(setting.Value, &config); err != nil {
		return nil, fmt.Errorf("failed to parse model mode setting: %w", err)
	}
	return &config, nil
}

// updateRAGModelsByMode 根据模式更新 RAG 模型
func (u *ModelUsecase) updateRAGModelsByMode(
	ctx context.Context,
	mode, autoModeAPIKey string,
	autoModeProvider domain.ModelProvider,
	autoModeAPIBaseURL string,
) error {
	// 先同步其他模型，避免其他模型失败时已经开始重建。
	ragModelTypes := []domain.ModelType{
		domain.ModelTypeRerank,
		domain.ModelTypeAnalysis,
		domain.ModelTypeAnalysisVL,
		domain.ModelTypeChat,
		domain.ModelTypeEmbedding,
	}

	for _, modelType := range ragModelTypes {
		var model *domain.Model

		if mode == string(consts.ModelSettingModeManual) {
			m, err := u.modelRepo.GetModelByType(ctx, modelType)
			if err != nil {
				u.logger.Warn("failed to get model by type", log.String("type", string(modelType)), log.Any("error", err))
				continue
			}
			if m == nil || !m.IsActive {
				u.logger.Warn("no active model found for type", log.String("type", string(modelType)))
				continue
			}
			model = m
		} else {
			modelName := consts.GetAutoModeDefaultModel(string(modelType))
			provider, baseURL := resolveAutoModeEndpoint(autoModeProvider, autoModeAPIBaseURL)
			model = &domain.Model{
				Model:    modelName,
				Type:     modelType,
				IsActive: true,
				BaseURL:  baseURL,
				APIKey:   autoModeAPIKey,
				Provider: provider,
			}
		}

		// embedding 单独比较当前生效配置，模式变化本身不触发重建。
		if model != nil && model.Type == domain.ModelTypeEmbedding {
			if err := u.syncEmbeddingModel(ctx, model, nil); err != nil {
				return err
			}
			continue
		}

		if model != nil {
			if err := u.ragStore.UpsertModel(ctx, model); err != nil {
				u.logger.Error("failed to update model in RAG store", log.String("model_id", model.ID), log.String("type", string(modelType)), log.Any("error", err))
				return fmt.Errorf("failed to update model in RAG store: %s", model.Type)
			}
			u.logger.Info("successfully updated RAG model", log.String("model name: ", string(model.Model)))
		}
	}

	return nil
}
