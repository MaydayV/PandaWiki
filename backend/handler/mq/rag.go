package mq

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/repo/pg"
	"github.com/chaitin/panda-wiki/store/rag"
	"github.com/chaitin/panda-wiki/usecase"
	"github.com/chaitin/panda-wiki/utils"
)

type RAGMQHandler struct {
	config       *config.Config
	logger       *log.Logger
	rag          rag.RAGService
	nodeRepo     *pg.NodeRepository
	kbRepo       *pg.KnowledgeBaseRepository
	llmUsecase   *usecase.LLMUsecase
	modelUsecase *usecase.ModelUsecase
}

func NewRAGMQHandler(config *config.Config, logger *log.Logger, rag rag.RAGService, nodeRepo *pg.NodeRepository, kbRepo *pg.KnowledgeBaseRepository, llmUsecase *usecase.LLMUsecase, modelUsecase *usecase.ModelUsecase) (*RAGMQHandler, error) {
	return &RAGMQHandler{
		config:       config,
		logger:       logger.WithModule("mq.rag"),
		rag:          rag,
		nodeRepo:     nodeRepo,
		kbRepo:       kbRepo,
		llmUsecase:   llmUsecase,
		modelUsecase: modelUsecase,
	}, nil
}

func (h *RAGMQHandler) ProcessVectorRequest(ctx context.Context, request *domain.NodeReleaseVectorRequest) error {
	switch request.Action {
	case "update_group_ids":
		h.logger.Info("update node group request", log.Any("request", request), log.String("node_id", request.NodeID))
		if err := h.syncDocumentGroupIDs(ctx, *request); err != nil {
			return fmt.Errorf("update node group failed: %w", err)
		}

	case "upsert":
		h.logger.Debug("upsert node content vector request", "request", request)
		nodeRelease, err := h.nodeRepo.GetNodeReleaseWithDirPathByID(ctx, request.NodeReleaseID)
		if err != nil {
			return fmt.Errorf("get node release failed: %w", err)
		}
		if nodeRelease.Type == domain.NodeTypeFolder {
			h.logger.Info("node is folder, skip upsert", log.Any("node_release_id", request.NodeReleaseID))
			return nil
		}
		isLatest, err := h.nodeRepo.IsLatestNodeRelease(ctx, nodeRelease.NodeID, nodeRelease.ID)
		if err != nil {
			return fmt.Errorf("check latest node release failed: %w", err)
		}
		if !isLatest {
			h.logger.Info("node release is superseded, skip upsert",
				log.String("node_id", nodeRelease.NodeID),
				log.String("node_release_id", nodeRelease.ID))
			return nil
		}
		if request.RequestID != "" && nodeRelease.Meta.LastVectorRequestID == request.RequestID {
			h.logger.Debug("vector request already processed, skip",
				log.String("node_release_id", request.NodeReleaseID),
				log.String("request_id", request.RequestID))
			return nil
		}
		// 幂等键由发布快照正文与译文共同派生，而不是每批随机生成的 request_id。
		// 这样译文新增/变更后会重新触发双语向量索引，而重复投递仍会被拦截。
		dedupeKey := nodeReleaseVectorKey(nodeRelease.ID, nodeRelease.Content, nodeRelease.Meta.Translations)
		if !request.Force && nodeRelease.Meta.LastVectorContentKey == dedupeKey {
			h.logger.Debug("upsert already processed, skip",
				log.Any("node_release_id", request.NodeReleaseID),
				log.String("dedupe_key", dedupeKey))
			return nil
		}
		kb, err := h.kbRepo.GetKnowledgeBaseByID(ctx, request.KBID)
		if err != nil {
			return fmt.Errorf("get kb failed: %w", err)
		}

		groupIds, err := h.nodeRepo.GetNodeAuthGroupIdsByNodeId(ctx, nodeRelease.NodeID, consts.NodePermNameAnswerable)
		if err != nil {
			return fmt.Errorf("get group ids failed: %w", err)
		}

		if h.config.RAG.Provider == "pg" {
			if err := h.markNodeRagRunning(ctx, request.KBID, nodeRelease.NodeID, nodeRelease.ID); err != nil {
				if errors.Is(err, pg.ErrRagJobOwnershipLost) {
					return err
				}
				h.logger.Error("update node rag running failed", log.Error(err))
			}
		}

		// 目标 dataset：重建任务可显式指定 staging dataset_id，避免提前切换导致搜索真空（F6）。
		isRebuildStaging := strings.TrimSpace(request.DatasetID) != ""
		targetDatasetID := strings.TrimSpace(request.DatasetID)
		if targetDatasetID == "" {
			targetDatasetID = kb.DatasetID
		}

		// doc_id 确定性分配：nodeRelease.ID 本身是全局唯一 UUID，直接复用它替代随机 UUID，
		// 避免重复投递/并发重试的 worker 分配不同 doc_id 互相残留孤儿分片（F5）。
		docID := nodeRelease.DocID
		if docID == "" {
			docID = nodeRelease.ID
		}

		upsertReq := &rag.UpsertRecordsRequest{
			ID:           nodeRelease.ID,
			Title:        nodeRelease.Name,
			DatasetID:    targetDatasetID,
			DocID:        docID,
			Content:      nodeRelease.Content,
			Translations: buildTranslationIndexMap(nodeRelease.Meta.Translations),
			GroupIDs:     groupIds,
		}

		if pgRAG, ok := h.rag.(*rag.PGRAG); ok {
			// F5 / R2-F2 / R2-F3：重计算（切块 + Embedding）在锁外完成；
			// 落库短事务内校验租约、最新版本、重读最新权限并核对活跃 dataset_id；
			// 若普通写入期间触发零真空切库（ErrDatasetSwitched），立即按最新 dataset_id 重算重试一次。
			lease, _ := domain.RagJobLeaseFromContext(ctx)
			var superseded bool
			for attempt := 0; attempt < 2; attempt++ {
				if attempt > 0 {
					kb, err = h.kbRepo.GetKnowledgeBaseByID(ctx, request.KBID)
					if err != nil {
						return fmt.Errorf("reload kb after dataset switch failed: %w", err)
					}
					targetDatasetID = kb.DatasetID
					upsertReq.DatasetID = targetDatasetID
				}
				rows, prepErr := pgRAG.PrepareUpsertRows(ctx, upsertReq)
				if prepErr != nil {
					if h.config.RAG.Provider == "pg" {
						_ = h.markNodeRagFailed(ctx, request.KBID, nodeRelease.NodeID, nodeRelease.ID, prepErr.Error())
					}
					return fmt.Errorf("prepare node content vector failed: %w", prepErr)
				}

				superseded, err = h.nodeRepo.CommitNodeReleaseUpsertTx(ctx, pg.CommitNodeReleaseUpsertParams{
					KBID:             request.KBID,
					NodeID:           nodeRelease.NodeID,
					NodeReleaseID:    nodeRelease.ID,
					DocID:            docID,
					TargetDatasetID:  targetDatasetID,
					OldDatasetID:     request.OldDatasetID,
					IsRebuildStaging: isRebuildStaging,
					DedupeKey:        dedupeKey,
					RequestID:        request.RequestID,
					Lease:            lease,
					WriteChunksTx: func(tx *gorm.DB, latestGroupIDs []int) error {
						// R2-F2：在 node 行锁内以最新权限覆写分片 group_ids，杜绝覆盖刚刚收紧的权限。
						rag.ApplyGroupIDsToRows(rows, latestGroupIDs)
						return pgRAG.ReplaceDocChunksTx(tx, targetDatasetID, docID, rows)
					},
					DeleteOldTx: func(tx *gorm.DB, datasetID string, oldDocIDs []string) error {
						return pgRAG.DeleteRecordsTx(tx, datasetID, oldDocIDs)
					},
				})
				if errors.Is(err, pg.ErrDatasetSwitched) && !isRebuildStaging && attempt == 0 {
					h.logger.Info("kb dataset switched during upsert, retrying against latest dataset",
						log.String("kb_id", request.KBID),
						log.String("node_release_id", nodeRelease.ID))
					continue
				}
				break
			}
			if err != nil {
				if errors.Is(err, pg.ErrRagJobOwnershipLost) {
					return err
				}
				if h.config.RAG.Provider == "pg" {
					_ = h.markNodeRagFailed(ctx, request.KBID, nodeRelease.NodeID, nodeRelease.ID, err.Error())
				}
				return fmt.Errorf("commit node content vector failed: %w", err)
			}
			if superseded {
				h.logger.Info("node release superseded during embedding, discard stale write",
					log.String("node_id", nodeRelease.NodeID),
					log.String("node_release_id", nodeRelease.ID))
				return nil
			}
		} else {
			if nodeRelease.DocID == "" {
				if err := h.nodeRepo.UpdateNodeReleaseDocID(ctx, request.NodeReleaseID, docID); err != nil {
					return fmt.Errorf("assign node release doc_id failed: %w", err)
				}
			}
			docID, err = h.rag.UpsertRecords(ctx, upsertReq)
			if err != nil {
				return fmt.Errorf("upsert node content vector failed: %w", err)
			}
			if err := h.nodeRepo.UpdateNodeReleaseDocID(ctx, request.NodeReleaseID, docID); err != nil {
				return fmt.Errorf("update node release doc_id failed: %w", err)
			}
			if targetDatasetID == kb.DatasetID {
				if err := h.nodeRepo.CleanupOldNodeDocIDs(ctx, nodeRelease.ID, nodeRelease.NodeID, func(_ *gorm.DB, oldDocIDs []string) error {
					return h.rag.DeleteRecords(ctx, kb.DatasetID, oldDocIDs)
				}); err != nil {
					return fmt.Errorf("cleanup old rag records failed: %w", err)
				}
			}
			if err := h.nodeRepo.UpdateNodeReleaseVectorState(ctx, request.NodeReleaseID, dedupeKey, request.RequestID); err != nil {
				return fmt.Errorf("update node release vector state failed: %w", err)
			}
		}

		h.logger.Info("upsert node content vector success",
			log.Any("updated_ids", request.NodeReleaseID),
			log.String("dataset_id", targetDatasetID),
			log.String("request_id", request.RequestID),
			log.String("dedupe_key", dedupeKey))
	case "switch_dataset":
		// 零真空重建收尾（F6 / R2-F3 + G2 / R2-F6）：
		// 1) 若为模型切换触发的重建，先校验代次匹配，拒绝过期代次切库；
		// 2) 在 knowledge_bases FOR UPDATE 锁内原子校验：无在途 upsert、无失败 upsert、无漏掉的并发新发布文档；
		//    若发现并发新发布文档未进入 staging，在锁内自动补齐 upsert 并延迟切库，杜绝并发发布丢失；
		// 3) 切换成功且属 embedding 重建时推进 ActiveEmbedding / 清理 Rebuild 状态。
		if request.RequestID == "" || request.DatasetID == "" || request.KBID == "" {
			return nil
		}
		if request.RebuildScope == "embedding" && h.modelUsecase != nil {
			validGen, genErr := h.modelUsecase.ValidateEmbeddingRebuildGeneration(ctx, request.RequestID, request.KBID, request.DatasetID)
			if genErr != nil {
				return fmt.Errorf("validate rebuild generation failed: %w", genErr)
			}
			if !validGen {
				h.logger.Info("stale rebuild switch_dataset ignored due to generation mismatch",
					log.String("kb_id", request.KBID),
					log.String("request_id", request.RequestID),
					log.String("dataset_id", request.DatasetID))
				return nil
			}
		}
		switched, deferred, err := h.kbRepo.SwitchDatasetIDIfMatch(ctx, request.KBID, request.OldDatasetID, request.DatasetID, func(tx *gorm.DB, currentDatasetID string) (bool, error) {
			active, failed, countErr := pg.CountRebuildUpsertJobsTx(tx, request.RequestID, request.KBID, currentDatasetID)
			if countErr != nil {
				return false, fmt.Errorf("count rebuild upsert jobs failed: %w", countErr)
			}
			if active > 0 {
				return false, nil
			}
			if failed > 0 {
				return false, fmt.Errorf("rebuild request %s has %d failed upsert job(s); keeping previous dataset active", request.RequestID, failed)
			}

			missingReleaseIDs, missErr := pg.FindMissingRebuildReleaseIDsTx(tx, request.KBID, request.RequestID)
			if missErr != nil {
				return false, fmt.Errorf("find missing rebuild releases failed: %w", missErr)
			}
			if len(missingReleaseIDs) > 0 {
				backfillReqs := make([]*domain.NodeReleaseVectorRequest, 0, len(missingReleaseIDs))
				for _, releaseID := range missingReleaseIDs {
					backfillReqs = append(backfillReqs, &domain.NodeReleaseVectorRequest{
						KBID:          request.KBID,
						NodeReleaseID: releaseID,
						DatasetID:     request.DatasetID,
						OldDatasetID:  currentDatasetID,
						RebuildScope:  request.RebuildScope,
						Action:        "upsert",
						Force:         true,
						RequestID:     request.RequestID,
					})
				}
				if enqErr := pg.EnqueueRagJobsTx(tx, backfillReqs); enqErr != nil {
					return false, fmt.Errorf("enqueue concurrent publish backfill failed: %w", enqErr)
				}
				// 返回 ready=false 且 err=nil，让事务提交补齐入队任务，外层随后返回 ErrRagJobDeferred 等待其完成后切库。
				return false, nil
			}
			return true, nil
		}, func(tx *gorm.DB, oldDatasetID string) error {
			if pgRAG, ok := h.rag.(*rag.PGRAG); ok {
				return pgRAG.DeleteKnowledgeBaseTx(tx, oldDatasetID)
			}
			return h.rag.DeleteKnowledgeBase(ctx, oldDatasetID)
		})
		if err != nil {
			if errors.Is(err, pg.ErrRagJobOwnershipLost) {
				return err
			}
			return fmt.Errorf("switch dataset failed: %w", err)
		}
		if deferred {
			return pg.ErrRagJobDeferred
		}
		if switched && request.RebuildScope == "embedding" && h.modelUsecase != nil {
			if compErr := h.modelUsecase.CompleteEmbeddingRebuildForKB(ctx, request.RequestID, request.KBID); compErr != nil {
				return fmt.Errorf("complete embedding rebuild progress failed: %w", compErr)
			}
		}
		h.logger.Info("rebuild dataset switch completed",
			log.String("kb_id", request.KBID),
			log.String("new_dataset_id", request.DatasetID),
			log.Any("switched", switched))
	case "delete":
		h.logger.Info("delete node content vector request", log.Any("request", request))
		kb, err := h.kbRepo.GetKnowledgeBaseByID(ctx, request.KBID)
		if err != nil {
			return fmt.Errorf("get kb failed: %w", err)
		}
		if err := h.rag.DeleteRecords(ctx, kb.DatasetID, []string{request.DocID}); err != nil {
			return fmt.Errorf("delete node content vector failed: %w", err)
		}
		h.logger.Info("delete node content vector success", log.Any("deleted_id", request.NodeReleaseID), log.Any("deleted_doc_id", request.DocID))
	case "summary":
		h.logger.Info("summary node content vector request", log.Any("request", request))
		node, err := h.nodeRepo.GetNodeByID(ctx, request.NodeID)
		if err != nil {
			return fmt.Errorf("get node failed: %w", err)
		}
		if node.Type == domain.NodeTypeFolder {
			h.logger.Info("node is folder, skip summary", log.Any("node_id", request.NodeID))
			return nil
		}
		if request.RequestID != "" && node.Meta.LastSummaryRequestID == request.RequestID {
			h.logger.Debug("summary request already processed, skip",
				log.String("node_id", request.NodeID),
				log.String("request_id", request.RequestID))
			return nil
		}
		// 以节点当前内容作为幂等键：内容不变时重复消息直接跳过，内容变化后允许重新生成。
		dedupeKey := summaryContentKey(node)
		if !request.Force && node.Meta.LastSummaryContentKey == dedupeKey {
			h.logger.Debug("summary already processed, skip",
				log.Any("node_id", request.NodeID),
				log.String("dedupe_key", dedupeKey))
			return nil
		}

		model, err := h.modelUsecase.GetChatModel(ctx)
		if err != nil {
			return fmt.Errorf("get chat model failed: %w", err)
		}

		summary, err := h.llmUsecase.SummaryNode(ctx, request.KBID, model, node.Name, node.Content)
		if err != nil {
			return fmt.Errorf("summary node content failed: %w", err)
		}
		// 摘要内容、幂等标记和发布态回退在同一条 UPDATE 中完成，并校验源正文/原摘要未被并发修改（F21）。
		if err := h.nodeRepo.UpdateNodeSummaryIfMatch(ctx, request.KBID, request.NodeID, node.Content, node.Meta.Summary, summary, dedupeKey, request.RequestID); err != nil {
			if errors.Is(err, pg.ErrNodeSummaryConflict) {
				h.logger.Info("node content or summary changed during async summary, discard stale result",
					log.String("node_id", request.NodeID))
				return nil
			}
			return fmt.Errorf("update node summary failed: %w", err)
		}

		h.logger.Info("summary node content vector success", log.Any("node_id", request.NodeID), log.Any("summary", summary))
	case "translate":
		if err := h.processTranslateRequest(ctx, request); err != nil {
			return fmt.Errorf("translate node failed: %w", err)
		}
	default:
		h.logger.Warn("unknown vector request action", log.String("action", request.Action))
	}

	return nil
}

// processTranslateRequest 异步执行 Git Push 等触发的增量 AI 翻译：
// 按原文 content hash + 目标语种列表做幂等去重，未改不重翻；翻完按需自动发布并触发双语 RAG 索引。
func (h *RAGMQHandler) processTranslateRequest(ctx context.Context, request *domain.NodeReleaseVectorRequest) error {
	targetLanguages := utils.UniqueLanguages(request.TargetLanguages)
	if len(targetLanguages) == 0 {
		return nil
	}
	node, err := h.nodeRepo.GetNodeByID(ctx, request.NodeID)
	if err != nil {
		return fmt.Errorf("get node failed: %w", err)
	}
	if node.KBID != request.KBID {
		return domain.ErrPermissionDenied
	}
	if node.Type == domain.NodeTypeFolder {
		return nil
	}

	sourceKey := pg.NodeSourceContentKey(node.Name, node.Content, node.Meta.Summary)
	if request.SourceContentKey != "" && request.SourceContentKey != sourceKey {
		h.logger.Info("node source content changed before async translate, skip stale job",
			log.String("node_id", request.NodeID))
		return nil
	}

	dedupeKey := translateContentKey(node, targetLanguages)
	allPresent := true
	for _, lang := range targetLanguages {
		if tr, ok := node.Meta.Translations[lang]; !ok ||
			(strings.TrimSpace(tr.Name) == "" && strings.TrimSpace(tr.Content) == "") {
			allPresent = false
			break
		}
	}
	if !request.Force && node.Meta.LastTranslateContentKey == dedupeKey && allPresent {
		if request.AutoPublish && node.Status != domain.NodeStatusPublished {
			return h.publishTranslatedNode(ctx, request.KBID, request.NodeID)
		}
		h.logger.Debug("node translation already up-to-date, skip",
			log.String("node_id", request.NodeID),
			log.String("dedupe_key", dedupeKey))
		return nil
	}

	model, err := h.modelUsecase.GetChatModel(ctx)
	if err != nil {
		return fmt.Errorf("get chat model failed: %w", err)
	}

	newTranslations := make(map[string]domain.NodeTranslationContent, len(targetLanguages))
	for _, targetLang := range targetLanguages {
		translated, err := h.llmUsecase.TranslateNode(
			ctx,
			model,
			"auto",
			targetLang,
			node.Name,
			node.Content,
			node.Meta.Summary,
		)
		if err != nil {
			return fmt.Errorf("translate node %s to %s failed: %w", request.NodeID, targetLang, err)
		}
		newTranslations[targetLang] = *translated
	}

	var publishRelease *domain.KBRelease
	if request.AutoPublish {
		publishRelease = &domain.KBRelease{
			ID:          uuid.New().String(),
			KBID:        request.KBID,
			Tag:         fmt.Sprintf("auto-translation-%s", time.Now().Format("20060102150405")),
			Message:     fmt.Sprintf("Auto publish translated content for node %s", request.NodeID),
			PublisherId: "github_sync",
			CreatedAt:   time.Now(),
		}
	}

	// R2-F8 / R2-F10 / R2-F11：按 request.Overwrite 控制是否覆写已有人工译文，
	// 并在单事务内同时完成租约校验、源内容版本校验、译文合并与按需发布。
	_, _, applied, _, err := h.kbRepo.MergeAndPublishNodeTranslationsAtomic(
		ctx,
		request.KBID,
		request.NodeID,
		"github_sync",
		newTranslations,
		request.Overwrite,
		dedupeKey,
		sourceKey,
		publishRelease,
	)
	if err != nil {
		if errors.Is(err, pg.ErrStaleTranslationSource) {
			h.logger.Info("node source changed during async translate, discard stale translations",
				log.String("node_id", request.NodeID))
			return nil
		}
		if errors.Is(err, pg.ErrRagJobOwnershipLost) {
			return err
		}
		return fmt.Errorf("merge and publish node translations failed: %w", err)
	}

	h.logger.Info("async auto-translate node success",
		log.String("node_id", request.NodeID),
		log.Any("languages", applied),
		log.Any("auto_publish", request.AutoPublish))
	return nil
}

func (h *RAGMQHandler) publishTranslatedNode(ctx context.Context, kbID, nodeID string) error {
	release := &domain.KBRelease{
		ID:          uuid.New().String(),
		KBID:        kbID,
		Tag:         fmt.Sprintf("auto-translation-%s", time.Now().Format("20060102150405")),
		Message:     fmt.Sprintf("Auto publish translated content for node %s", nodeID),
		PublisherId: "github_sync",
		CreatedAt:   time.Now(),
	}
	if _, err := h.kbRepo.PublishKBReleaseAtomic(ctx, release, []string{nodeID}); err != nil {
		return fmt.Errorf("create kb release for translated node failed: %w", err)
	}
	return nil
}

// syncDocumentGroupIDs 在消费时读取当前权限，避免延迟重投的旧消息覆盖后续权限变更。
func (h *RAGMQHandler) syncDocumentGroupIDs(ctx context.Context, request domain.NodeReleaseVectorRequest) error {
	docID := request.DocID
	groupIDs := request.GroupIds
	nodeID := request.NodeID

	// 兼容升级前没有 NodeID 的消息：通过 doc_id 反查节点，再读取最新权限。
	if nodeID == "" && docID != "" {
		releases, err := h.nodeRepo.GetNodeReleasesByDocIDs(ctx, []string{docID})
		if err != nil {
			return fmt.Errorf("get node release by doc id failed: %w", err)
		}
		if release, ok := releases[docID]; ok {
			nodeID = release.NodeID
		}
	}

	if nodeID != "" {
		releases, err := h.nodeRepo.GetLatestNodeReleaseByNodeIDs(ctx, request.KBID, []string{nodeID})
		if err != nil {
			return fmt.Errorf("get latest node release failed: %w", err)
		}
		if len(releases) == 0 {
			h.logger.Info("node has no release, skip group update", log.String("node_id", nodeID))
			return nil
		}
		// 最新快照可能尚未完成索引。此时仍要更新请求中旧文档的权限，
		// 避免新快照索引失败后旧文档继续保留过期权限。
		docID = groupUpdateDocID(releases[0].DocID, request.DocID)
		if releases[0].DocID == "" {
			h.logger.Info("latest node release is not indexed, fallback to requested document",
				log.String("node_id", nodeID),
				log.String("doc_id", docID))
		}
		groupIDs, err = h.nodeRepo.GetNodeAuthGroupIdsByNodeId(ctx, nodeID, consts.NodePermNameAnswerable)
		if err != nil {
			return fmt.Errorf("get current node group ids failed: %w", err)
		}
	}

	if docID == "" {
		h.logger.Info("group update has no document id, skip", log.Any("request", request))
		return nil
	}
	kb, err := h.kbRepo.GetKnowledgeBaseByID(ctx, request.KBID)
	if err != nil {
		return fmt.Errorf("get kb failed: %w", err)
	}
	if err := h.rag.UpdateDocumentGroupIDs(ctx, kb.DatasetID, docID, groupIDs); err != nil {
		return fmt.Errorf("update document group ids failed: %w", err)
	}
	h.logger.Info("update node group success", log.String("doc_id", docID), log.Any("group_ids", groupIDs))
	return nil
}

func groupUpdateDocID(latestDocID, requestedDocID string) string {
	if latestDocID != "" {
		return latestDocID
	}
	return requestedDocID
}

// nodeReleaseVectorKey 返回发布快照的确定性幂等键（包含正文及全部启用语种译文）。
// 快照内容不可变，因此同一 release 无论被重复投递多少次都只会成功索引一次。
func nodeReleaseVectorKey(nodeReleaseID, content string, translations map[string]domain.NodeTranslationContent) string {
	h := sha256.New()
	_, _ = h.Write([]byte(nodeReleaseID))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(content))
	if len(translations) > 0 {
		langs := make([]string, 0, len(translations))
		for lang := range translations {
			langs = append(langs, lang)
		}
		sort.Strings(langs)
		for _, lang := range langs {
			tr := translations[lang]
			_, _ = h.Write([]byte("|"))
			_, _ = h.Write([]byte(utils.NormalizeLanguageCode(lang)))
			_, _ = h.Write([]byte(":"))
			_, _ = h.Write([]byte(tr.Name))
			_, _ = h.Write([]byte("\x00"))
			_, _ = h.Write([]byte(tr.Content))
		}
	}
	return fmt.Sprintf("upsert:%x", h.Sum(nil))
}

func buildTranslationIndexMap(translations map[string]domain.NodeTranslationContent) map[string]string {
	if len(translations) == 0 {
		return nil
	}
	out := make(map[string]string, len(translations))
	for lang, tr := range translations {
		code := utils.NormalizeLanguageCode(lang)
		if code == "" {
			continue
		}
		body := strings.TrimSpace(tr.Content)
		title := strings.TrimSpace(tr.Name)
		if body == "" && title == "" {
			continue
		}
		if title != "" && body != "" && !strings.HasPrefix(body, "# ") {
			out[code] = "# " + title + "\n\n" + body
		} else if body != "" {
			out[code] = body
		} else {
			out[code] = "# " + title
		}
	}
	return out
}

// translateContentKey 由节点原文与排序后的目标语种派生，原文不变时增量翻译自动跳过。
func translateContentKey(node *domain.Node, targetLanguages []string) string {
	sortedLangs := append([]string(nil), targetLanguages...)
	sort.Strings(sortedLangs)
	h := sha256.New()
	_, _ = h.Write([]byte(node.ID))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write([]byte(node.Name))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(node.Content))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(node.Meta.Summary))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(strings.Join(sortedLangs, ",")))
	return fmt.Sprintf("translate:%x", h.Sum(nil))
}

// summaryContentKey 以节点当前内容作为幂等键，内容变化后允许重新生成摘要。
func summaryContentKey(node *domain.Node) string {
	sum := sha256.Sum256([]byte(node.ID + ":" + node.Content))
	return fmt.Sprintf("summary:%x", sum)
}

func (h *RAGMQHandler) markNodeRagRunning(ctx context.Context, kbID, nodeID, nodeReleaseID string) error {
	return h.nodeRepo.MarkNodeRagStatusIfLatestAndLeased(ctx, kbID, nodeID, nodeReleaseID, domain.RagInfo{
		Status:  consts.NodeRagStatusRunning,
		Message: "indexing in pgvector",
	})
}

func (h *RAGMQHandler) markNodeRagFailed(ctx context.Context, kbID, nodeID, nodeReleaseID string, message string) error {
	return h.nodeRepo.MarkNodeRagStatusIfLatestAndLeased(ctx, kbID, nodeID, nodeReleaseID, domain.RagInfo{
		Status:   consts.NodeRagStatusFailed,
		Message:  message,
		SyncedAt: time.Now(),
	})
}
