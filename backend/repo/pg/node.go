package pg

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"github.com/samber/lo/mutable"

	v1 "github.com/chaitin/panda-wiki/api/node/v1"
	shareV1 "github.com/chaitin/panda-wiki/api/share/v1"
	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/store/pg"
	"github.com/chaitin/panda-wiki/utils"
)

var (
	ErrNodeSummaryConflict    = errors.New("node content or summary changed concurrently")
	ErrStaleTranslationSource = errors.New("node source content changed before translation merge")
)

// NodeSourceContentKey 生成节点原文（标题/正文/摘要）的稳定哈希，供翻译任务在落盘前校验源版本未漂移（F11）。
func NodeSourceContentKey(name, content, summary string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(name))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(content))
	_, _ = h.Write([]byte("\x00"))
	_, _ = h.Write([]byte(summary))
	return fmt.Sprintf("src:%x", h.Sum(nil))
}

type NodeRepository struct {
	db     *pg.DB
	logger *log.Logger
}

func NewNodeRepository(db *pg.DB, logger *log.Logger) *NodeRepository {
	return &NodeRepository{db: db, logger: logger.WithModule("repo.pg.node")}
}

func (r *NodeRepository) Create(ctx context.Context, req *domain.CreateNodeReq, userId string) (string, error) {
	nodeID, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	nodeIDStr := nodeID.String()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var maxPos float64
		query := tx.WithContext(ctx).
			Model(&domain.Node{}).
			Where("kb_id = ?", req.KBID)

		if req.ParentID == "" {
			query = query.Where("parent_id IS NULL OR parent_id = ''")
		} else {
			query = query.Where("parent_id = ?", req.ParentID)
		}

		if err := query.
			Select("COALESCE(MAX(position::float), 0)").
			Scan(&maxPos).Error; err != nil {
			return err
		}

		var newPos float64
		if req.Position != nil { // user specify position
			if *req.Position > domain.MaxPosition || *req.Position < 0 {
				return errors.New("specified position is out of range")
			}
			newPos = *req.Position
		} else { // default the last
			newPos = maxPos + (domain.MaxPosition-maxPos)/2.0
			if newPos-maxPos < domain.MinPositionGap {
				if err := r.reorderPositionsByParentID(tx, req.KBID, req.ParentID); err != nil {
					return err
				}
			}
		}

		now := time.Now()
		meta := domain.NodeMeta{
			Emoji:      req.Emoji,
			GitHubSync: req.GitHubSync,
		}
		if req.Summary != nil {
			meta.Summary = *req.Summary
		}
		if req.ContentType != nil {
			meta.ContentType = *req.ContentType
		}

		node := &domain.Node{
			ID:        nodeIDStr,
			KBID:      req.KBID,
			NavId:     req.NavId,
			Name:      req.Name,
			Content:   req.Content,
			Meta:      meta,
			Type:      req.Type,
			ParentID:  req.ParentID,
			Position:  newPos,
			Status:    domain.NodeStatusUnreleased,
			CreatorId: userId,
			EditorId:  userId,
			CreatedAt: now,
			UpdatedAt: now,
			EditTime:  now,
			RagInfo: domain.RagInfo{
				Status:   consts.NodeRagStatusPending,
				Message:  "",
				SyncedAt: now,
			},
			Permissions: domain.NodePermissions{
				Answerable: consts.NodeAccessPermOpen,
				Visitable:  consts.NodeAccessPermOpen,
				Visible:    consts.NodeAccessPermOpen,
			},
		}

		return tx.Create(node).Error
	})
	if err != nil {
		return "", err
	}

	return nodeIDStr, nil
}

func (r *NodeRepository) GetList(ctx context.Context, req *domain.GetNodeListReq) ([]*domain.NodeListItemResp, error) {
	var nodes []*domain.NodeListItemResp
	query := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Joins("LEFT JOIN users cu ON nodes.creator_id = cu.id").
		Joins("LEFT JOIN users eu ON nodes.editor_id = eu.id").
		Where("nodes.kb_id = ?", req.KBID).
		Select("cu.account AS creator, eu.account AS editor, nodes.editor_id, nodes.nav_id, nodes.rag_info, nodes.creator_id, nodes.id, nodes.permissions, nodes.type, nodes.status, nodes.name, nodes.parent_id, nodes.position, nodes.created_at, nodes.edit_time as updated_at, nodes.meta->>'summary' as summary, nodes.meta->>'emoji' as emoji, nodes.meta->>'content_type' as content_type")
	if req.Search != "" {
		searchPattern := "%" + req.Search + "%"
		query = query.Where("name LIKE ? OR content LIKE ?", searchPattern, searchPattern)
	}
	if req.NavId != "" {
		query = query.Where("nodes.nav_id = ?", req.NavId)
	}
	if err := query.Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

func (r *NodeRepository) GetLatestNodeReleaseByNodeIDs(ctx context.Context, kbID string, ids []string) ([]*domain.NodeRelease, error) {
	var nodeReleases []*domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("node_id IN ?", ids).
		Where("kb_id = ?", kbID).
		Select("DISTINCT ON (node_id) id, node_id, kb_id, doc_id").
		Order("node_id, updated_at DESC").
		Find(&nodeReleases).Error; err != nil {
		return nil, err
	}
	return nodeReleases, nil
}

// ListLatestPublishedNodeReleasesByKB 枚举知识库最新一次 KB 发布快照中的全部文档 release，
// 避免按 nodes.status = Published 过滤时漏掉“已上线但有未发布草稿”的文档。
func (r *NodeRepository) ListLatestPublishedNodeReleasesByKB(ctx context.Context, kbID string) ([]*domain.NodeRelease, error) {
	var kbRelease domain.KBRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.KBRelease{}).
		Where("kb_id = ?", kbID).
		Order("created_at DESC, id DESC").
		First(&kbRelease).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	var nodeReleases []*domain.NodeRelease
	err := r.db.WithContext(ctx).
		Table("kb_release_node_releases AS krnr").
		Select("node_releases.id, node_releases.node_id, node_releases.kb_id, node_releases.doc_id, node_releases.type").
		Joins("JOIN node_releases ON node_releases.id = krnr.node_release_id").
		Joins("JOIN nodes ON nodes.id = krnr.node_id").
		Where("krnr.kb_id = ?", kbID).
		Where("krnr.release_id = ?", kbRelease.ID).
		Order("node_releases.node_id").
		Find(&nodeReleases).Error
	if err != nil {
		return nil, err
	}
	return nodeReleases, nil
}

func (r *NodeRepository) GetNodeReleasePublisherMap(ctx context.Context, kbID string) (map[string]string, error) {
	type Result struct {
		NodeID      string `gorm:"column:node_id"`
		PublisherID string `gorm:"column:publisher_id"`
	}

	var results []Result
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Select("node_id, publisher_id").
		Where("kb_id = ?", kbID).
		Where("node_releases.doc_id != '' ").
		Find(&results).Error; err != nil {
		return nil, err
	}

	publisherMap := make(map[string]string)
	for _, result := range results {
		if result.PublisherID != "" {
			publisherMap[result.NodeID] = result.PublisherID
		}
	}

	return publisherMap, nil
}

func (r *NodeRepository) UpdateNodeContent(ctx context.Context, req *domain.UpdateNodeReq, userId string) error {
	// Use transaction to ensure data consistency
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Get current node data with row-level lock
		var currentNode domain.Node
		if err := tx.Model(&domain.Node{}).
			Where("id = ?", req.ID).
			Where("kb_id = ?", req.KBID).
			// Use FOR UPDATE to lock the row until the transaction is complete
			Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&currentNode).Error; err != nil {
			return err
		}

		updateMap := make(map[string]any)
		updateStatus := false

		updateMap["editor_id"] = userId

		// Compare and update Name
		sourceChanged := false
		if req.Name != nil && *req.Name != currentNode.Name {
			updateMap["name"] = *req.Name
			updateStatus = true
			sourceChanged = true
		}

		// Compare and update Content
		if req.Content != nil && *req.Content != currentNode.Content {
			updateMap["content"] = *req.Content
			updateStatus = true
			sourceChanged = true
		}

		if req.NavId != nil && *req.NavId != currentNode.NavId {
			updateMap["nav_id"] = *req.NavId
			updateStatus = true
		}

		if req.ParentID != nil && *req.ParentID != currentNode.ParentID {
			updateMap["parent_id"] = *req.ParentID
			updateStatus = true
		}

		if req.Position != nil && *req.Position != currentNode.Position { // user specify position
			updateMap["position"] = *req.Position
			if *req.Position > domain.MaxPosition || *req.Position < 0 {
				return errors.New("specified position is out of range")
			}
			updateStatus = true
		}

		// Handle multiple meta field updates
		if req.Emoji != nil || req.Summary != nil || req.ContentType != nil || req.GitHubSync != nil || (req.ClearTranslations && sourceChanged) {
			metaExpr := "COALESCE(meta, '{}'::jsonb)"
			var args []any
			metaUpdated := false

			// Compare and update Emoji
			if req.Emoji != nil && *req.Emoji != currentNode.Meta.Emoji {
				// First jsonb_set: jsonb_set(meta, '{emoji}', to_jsonb(?::text))
				metaExpr = "jsonb_set(" + metaExpr + ", '{emoji}', to_jsonb(?::text))"
				args = append(args, *req.Emoji) // First parameter for emoji
				metaUpdated = true
			}

			// Compare and update Summary
			if req.Summary != nil && *req.Summary != currentNode.Meta.Summary {
				// Second jsonb_set: jsonb_set(previous_expr, '{summary}', to_jsonb(?::text))
				metaExpr = "jsonb_set(" + metaExpr + ", '{summary}', to_jsonb(?::text))"
				args = append(args, *req.Summary) // Second parameter for summary
				metaUpdated = true
			}

			// Compare and update ContentType
			if currentNode.Meta.ContentType == "" { // can only modify content_type if it was empty before
				if req.ContentType != nil && *req.ContentType != currentNode.Meta.ContentType {
					// Second jsonb_set: jsonb_set(previous_expr, '{content_type}', to_jsonb(?::text))
					metaExpr = "jsonb_set(" + metaExpr + ", '{content_type}', to_jsonb(?::text))"
					args = append(args, *req.ContentType) // Second parameter for content_type
					metaUpdated = true
				}
			}

			if req.GitHubSync != nil {
				syncBytes, marshalErr := json.Marshal(req.GitHubSync)
				if marshalErr != nil {
					return fmt.Errorf("marshal github_sync meta failed: %w", marshalErr)
				}
				metaExpr = "jsonb_set(" + metaExpr + ", '{github_sync}', ?::jsonb, true)"
				args = append(args, string(syncBytes))
				metaUpdated = true
			}

			if req.ClearTranslations && sourceChanged {
				// 原文变更时清理已过期的自动译文与翻译幂等键，避免旧译文残留在线（F11）。
				metaExpr = "(" + metaExpr + " - 'translations' - 'last_translate_content_key')"
				metaUpdated = true
			}

			if metaUpdated {
				updateMap["meta"] = gorm.Expr(metaExpr, args...)
				updateStatus = true
			}
		}

		// If any field is updated and node released, set status to draft
		if updateStatus && currentNode.Status != domain.NodeStatusUnreleased {
			updateMap["status"] = domain.NodeStatusDraft
			updateMap["edit_time"] = time.Now()
		}

		// Perform update if there are changes
		if len(updateMap) > 0 {
			// Use the transaction's DB instance for the update
			return tx.Model(&domain.Node{}).
				Where("id = ?", req.ID).
				Where("kb_id = ?", req.KBID).
				Updates(updateMap).Error
		}
		return nil
	})

	// Return any error from the transaction
	return err
}

func (r *NodeRepository) GetByID(ctx context.Context, id, kbId string) (*v1.NodeDetailResp, error) {
	var node *v1.NodeDetailResp
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Select("nodes.*, creator.id as creator_id, creator.account as creator_account, editor.id as editor_id, editor.account as editor_account").
		Joins("left join users creator on creator.id = nodes.creator_id").
		Joins("left join users editor on editor.id = nodes.editor_id").
		Where("nodes.id = ?", id).
		Where("nodes.kb_id = ?", kbId).
		First(&node).Error; err != nil {
		return nil, err
	}
	return node, nil
}

func (r *NodeRepository) Delete(ctx context.Context, kbID string, ids []string) ([]string, error) {
	return r.deleteNodes(ctx, kbID, ids, false, false)
}

// DeleteAndEnqueueRagDelete 在同一数据库事务中删除节点、备份/删除 release 并直接写入 PG rag_jobs
// 删除任务，避免崩溃或内存丢失导致向量库残留僵尸分片。
func (r *NodeRepository) DeleteAndEnqueueRagDelete(ctx context.Context, kbID string, ids []string) ([]string, error) {
	return r.deleteNodes(ctx, kbID, ids, true, false)
}

// DeleteGitHubOrphanAndMarkPendingPublish 在删除孤儿文档与入队 PG rag_jobs 清理的同一事务内
// 持久化 github_sync 的待发布标记，防止删后发布前崩溃导致下一轮漏发（R2-F12 + R2-F20）。
func (r *NodeRepository) DeleteGitHubOrphanAndMarkPendingPublish(ctx context.Context, kbID string, ids []string) ([]string, error) {
	return r.deleteNodes(ctx, kbID, ids, true, true)
}

func (r *NodeRepository) deleteNodes(ctx context.Context, kbID string, ids []string, enqueueRagDelete, markGitHubSyncPendingPublish bool) ([]string, error) {
	docIDs := make([]string, 0)
	if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// recursively collect all child node IDs
		allIDs := r.collectAllChildNodeIDs(tx, kbID, ids)

		var nodes []*domain.Node
		if err := tx.Model(&domain.Node{}).
			Where("id IN ?", allIDs).
			Where("kb_id = ?", kbID).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "doc_id"}}}).
			Delete(&nodes).Error; err != nil {
			return err
		}
		// backup node releases before deletion
		if err := r.backupNodeReleasesTx(tx, allIDs); err != nil {
			return err
		}

		// delete node release
		var nodeReleases []*domain.NodeRelease
		if err := tx.Model(&domain.NodeRelease{}).
			Where("node_id IN ?", allIDs).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "doc_id"}}}).
			Delete(&nodeReleases).Error; err != nil {
			return err
		}
		for _, node := range nodes {
			if node.DocID != "" {
				docIDs = append(docIDs, node.DocID)
			}
		}
		for _, nodeRelease := range nodeReleases {
			if nodeRelease.DocID != "" {
				docIDs = append(docIDs, nodeRelease.DocID)
			}
		}
		docIDs = lo.Uniq(docIDs)
		if enqueueRagDelete && len(docIDs) > 0 {
			requestID := uuid.NewString()
			delReqs := make([]*domain.NodeReleaseVectorRequest, 0, len(docIDs))
			for _, docID := range docIDs {
				delReqs = append(delReqs, &domain.NodeReleaseVectorRequest{
					KBID:      kbID,
					DocID:     docID,
					Action:    "delete",
					RequestID: requestID,
				})
			}
			if err := EnqueueRagJobsTx(tx, delReqs); err != nil {
				return err
			}
		}
		if markGitHubSyncPendingPublish {
			if err := markGitHubSyncPendingPublishTx(tx, kbID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return docIDs, nil
}

func (r *NodeRepository) backupNodeReleasesTx(tx *gorm.DB, nodeIDs []string) error {
	var nodeReleases []*domain.NodeRelease
	if err := tx.Model(&domain.NodeRelease{}).
		Where("node_id IN ?", nodeIDs).
		Find(&nodeReleases).Error; err != nil {
		return err
	}
	if len(nodeReleases) == 0 {
		return nil
	}
	now := time.Now()
	backups := make([]*domain.NodeReleaseBackup, len(nodeReleases))
	for i, nr := range nodeReleases {
		backups[i] = &domain.NodeReleaseBackup{
			ID:          nr.ID,
			KBID:        nr.KBID,
			PublisherId: nr.PublisherId,
			EditorId:    nr.EditorId,
			NodeID:      nr.NodeID,
			DocID:       nr.DocID,
			Type:        nr.Type,
			Name:        nr.Name,
			Meta:        nr.Meta,
			Content:     nr.Content,
			Position:    nr.Position,
			ParentID:    nr.ParentID,
			DeletedAt:   now,
			CreatedAt:   nr.CreatedAt,
			UpdatedAt:   nr.UpdatedAt,
		}
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&backups, 500).Error
}

// collectAllChildNodeIDs recursively collects all child node IDs for the given parent IDs
func (r *NodeRepository) collectAllChildNodeIDs(tx *gorm.DB, kbID string, parentIDs []string) []string {
	allIDs := make([]string, 0)
	allIDs = append(allIDs, parentIDs...)

	currentParentIDs := parentIDs
	for len(currentParentIDs) > 0 {
		var childIDs []string
		if err := tx.Model(&domain.Node{}).
			Where("parent_id IN ?", currentParentIDs).
			Where("kb_id = ?", kbID).
			Select("id").
			Find(&childIDs).Error; err != nil {
			break
		}

		if len(childIDs) == 0 {
			break
		}

		allIDs = append(allIDs, childIDs...)
		currentParentIDs = childIDs
	}

	return lo.Uniq(allIDs)
}

func (r *NodeRepository) GetNodeByID(ctx context.Context, id string) (*domain.Node, error) {
	var node *domain.Node
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("id = ?", id).
		First(&node).Error; err != nil {
		return nil, err
	}
	return node, nil
}

// GetNodesByIDs retrieves nodes by their IDs
func (r *NodeRepository) GetNodesByIDs(ctx context.Context, ids []string) (map[string]*domain.Node, error) {
	if len(ids) == 0 {
		return make(map[string]*domain.Node), nil
	}
	var nodes []*domain.Node
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("id IN ?", ids).
		Find(&nodes).Error; err != nil {
		return nil, err
	}
	nodesMap := make(map[string]*domain.Node, len(nodes))
	for _, node := range nodes {
		nodesMap[node.ID] = node
	}
	return nodesMap, nil
}

// buildNodePath builds the directory path for a node release by traversing up the parent hierarchy (max 5 levels)
func (r *NodeRepository) buildNodePath(ctx context.Context, kbID string, nodeRelease *domain.NodeRelease) (string, error) {
	// Build path by traversing up max 5 levels
	var pathParts []string
	currentParentNodeID := nodeRelease.ParentID

	// Traverse up the parent hierarchy, max 5 levels
	for i := 0; i < 5 && currentParentNodeID != ""; i++ {
		// Get the parent node release (ordered by created time to get the latest)
		var parentNodeRelease domain.NodeRelease
		if err := r.db.WithContext(ctx).
			Model(&domain.NodeRelease{}).
			Where("node_id = ? AND kb_id = ?", currentParentNodeID, kbID).
			Select("id, node_id, parent_id, name, type").
			Order("created_at DESC").
			First(&parentNodeRelease).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				break
			}
			return "", err
		}

		// Prepend current node name to path if it's a folder
		if parentNodeRelease.Type == domain.NodeTypeFolder {
			pathParts = append(pathParts, parentNodeRelease.Name)
		}

		// Move to parent's parent
		currentParentNodeID = parentNodeRelease.ParentID
	}

	// Build the final path
	if len(pathParts) == 0 {
		return "/", nil
	}

	mutable.Reverse(pathParts)
	path := "/" + strings.Join(pathParts, "/") + "/"
	return path, nil
}

func (r *NodeRepository) GetNodeNameByNodeIDs(ctx context.Context, ids []string) (map[string]string, error) {
	nodesMap := make(map[string]string)
	for _, chunk := range lo.Chunk(ids, 1000) {
		var nodes []*domain.Node
		if err := r.db.WithContext(ctx).
			Model(&domain.Node{}).
			Where("id IN ?", chunk).
			Select("id, name").
			Find(&nodes).Error; err != nil {
			return nil, err
		}
		for _, node := range nodes {
			nodesMap[node.ID] = node.Name
		}
	}
	return nodesMap, nil
}

func (r *NodeRepository) GetNodeReleaseByID(ctx context.Context, id string) (*domain.NodeRelease, error) {
	var nodeRelease *domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("id = ?", id).
		First(&nodeRelease).Error; err != nil {
		return nil, err
	}
	return nodeRelease, nil
}

func (r *NodeRepository) GetLatestNodeReleaseByNodeID(ctx context.Context, nodeID string) (*domain.NodeRelease, error) {
	var nodeRelease *domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("node_id = ?", nodeID).
		Order("updated_at DESC").
		First(&nodeRelease).Error; err != nil {
		return nil, err
	}
	return nodeRelease, nil
}

func (r *NodeRepository) GetLatestNodeReleaseWithPublishAccount(ctx context.Context, nodeID string) (*domain.NodeReleaseWithPublisher, error) {
	var nodeRelease *domain.NodeReleaseWithPublisher
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Select("node_releases.id, node_releases.publisher_id, users.account as publisher_account").
		Joins("left join users on users.id = node_releases.publisher_id").
		Where("node_releases.node_id = ?", nodeID).
		Order("node_releases.updated_at DESC").
		Find(&nodeRelease).Error; err != nil {
		return nil, err
	}
	return nodeRelease, nil
}

func (r *NodeRepository) GetProNodeReleaseList(ctx context.Context, req *domain.GetNodeReleaseListReq) ([]*domain.NodeReleaseListItem, error) {
	items := make([]*domain.NodeReleaseListItem, 0)
	if err := r.db.WithContext(ctx).
		Table("kb_release_node_releases AS krnr").
		Select(`
			nr.id,
			nr.node_id,
			nr.name,
			nr.meta,
			nr.updated_at,
			n.creator_id AS creator_id,
			creator.account AS creator_account,
			nr.editor_id AS editor_id,
			editor.account AS editor_account,
			nr.publisher_id AS publisher_id,
			publisher.account AS publisher_account,
			kr.id AS release_id,
			kr.tag AS release_name,
			kr.message AS release_message
		`).
		Joins("INNER JOIN node_releases AS nr ON nr.id = krnr.node_release_id").
		Joins("INNER JOIN kb_releases AS kr ON kr.id = krnr.release_id").
		Joins("LEFT JOIN nodes AS n ON n.id = krnr.node_id").
		Joins("LEFT JOIN users AS creator ON creator.id = n.creator_id").
		Joins("LEFT JOIN users AS editor ON editor.id = nr.editor_id").
		Joins("LEFT JOIN users AS publisher ON publisher.id = nr.publisher_id").
		Where("krnr.kb_id = ?", req.KBID).
		Where("krnr.node_id = ?", req.NodeID).
		Order("kr.created_at DESC").
		Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

func (r *NodeRepository) GetProNodeReleaseDetail(ctx context.Context, kbID, releaseID string) (*domain.GetNodeReleaseDetailResp, error) {
	item := &domain.GetNodeReleaseDetailResp{}
	if err := r.db.WithContext(ctx).
		Table("node_releases AS nr").
		Select(`
			nr.node_id,
			nr.name,
			nr.content,
			nr.meta,
			n.creator_id AS creator_id,
			creator.account AS creator_account,
			nr.editor_id AS editor_id,
			editor.account AS editor_account,
			nr.publisher_id AS publisher_id,
			publisher.account AS publisher_account
		`).
		Joins("LEFT JOIN nodes AS n ON n.id = nr.node_id").
		Joins("LEFT JOIN users AS creator ON creator.id = n.creator_id").
		Joins("LEFT JOIN users AS editor ON editor.id = nr.editor_id").
		Joins("LEFT JOIN users AS publisher ON publisher.id = nr.publisher_id").
		Where("nr.kb_id = ?", kbID).
		Where("nr.id = ?", releaseID).
		First(item).Error; err != nil {
		return nil, err
	}
	return item, nil
}

func (r *NodeRepository) GetPrevNodeReleaseByID(ctx context.Context, kbID, releaseID string) (*domain.NodeRelease, error) {
	var current domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("kb_id = ?", kbID).
		Where("id = ?", releaseID).
		First(&current).Error; err != nil {
		return nil, err
	}

	var prev domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("kb_id = ?", current.KBID).
		Where("node_id = ?", current.NodeID).
		Where("(updated_at < ?) OR (updated_at = ? AND id < ?)", current.UpdatedAt, current.UpdatedAt, current.ID).
		Order("updated_at DESC, id DESC").
		First(&prev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &prev, nil
}

func (r *NodeRepository) RollbackNodeRelease(ctx context.Context, kbID, releaseID, editorID string) (string, error) {
	nodeID := ""
	if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var nodeRelease domain.NodeRelease
		if err := tx.WithContext(ctx).
			Model(&domain.NodeRelease{}).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("kb_id = ?", kbID).
			Where("id = ?", releaseID).
			First(&nodeRelease).Error; err != nil {
			return err
		}

		var node domain.Node
		if err := tx.WithContext(ctx).
			Model(&domain.Node{}).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("kb_id = ?", kbID).
			Where("id = ?", nodeRelease.NodeID).
			First(&node).Error; err != nil {
			return err
		}

		var sourceVersion *string
		var latestNodeRelease domain.NodeRelease
		if err := tx.WithContext(ctx).
			Model(&domain.NodeRelease{}).
			Select("id").
			Where("kb_id = ?", kbID).
			Where("node_id = ?", nodeRelease.NodeID).
			Order("updated_at DESC, id DESC").
			First(&latestNodeRelease).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		} else {
			latestReleaseID := latestNodeRelease.ID
			sourceVersion = &latestReleaseID
		}

		if err := tx.WithContext(ctx).
			Model(&domain.Node{}).
			Where("kb_id = ?", kbID).
			Where("id = ?", nodeRelease.NodeID).
			Updates(map[string]any{
				"type":      nodeRelease.Type,
				"name":      nodeRelease.Name,
				"content":   nodeRelease.Content,
				"meta":      nodeRelease.Meta,
				"parent_id": nodeRelease.ParentID,
				"position":  nodeRelease.Position,
				"status":    domain.NodeStatusDraft,
				"editor_id": editorID,
				"edit_time": time.Now(),
			}).Error; err != nil {
			return err
		}

		targetVersion := nodeRelease.ID
		detail, err := json.Marshal(map[string]any{
			"release_id":      nodeRelease.ID,
			"node_release_id": nodeRelease.ID,
			"node_id":         nodeRelease.NodeID,
			"editor_id":       editorID,
			"publisher_id":    nodeRelease.PublisherId,
			"source": map[string]any{
				"flow": "RollbackNodeRelease",
			},
		})
		if err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Create(&domain.NodeReleaseAudit{
			KBID:           kbID,
			NodeID:         nodeRelease.NodeID,
			Action:         domain.NodeReleaseAuditActionRollback,
			OperatorUserID: editorID,
			SourceVersion:  sourceVersion,
			TargetVersion:  &targetVersion,
			Detail:         detail,
		}).Error; err != nil {
			return err
		}

		nodeID = nodeRelease.NodeID
		return nil
	}); err != nil {
		return "", err
	}
	return nodeID, nil
}

// GetNodeReleaseWithDirPathByID gets a node release by ID and includes its directory path
func (r *NodeRepository) GetNodeReleaseWithDirPathByID(ctx context.Context, id string) (*domain.NodeReleaseWithDirPath, error) {
	// First get the node release
	var nodeRelease *domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("id = ?", id).
		First(&nodeRelease).Error; err != nil {
		return nil, err
	}
	// don't build path for folders
	if nodeRelease != nil && nodeRelease.Type == domain.NodeTypeFolder {
		return &domain.NodeReleaseWithDirPath{
			NodeRelease: nodeRelease,
		}, nil
	}

	// Build the directory path
	path, err := r.buildNodePath(ctx, nodeRelease.KBID, nodeRelease)
	if err != nil {
		r.logger.Error("failed to build node path", log.String("id", id), log.Error(err))
	}

	// Return the extended struct with path information
	return &domain.NodeReleaseWithDirPath{
		NodeRelease: nodeRelease,
		Path:        path,
	}, nil
}

func (r *NodeRepository) GetNodeReleasesByDocIDs(ctx context.Context, ids []string) (map[string]*domain.NodeRelease, error) {
	var nodeReleases []*domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("doc_id IN ?", ids).
		Find(&nodeReleases).Error; err != nil {
		return nil, err
	}
	nodesMap := make(map[string]*domain.NodeRelease)
	for _, nodeRelease := range nodeReleases {
		nodesMap[nodeRelease.DocID] = nodeRelease
	}
	return nodesMap, nil
}

// NodeReleaseWithPath represents a node release with path information
type NodeReleaseWithPath struct {
	*domain.NodeRelease
	PathIDs   []string `json:"path_ids"`
	PathNames []string `json:"path_names"`
	Depth     int      `json:"depth"`
}

// GetNodeReleasesWithPathsByDocIDs retrieving node releases with path information
func (r *NodeRepository) GetNodeReleasesWithPathsByDocIDs(ctx context.Context, ids []string) (map[string]*NodeReleaseWithPath, error) {
	if len(ids) == 0 {
		return make(map[string]*NodeReleaseWithPath), nil
	}

	// 1. 查询节点基本信息
	var nodeReleases []*domain.NodeRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("doc_id IN ?", ids).
		Find(&nodeReleases).Error; err != nil {
		return nil, err
	}

	if len(nodeReleases) == 0 {
		return make(map[string]*NodeReleaseWithPath), nil
	}

	docIDs := lo.Map(nodeReleases, func(release *domain.NodeRelease, i int) string {
		return release.DocID
	})

	// 2. 批量查询路径
	paths, err := r.getNodePathsBatch(ctx, docIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to get paths: %w", err)
	}

	// 3. 组装结果
	result := make(map[string]*NodeReleaseWithPath, len(nodeReleases))
	for _, nr := range nodeReleases {
		nrWithPath := &NodeReleaseWithPath{
			NodeRelease: nr,
		}

		if path, ok := paths[nr.DocID]; ok {
			nrWithPath.PathIDs = path.PathIDs
			nrWithPath.PathNames = path.PathNames
			nrWithPath.Depth = path.Depth
		}

		result[nr.DocID] = nrWithPath
	}

	return result, nil
}

// NodePathInfo contains path information for a node
type NodePathInfo struct {
	DocID     string
	PathIDs   []string
	PathNames []string
	Depth     int
}

// getNodePathsBatch batch query node paths
func (r *NodeRepository) getNodePathsBatch(ctx context.Context, docIDs []string) (map[string]*NodePathInfo, error) {
	type pathResult struct {
		DocID     string         `gorm:"column:doc_id"`
		PathIDs   pq.StringArray `gorm:"column:path_ids;type:text[]"`
		PathNames pq.StringArray `gorm:"column:path_names;type:text[]"`
		Depth     int            `gorm:"column:depth"`
	}

	var results []pathResult

	query := `
		WITH RECURSIVE node_paths AS (
			SELECT
				node_id,
				parent_id,
				name,
				doc_id as root_doc_id,
				ARRAY[node_id] as path_ids,
				ARRAY[name] as path_names,
				1 as depth
			FROM node_releases
			WHERE doc_id = ANY($1)

			UNION ALL

			SELECT
				n.node_id,
				n.parent_id,
				n.name,
				np.root_doc_id,
				n.node_id || np.path_ids,
				n.name || np.path_names,
				np.depth + 1
			FROM node_releases n
			INNER JOIN node_paths np ON n.node_id = np.parent_id
			WHERE np.depth < 20 AND n.doc_id != ''
		)
		SELECT
			root_doc_id as doc_id,
			path_ids,
			path_names,
			depth
		FROM node_paths
		WHERE parent_id IS NULL OR parent_id = ''
	`

	if err := r.db.WithContext(ctx).
		Raw(query, pq.Array(docIDs)).
		Scan(&results).Error; err != nil {
		return nil, err
	}

	// 转换为map
	pathMap := make(map[string]*NodePathInfo, len(results))
	for _, res := range results {
		pathMap[res.DocID] = &NodePathInfo{
			DocID:     res.DocID,
			PathIDs:   res.PathIDs,
			PathNames: res.PathNames,
			Depth:     res.Depth,
		}
	}

	return pathMap, nil
}

// GetRecommendNodeListByIDs get node list by ids
func (r *NodeRepository) GetRecommendNodeListByIDs(ctx context.Context, kbID string, releaseID string, ids []string) ([]*domain.RecommendNodeListResp, error) {
	var nodes []*domain.RecommendNodeListResp
	if err := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Joins("LEFT JOIN node_releases ON node_releases.id = kb_release_node_releases.node_release_id").
		Joins("LEFT JOIN nodes ON nodes.id = node_releases.node_id").
		Where("node_releases.kb_id = ?", kbID).
		Where("kb_release_node_releases.release_id = ?", releaseID).
		Where("node_releases.node_id IN ?", ids).
		Select("node_releases.node_id as id, node_releases.name, node_releases.type, node_releases.meta->>'summary' as summary, node_releases.meta->>'emoji' as emoji, node_releases.parent_id, node_releases.position, nodes.permissions").
		Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

// GetRecommendNodeListByNavIDs get node list by nav ids
func (r *NodeRepository) GetRecommendNodeListByNavIDs(ctx context.Context, kbID string, releaseID string, navIds []string) ([]*domain.RecommendNodeListResp, error) {
	var nodes []*domain.RecommendNodeListResp
	if err := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Joins("LEFT JOIN node_releases ON node_releases.id = kb_release_node_releases.node_release_id").
		Joins("LEFT JOIN nodes ON nodes.id = node_releases.node_id").
		Where("node_releases.kb_id = ?", kbID).
		Where("kb_release_node_releases.release_id = ?", releaseID).
		Where("nodes.nav_id IN ?", navIds).
		Select("node_releases.node_id as id, node_releases.name, node_releases.type, node_releases.meta->>'summary' as summary, node_releases.meta->>'emoji' as emoji, node_releases.parent_id, node_releases.position, nodes.permissions, nodes.nav_id").
		Order("node_releases.position ASC").
		Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

func (r *NodeRepository) GetRecommendNodeListByParentIDs(ctx context.Context, kbID string, releaseID string, parentIDs []string) (map[string][]*domain.RecommendNodeListResp, error) {
	var nodes []*domain.RecommendNodeListResp
	if err := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Joins("LEFT JOIN node_releases ON node_releases.id = kb_release_node_releases.node_release_id").
		Joins("LEFT JOIN nodes ON nodes.id = node_releases.node_id").
		Where("node_releases.kb_id = ?", kbID).
		Where("kb_release_node_releases.release_id = ?", releaseID).
		Where("node_releases.parent_id IN ?", parentIDs).
		Where("node_releases.type != ?", domain.NodeTypeFolder).
		Select("node_releases.node_id as id, node_releases.name, node_releases.type, node_releases.meta->>'summary' as summary, node_releases.meta->>'emoji' as emoji, node_releases.parent_id, node_releases.position, nodes.permissions").
		Find(&nodes).Error; err != nil {
		return nil, err
	}
	nodesMap := make(map[string][]*domain.RecommendNodeListResp)
	for _, node := range nodes {
		if _, ok := nodesMap[node.ParentID]; !ok {
			nodesMap[node.ParentID] = make([]*domain.RecommendNodeListResp, 0)
		}
		nodesMap[node.ParentID] = append(nodesMap[node.ParentID], node)
	}
	return nodesMap, nil
}

// GetNodeReleaseListByKBID get node list by kb id
func (r *NodeRepository) GetNodeReleaseListByKBID(ctx context.Context, kbID string) ([]*domain.ShareNodeListItemResp, error) {
	// get kb release
	var kbRelease *domain.KBRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.KBRelease{}).
		Where("kb_id = ?", kbID).
		Order("created_at DESC").
		First(&kbRelease).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}

	var nodes []*domain.ShareNodeListItemResp
	qs := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Joins("LEFT JOIN node_releases ON node_releases.id = kb_release_node_releases.node_release_id").
		Joins("LEFT JOIN nodes ON nodes.id = kb_release_node_releases.node_id").
		Where("kb_release_node_releases.kb_id = ?", kbID).
		Where("kb_release_node_releases.release_id = ?", kbRelease.ID).
		Where("nodes.permissions->>'visible' != ?", consts.NodeAccessPermClosed).
		// meta 取发布快照而非 nodes 草稿：nodes.meta 的 summary/translations 在
		// 编辑保存后即更新，未发布内容会经 share 列表公开泄露
		Select("node_releases.node_id as id, node_releases.name, node_releases.type, node_releases.parent_id, nodes.position, node_releases.meta->>'emoji' as emoji, node_releases.updated_at, nodes.permissions, node_releases.meta as meta, kb_release_node_releases.nav_id")

	if err := qs.Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

func (r *NodeRepository) GetNodeReleaseDetailByKBIDAndID(ctx context.Context, kbID, id string) (*shareV1.ShareNodeDetailResp, error) {
	// get kb release
	var kbRelease *domain.KBRelease
	if err := r.db.WithContext(ctx).
		Model(&domain.KBRelease{}).
		Where("kb_id = ?", kbID).
		Order("created_at DESC").
		First(&kbRelease).Error; err != nil {
		return nil, err
	}

	var node shareV1.ShareNodeDetailResp
	if err := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Select("node_releases.*, nodes.permissions, nodes.creator_id").
		Joins("LEFT JOIN node_releases ON node_releases.id = kb_release_node_releases.node_release_id").
		Joins("LEFT JOIN nodes ON nodes.id = kb_release_node_releases.node_id").
		Where("kb_release_node_releases.release_id = ?", kbRelease.ID).
		Where("node_releases.node_id = ?", id).
		Where("node_releases.kb_id = ?", kbID).
		First(&node).Error; err != nil {
		return nil, err
	}
	return &node, nil
}

func (r *NodeRepository) MoveNodeBetween(ctx context.Context, id, parentID, prevID, nextID, kbId string) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		var prevPos, maxPos float64 = 0, domain.MaxPosition
		if prevID != "" {
			var prevNode *domain.Node
			if err := tx.Model(&domain.Node{}).
				Where("id = ?", prevID).
				Where("kb_id = ?", kbId).
				Where("parent_id = ?", parentID).
				Select("position, parent_id").
				First(&prevNode).Error; err != nil {
				return err
			}
			prevPos = prevNode.Position
		}
		if nextID != "" {
			var nextNode *domain.Node
			if err := tx.Model(&domain.Node{}).
				Where("id = ?", nextID).
				Where("parent_id = ?", parentID).
				Where("kb_id = ?", kbId).
				Select("position, parent_id").
				First(&nextNode).Error; err != nil {
				return err
			}
			maxPos = nextNode.Position
		}

		node, err := r.GetNodeByID(ctx, id)
		if err != nil {
			return err
		}

		newPos := prevPos + (maxPos-prevPos)/2.0
		if newPos-prevPos < domain.MinPositionGap {
			if err := r.reorderPositionsByParentID(tx, node.KBID, parentID); err != nil {
				return err
			}
		}

		// 更新必须限定 KB：GetNodeByID 无 kb 过滤，缺失时持 A-KB 权限可移动 B-KB 文档
		querySet := tx.Model(&domain.Node{}).Where("id = ? AND kb_id = ?", id, kbId).Update("position", newPos).Update("parent_id", parentID)

		if node.Status == domain.NodeStatusPublished {
			querySet = querySet.Update("status", domain.NodeStatusDraft)
		}

		return querySet.Error
	})
}

// UpdateNodeDocID update node doc id
func (r *NodeRepository) UpdateNodeDocID(ctx context.Context, id, docID string) error {
	return r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Omit("updated_at").
		Where("id = ?", id).
		Updates(map[string]any{
			"doc_id": docID,
		}).Error
}

// UpdateNodeReleaseDocID update node release doc id
func (r *NodeRepository) UpdateNodeReleaseDocID(ctx context.Context, id, docID string) error {
	return r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Omit("updated_at").
		Where("id = ?", id).
		Updates(map[string]any{
			"doc_id": docID,
		}).Error
}

func (r *NodeRepository) UpdateNodeSummary(ctx context.Context, kbID, nodeID, summary, contentKey, requestID string) error {
	metaExpr := "jsonb_set(COALESCE(meta, '{}'::jsonb), '{summary}', to_jsonb(?::text))"
	args := []any{summary}
	if contentKey != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_summary_content_key}', to_jsonb(?::text))"
		args = append(args, contentKey)
	}
	if requestID != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_summary_request_id}', to_jsonb(?::text))"
		args = append(args, requestID)
	}
	result := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ? AND id = ?", kbID, nodeID).
		Updates(map[string]any{
			"meta":   gorm.Expr(metaExpr, args...),
			"status": gorm.Expr("CASE WHEN status = ? THEN ? ELSE status END", domain.NodeStatusPublished, domain.NodeStatusDraft),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// UpdateNodeSummaryIfMatch 在回写摘要前核对节点正文与原摘要未被并发修改，并检查 RowsAffected（F21）。
func (r *NodeRepository) UpdateNodeSummaryIfMatch(
	ctx context.Context,
	kbID, nodeID, expectedContent, expectedSummary, summary, contentKey, requestID string,
) error {
	metaExpr := "jsonb_set(COALESCE(meta, '{}'::jsonb), '{summary}', to_jsonb(?::text))"
	args := []any{summary}
	if contentKey != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_summary_content_key}', to_jsonb(?::text))"
		args = append(args, contentKey)
	}
	if requestID != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_summary_request_id}', to_jsonb(?::text))"
		args = append(args, requestID)
	}
	result := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ? AND id = ? AND content = ? AND COALESCE(meta->>'summary', '') = ?",
			kbID, nodeID, expectedContent, expectedSummary).
		Updates(map[string]any{
			"meta":   gorm.Expr(metaExpr, args...),
			"status": gorm.Expr("CASE WHEN status = ? THEN ? ELSE status END", domain.NodeStatusPublished, domain.NodeStatusDraft),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNodeSummaryConflict
	}
	return nil
}

func (r *NodeRepository) UpdateNodeReleaseVectorState(ctx context.Context, id, contentKey, requestID string) error {
	metaExpr := "COALESCE(meta, '{}'::jsonb)"
	args := make([]any, 0, 2)
	if contentKey != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_vector_content_key}', to_jsonb(?::text))"
		args = append(args, contentKey)
	}
	if requestID != "" {
		metaExpr = "jsonb_set(" + metaExpr + ", '{last_vector_request_id}', to_jsonb(?::text))"
		args = append(args, requestID)
	}
	if len(args) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Omit("updated_at").
		Where("id = ?", id).
		Updates(map[string]any{
			"meta": gorm.Expr(metaExpr, args...),
		}).Error
}

func (r *NodeRepository) IsLatestNodeRelease(ctx context.Context, nodeID, nodeReleaseID string) (bool, error) {
	var latestID string
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Where("node_id = ?", nodeID).
		Order("updated_at DESC").
		Limit(1).
		Pluck("id", &latestID).Error; err != nil {
		return false, err
	}
	return latestID == nodeReleaseID, nil
}

func (r *NodeRepository) UpdateNodeStatus(ctx context.Context, kbID, nodeID string, nodeStatus domain.NodeStatus) error {
	return r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ? AND id = ?", kbID, nodeID).
		Updates(map[string]any{
			"status": nodeStatus,
		}).Error
}

// traverse all nodes by pg cursor
func (r *NodeRepository) TraverseNodesByCursor(ctx context.Context, callback func(*domain.NodeRelease) error) error {
	rows, err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Select("DISTINCT ON (node_id) id, node_id, kb_id").
		Order("node_id, updated_at DESC").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var nodeRelease domain.NodeRelease
		if err := r.db.ScanRows(rows, &nodeRelease); err != nil {
			return err
		}
		if err := callback(&nodeRelease); err != nil {
			return err
		}
	}

	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

// CreateNodeReleases create node releases
func (r *NodeRepository) CreateNodeReleases(ctx context.Context, kbID, userId string, nodeIDs []string) ([]string, error) {
	return r.createNodeReleases(ctx, kbID, userId, nodeIDs, false)
}

// CreateNodeReleasesAndEnqueueRagJobs 在同一 PG 事务中完成节点发布、写 release/audit 并入队 rag_jobs，
// 避免节点已标记 Published 但 rag_jobs 未入队的割裂状态。
func (r *NodeRepository) CreateNodeReleasesAndEnqueueRagJobs(ctx context.Context, kbID, userId string, nodeIDs []string) ([]string, error) {
	return r.createNodeReleases(ctx, kbID, userId, nodeIDs, true)
}

func (r *NodeRepository) createNodeReleases(ctx context.Context, kbID, userId string, nodeIDs []string, enqueueRagJobs bool) ([]string, error) {
	var releaseIDs []string
	if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		releaseIDs, err = createNodeReleasesTx(tx, kbID, userId, nodeIDs, enqueueRagJobs)
		return err
	}); err != nil {
		return nil, err
	}
	return releaseIDs, nil
}

// createNodeReleasesTx 在调用方事务内完成节点发布、release/audit 写入及可选 rag_jobs 入队（F4 共用）。
func createNodeReleasesTx(tx *gorm.DB, kbID, userId string, nodeIDs []string, enqueueRagJobs bool) ([]string, error) {
	releaseIDs := make([]string, 0)
	var updatedNodes []*domain.Node
	if err := tx.Model(&domain.Node{}).
		Where("kb_id = ?", kbID).
		Where("id IN ?", nodeIDs).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Find(&updatedNodes).Error; err != nil {
		return nil, err
	}
	if len(updatedNodes) == 0 {
		return releaseIDs, nil
	}

	nodeIDList := lo.Map(updatedNodes, func(node *domain.Node, _ int) string {
		return node.ID
	})
	if err := tx.Model(&domain.Node{}).
		Where("kb_id = ?", kbID).
		Where("id IN ?", nodeIDList).
		Update("status", domain.NodeStatusPublished).Error; err != nil {
		return nil, err
	}

	previousReleaseByNodeID := make(map[string]string)
	var previousReleases []*domain.NodeRelease
	if err := tx.Model(&domain.NodeRelease{}).
		Select("DISTINCT ON (node_id) id, node_id").
		Where("kb_id = ?", kbID).
		Where("node_id IN ?", nodeIDList).
		Order("node_id, updated_at DESC, id DESC").
		Find(&previousReleases).Error; err != nil {
		return nil, err
	}
	for _, previousRelease := range previousReleases {
		previousReleaseByNodeID[previousRelease.NodeID] = previousRelease.ID
	}

	nodeReleases := make([]*domain.NodeRelease, len(updatedNodes))
	nodeReleaseAudits := make([]*domain.NodeReleaseAudit, 0, len(updatedNodes))
	for i, updatedNode := range updatedNodes {
		nodeRelease := &domain.NodeRelease{
			ID:          uuid.New().String(),
			KBID:        kbID,
			PublisherId: userId,
			EditorId:    updatedNode.EditorId,
			NodeID:      updatedNode.ID,
			Type:        updatedNode.Type,
			Name:        updatedNode.Name,
			Meta:        updatedNode.Meta,
			Content:     updatedNode.Content,
			ParentID:    updatedNode.ParentID,
			Position:    updatedNode.Position,
			CreatedAt:   updatedNode.CreatedAt,
			UpdatedAt:   time.Now(),
		}
		nodeReleases[i] = nodeRelease
		releaseIDs = append(releaseIDs, nodeRelease.ID)

		targetVersion := nodeRelease.ID
		var sourceVersion *string
		if previousReleaseID, ok := previousReleaseByNodeID[updatedNode.ID]; ok && previousReleaseID != "" {
			previousReleaseIDCopy := previousReleaseID
			sourceVersion = &previousReleaseIDCopy
		}
		detail, err := json.Marshal(map[string]any{
			"release_id":      nodeRelease.ID,
			"node_release_id": nodeRelease.ID,
			"node_id":         updatedNode.ID,
			"editor_id":       updatedNode.EditorId,
			"publisher_id":    userId,
			"source": map[string]any{
				"flow": "CreateNodeReleases",
			},
		})
		if err != nil {
			return nil, err
		}
		nodeReleaseAudits = append(nodeReleaseAudits, &domain.NodeReleaseAudit{
			KBID:           kbID,
			NodeID:         updatedNode.ID,
			Action:         domain.NodeReleaseAuditActionPublish,
			OperatorUserID: userId,
			SourceVersion:  sourceVersion,
			TargetVersion:  &targetVersion,
			Detail:         detail,
		})
	}

	if err := tx.CreateInBatches(&nodeReleases, 100).Error; err != nil {
		return nil, err
	}
	if err := tx.CreateInBatches(nodeReleaseAudits, 100).Error; err != nil {
		return nil, err
	}
	if enqueueRagJobs && len(releaseIDs) > 0 {
		requestID := uuid.NewString()
		ragReqs := make([]*domain.NodeReleaseVectorRequest, 0, len(releaseIDs))
		for _, releaseID := range releaseIDs {
			ragReqs = append(ragReqs, &domain.NodeReleaseVectorRequest{
				KBID:          kbID,
				NodeReleaseID: releaseID,
				Action:        "upsert",
				RequestID:     requestID,
			})
		}
		if err := EnqueueRagJobsTx(tx, ragReqs); err != nil {
			return nil, err
		}
	}
	return releaseIDs, nil
}

// ErrDatasetSwitched 表示普通向量落库期间 KB 的活跃 dataset_id 已被切换，需要按最新 dataset 重试（R2-F3 + G2）。
var ErrDatasetSwitched = errors.New("kb dataset switched during upsert")

// CommitNodeReleaseUpsertParams 封装向量写入落库事务所需参数（F5 / R2-F2 / R2-F3）。
type CommitNodeReleaseUpsertParams struct {
	KBID             string
	NodeID           string
	NodeReleaseID    string
	DocID            string
	TargetDatasetID  string
	OldDatasetID     string
	IsRebuildStaging bool
	DedupeKey        string
	RequestID        string
	Lease            domain.RagJobLease
	WriteChunksTx    func(tx *gorm.DB, latestGroupIDs []int) error
	DeleteOldTx      func(tx *gorm.DB, datasetID string, oldDocIDs []string) error
}

// CommitNodeReleaseUpsertTx 在单个短事务内：
// 1) 校验 rag_jobs 租约仍归属当前 worker+attempt（失租立即放弃写库）；
// 2) 锁 node 行并校验 nodeReleaseID 仍为该节点最新版本（被新版覆盖时放弃写库）；
// 3) 事务锁内重读节点最新 answerable 访问组，避免在建索引回写旧权限覆盖刚刚收紧的 ACL（R2-F2）；
// 4) 核对 KB 当前 dataset_id：若普通写入遇到切库返回 ErrDatasetSwitched 触发按新库重试（R2-F3 + G2）；
// 5) 原子落盘新向量、更新 doc_id/幂等状态、清理旧版本向量并置 rag_info=Succeeded。
func (r *NodeRepository) CommitNodeReleaseUpsertTx(ctx context.Context, p CommitNodeReleaseUpsertParams) (superseded bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := AssertLeaseTx(tx, p.Lease); err != nil {
			return err
		}

		// 锁 node 行串行化同节点的版本状态、最新权限与向量切换
		var node domain.Node
		if err := tx.Model(&domain.Node{}).
			Select("id, permissions").
			Where("id = ? AND kb_id = ?", p.NodeID, p.KBID).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&node).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				superseded = true
				return nil
			}
			return err
		}

		var latestID string
		if err := tx.Model(&domain.NodeRelease{}).
			Where("node_id = ?", p.NodeID).
			Order("updated_at DESC, id DESC").
			Limit(1).
			Pluck("id", &latestID).Error; err != nil {
			return err
		}
		if latestID != p.NodeReleaseID {
			superseded = true
			return nil
		}

		var kb domain.KnowledgeBase
		if err := tx.Model(&domain.KnowledgeBase{}).
			Select("id, dataset_id").
			Where("id = ?", p.KBID).
			First(&kb).Error; err != nil {
			return err
		}

		if p.IsRebuildStaging {
			if p.OldDatasetID != "" && kb.DatasetID != p.OldDatasetID && kb.DatasetID != p.TargetDatasetID {
				// 旧代次重建任务已落后于新切库代次，安全跳过避免污染。
				superseded = true
				return nil
			}
		} else if kb.DatasetID != p.TargetDatasetID {
			// 普通发布写入期间发生零真空切库，回滚并按最新 dataset_id 重试（R2-F3 + G2）。
			return ErrDatasetSwitched
		}

		latestGroupIDs, err := getNodeAuthGroupIdsByNodeIdTx(tx, &node, consts.NodePermNameAnswerable)
		if err != nil {
			return fmt.Errorf("reload node answerable group ids failed: %w", err)
		}

		if p.WriteChunksTx != nil {
			if err := p.WriteChunksTx(tx, latestGroupIDs); err != nil {
				return err
			}
		}

		if err := tx.Model(&domain.NodeRelease{}).
			Omit("updated_at").
			Where("id = ?", p.NodeReleaseID).
			Update("doc_id", p.DocID).Error; err != nil {
			return err
		}

		// 仅向当前活跃 dataset 写入时清理旧 release 向量；向 staging 新 dataset 重建时不动旧活跃索引（F6）。
		if kb.DatasetID == p.TargetDatasetID && p.DeleteOldTx != nil {
			type oldReleaseRow struct {
				ID    string `gorm:"column:id"`
				DocID string `gorm:"column:doc_id"`
			}
			var rows []oldReleaseRow
			if err := tx.Model(&domain.NodeRelease{}).
				Where("node_id = ?", p.NodeID).
				Where("id != ?", p.NodeReleaseID).
				Where("updated_at <= (SELECT updated_at FROM node_releases WHERE id = ?)", p.NodeReleaseID).
				Where("doc_id != ''").
				Clauses(clause.Locking{Strength: "UPDATE"}).
				Select("id, doc_id").
				Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) > 0 {
				oldReleaseIDs := make([]string, 0, len(rows))
				oldDocIDs := make([]string, 0, len(rows))
				for _, row := range rows {
					oldReleaseIDs = append(oldReleaseIDs, row.ID)
					if row.DocID != "" && row.DocID != p.DocID {
						oldDocIDs = append(oldDocIDs, row.DocID)
					}
				}
				oldDocIDs = lo.Uniq(oldDocIDs)
				if len(oldDocIDs) > 0 {
					if err := p.DeleteOldTx(tx, kb.DatasetID, oldDocIDs); err != nil {
						return err
					}
				}
				if err := tx.Model(&domain.NodeRelease{}).
					Where("id IN ?", oldReleaseIDs).
					Omit("updated_at").
					Update("doc_id", "").Error; err != nil {
					return err
				}
			}
		}

		metaExpr := "COALESCE(meta, '{}'::jsonb)"
		args := make([]any, 0, 2)
		if p.DedupeKey != "" {
			metaExpr = "jsonb_set(" + metaExpr + ", '{last_vector_content_key}', to_jsonb(?::text))"
			args = append(args, p.DedupeKey)
		}
		if p.RequestID != "" {
			metaExpr = "jsonb_set(" + metaExpr + ", '{last_vector_request_id}', to_jsonb(?::text))"
			args = append(args, p.RequestID)
		}
		if len(args) > 0 {
			if err := tx.Model(&domain.NodeRelease{}).
				Omit("updated_at").
				Where("id = ?", p.NodeReleaseID).
				Updates(map[string]any{"meta": gorm.Expr(metaExpr, args...)}).Error; err != nil {
				return err
			}
		}

		if err := tx.Model(&domain.Node{}).
			Where("id = ? AND kb_id = ?", p.NodeID, p.KBID).
			Updates(map[string]any{
				"rag_info": domain.RagInfo{
					Status:   consts.NodeRagStatusSucceeded,
					Message:  "indexed in pgvector",
					SyncedAt: time.Now(),
				},
			}).Error; err != nil {
			return err
		}

		return nil
	})
	return superseded, err
}

// MarkNodeRagStatusIfLatestAndLeased 仅当当前作业仍持有租约且 nodeReleaseID 仍为节点最新版本时
// 才写回 nodes.rag_info，防止失租或过期 worker 用 Running/Failed 污染新版节点状态（R2-F8）。
func (r *NodeRepository) MarkNodeRagStatusIfLatestAndLeased(
	ctx context.Context,
	kbID, nodeID, nodeReleaseID string,
	info domain.RagInfo,
) error {
	lease, _ := domain.RagJobLeaseFromContext(ctx)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := AssertLeaseTx(tx, lease); err != nil {
			return err
		}
		if nodeReleaseID != "" {
			var latestID string
			if err := tx.Model(&domain.NodeRelease{}).
				Where("node_id = ?", nodeID).
				Order("updated_at DESC, id DESC").
				Limit(1).
				Pluck("id", &latestID).Error; err != nil {
				return err
			}
			if latestID != "" && latestID != nodeReleaseID {
				return nil
			}
		}
		return tx.Model(&domain.Node{}).
			Where("id = ? AND kb_id = ?", nodeID, kbID).
			Update("rag_info", info).Error
	})
}

// CleanupOldNodeDocIDs 在同一事务内锁定旧版本 release、执行向量清理回调 deleteFn，
// 仅在清理成功后才清空这些 release 的 doc_id，防止删向量失败导致旧 doc_id 丢失无法重试。
func (r *NodeRepository) CleanupOldNodeDocIDs(
	ctx context.Context,
	nodeReleaseID, nodeID string,
	deleteFn func(tx *gorm.DB, docIDs []string) error,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		type oldReleaseRow struct {
			ID    string `gorm:"column:id"`
			DocID string `gorm:"column:doc_id"`
		}
		var rows []oldReleaseRow
		if err := tx.Model(&domain.NodeRelease{}).
			Where("node_id = ?", nodeID).
			Where("id != ?", nodeReleaseID).
			Where("updated_at <= (SELECT updated_at FROM node_releases WHERE id = ?)", nodeReleaseID).
			Where("doc_id != ''").
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id, doc_id").
			Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}

		oldReleaseIDs := make([]string, 0, len(rows))
		docIDs := make([]string, 0, len(rows))
		for _, row := range rows {
			oldReleaseIDs = append(oldReleaseIDs, row.ID)
			if row.DocID != "" {
				docIDs = append(docIDs, row.DocID)
			}
		}
		docIDs = lo.Uniq(docIDs)
		if len(docIDs) > 0 && deleteFn != nil {
			if err := deleteFn(tx, docIDs); err != nil {
				return err
			}
		}

		return tx.Model(&domain.NodeRelease{}).
			Where("id IN ?", oldReleaseIDs).
			Omit("updated_at").
			Update("doc_id", "").Error
	})
}

func (r *NodeRepository) GetOldNodeDocIDsByNodeID(ctx context.Context, nodeReleaseID, nodeID string) ([]string, error) {
	var docIDs []string
	if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// get old doc_ids by node_id
		if err := tx.Model(&domain.NodeRelease{}).
			Where("node_id = ?", nodeID).
			Where("id != ?", nodeReleaseID).
			Where("updated_at <= (SELECT updated_at FROM node_releases WHERE id = ?)", nodeReleaseID).
			Where("doc_id != ''").
			Select("doc_id").
			Find(&docIDs).Error; err != nil {
			return err
		}
		// update node_release.doc_id to ""
		if err := tx.Model(&domain.NodeRelease{}).
			Where("node_id = ?", nodeID).
			Where("id != ?", nodeReleaseID).
			Where("updated_at <= (SELECT updated_at FROM node_releases WHERE id = ?)", nodeReleaseID).
			Omit("updated_at").
			Update("doc_id", "").Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return docIDs, nil
}

func (r *NodeRepository) MoveNodeNav(ctx context.Context, kbID, navID string, nodeIDs []string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		allIDs := r.collectAllChildNodeIDs(tx, kbID, nodeIDs)
		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ? AND id IN ?", kbID, allIDs).
			Update("nav_id", navID).Error; err != nil {
			return err
		}

		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ? AND id IN ?", kbID, allIDs).
			Where("parent_id != ''").
			Where("parent_id NOT IN ?", allIDs).
			Update("parent_id", "").Error; err != nil {
			return err
		}

		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ? AND id IN ?", kbID, allIDs).
			Where("status = ?", domain.NodeStatusPublished).
			Update("status", domain.NodeStatusDraft).Error; err != nil {
			return err
		}
		return nil
	})
}

func (r *NodeRepository) BatchMove(ctx context.Context, req *domain.BatchMoveReq) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		// update node parent_id
		if err := tx.WithContext(ctx).Model(&domain.Node{}).
			Where("kb_id = ?", req.KBID).
			Where("id IN ?", req.IDs).
			Update("parent_id", req.ParentID).
			Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Model(&domain.Node{}).
			Where("kb_id = ?", req.KBID).
			Where("id IN ?", req.IDs).
			Where("status = ?", domain.NodeStatusPublished).
			Update("status", domain.NodeStatusDraft).
			Error; err != nil {
			return err
		}
		return nil
	})
}

// reorderPositionsByParentID 重排所给父节点下的所有子节点
func (r *NodeRepository) reorderPositionsByParentID(tx *gorm.DB, kbID, parentID string) error {
	var nodes []*domain.Node
	if parentID == "" {
		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ?", kbID).
			Where("parent_id IS NULL OR parent_id = ''").
			Order("position").
			Find(&nodes).Error; err != nil {
			return err
		}
	} else {
		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ?", kbID).
			Where("parent_id = ?", parentID).
			Order("position").
			Find(&nodes).Error; err != nil {
			return err
		}
	}
	return r.reorderPositions(tx, nodes)
}

// reorderPositions 重排所给节点
func (r *NodeRepository) reorderPositions(tx *gorm.DB, nodes []*domain.Node) error {
	if len(nodes) == 0 {
		return nil
	}

	basePosition := int64(1000) // 起始位置
	interval := int64(1000)     // 间隔

	updates := make([]map[string]interface{}, len(nodes))
	for i, node := range nodes {
		newPosition := float64(basePosition + int64(i)*interval)
		updates[i] = map[string]interface{}{
			"id":       node.ID,
			"position": newPosition,
		}
	}

	batchSize := 300
	for i := 0; i < len(updates); i += batchSize {
		end := i + batchSize
		if end > len(updates) {
			end = len(updates)
		}
		batch := updates[i:end]

		// 参数化 VALUES（300 行 × 2 参数远低于 PG 65535 上限），
		// 替代 fmt.Sprintf 拼接
		placeholders := make([]string, 0, len(batch))
		args := make([]interface{}, 0, len(batch)*2)
		for j, update := range batch {
			base := j * 2
			placeholders = append(placeholders, fmt.Sprintf("($%d::uuid, $%d::float8)", base+1, base+2))
			args = append(args, update["id"], update["position"])
		}

		sql := "UPDATE nodes SET position = new_values.new_value FROM (VALUES " + strings.Join(placeholders, ", ") + ") AS new_values(id, new_value) WHERE nodes.id = new_values.id"

		if err := tx.Exec(sql, args...).Error; err != nil {
			return err
		}
	}

	return nil
}

// GetNodeIDsByReleaseID get node IDs by release ID
func (r *NodeRepository) GetNodeIDsByReleaseID(ctx context.Context, releaseID string) ([]string, error) {
	var nodeIDs []string
	if err := r.db.WithContext(ctx).
		Model(&domain.KBReleaseNodeRelease{}).
		Where("release_id = ?", releaseID).
		Select("node_id").
		Find(&nodeIDs).Error; err != nil {
		return nil, err
	}
	return nodeIDs, nil
}
func (r *NodeRepository) UpdateNodeByKbID(ctx context.Context, id, kbId string, updateMap map[string]interface{}) error {
	return r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("id = ?", id).
		Where("kb_id = ?", kbId).
		Updates(updateMap).Error
}

func (r *NodeRepository) UpdateNodesByKbID(ctx context.Context, ids []string, kbId string, updateMap map[string]interface{}) error {
	const batchSize = 500 // 批处理大小，避免IN子句过长

	// 如果没有ID需要更新，直接返回
	if len(ids) == 0 {
		return nil
	}

	// 分批处理
	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}

		batch := ids[i:end]
		if err := r.db.WithContext(ctx).
			Model(&domain.Node{}).
			Where("id in (?)", batch).
			Where("kb_id = ?", kbId).
			Updates(updateMap).Error; err != nil {
			return err
		}
	}

	return nil
}

func (r *NodeRepository) UpdateNodeGroupByKbIDAndNodeIds(ctx context.Context, nodeIds []string, groupIds []int, perm consts.NodePermName) error {
	const batchSize = 1000 // 批处理大小，避免IN子句过长

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 分批删除现有的权限记录，防止nodeIds过长
		for i := 0; i < len(nodeIds); i += batchSize {
			end := i + batchSize
			if end > len(nodeIds) {
				end = len(nodeIds)
			}

			batch := nodeIds[i:end]
			if err := tx.Model(&domain.NodeAuthGroup{}).
				Where("node_id in (?) AND perm = ?", batch, perm).
				Delete(&domain.NodeAuthGroup{}).Error; err != nil {
				return err
			}
		}

		// 如果 groupIds 为空，则只执行删除操作
		if len(groupIds) == 0 {
			return nil
		}

		nodeGroups := make([]domain.NodeAuthGroup, 0)
		for i := range nodeIds {
			// 批量插入新的数据
			for index := range groupIds {
				if groupIds[index] == 0 {
					continue
				}
				nodeGroups = append(nodeGroups, domain.NodeAuthGroup{
					NodeID:      nodeIds[i],
					AuthGroupID: groupIds[index],
					Perm:        perm,
				})
			}
		}

		if len(nodeGroups) != 0 {
			if err := tx.Model(&domain.NodeAuthGroup{}).CreateInBatches(&nodeGroups, 100).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *NodeRepository) GetNodeGroupByNodeId(ctx context.Context, nodeId string) ([]domain.NodeGroupDetail, error) {
	nodeGroup := make([]domain.NodeGroupDetail, 0)
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeAuthGroup{}).
		Select("node_auth_groups.node_id, node_auth_groups.auth_group_id, node_auth_groups.perm, auth_groups.name, auth_groups.kb_id, auth_groups.auth_ids").
		Joins("left join auth_groups on auth_groups.id = node_auth_groups.auth_group_id").
		Where("node_auth_groups.node_id = ?", nodeId).
		Scan(&nodeGroup).Error; err != nil {
		return nil, err
	}
	return nodeGroup, nil
}

func (r *NodeRepository) Update(ctx context.Context, id string, m map[string]interface{}) error {
	return r.db.WithContext(ctx).Model(domain.Node{}).Where("id = ?", id).Updates(m).Error
}

func (r *NodeRepository) GetNodeIdByDocId(ctx context.Context, docId string) (string, error) {
	nodeIds := make([]string, 0)
	if err := r.db.WithContext(ctx).Model(domain.NodeRelease{}).
		Where("doc_id = ?", docId).
		Pluck("node_id", &nodeIds).Error; err != nil {
		return "", err
	}
	if len(nodeIds) < 1 {
		return "", fmt.Errorf("node not found for doc_id: %s", docId)
	}
	return nodeIds[0], nil
}

func (r *NodeRepository) GetNodeIdsWithoutStatusByKbId(ctx context.Context, kbId string) ([]string, error) {
	docIds := make([]string, 0)
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Joins("left join node_releases on node_releases.node_id = nodes.id").
		Where("(nodes.rag_info ->> 'status' IS NULL OR nodes.rag_info ->> 'status' = '')").
		Where("nodes.kb_id = ? ", kbId).
		Where("nodes.type = ? ", domain.NodeTypeDocument).
		Where("node_releases.doc_id != '' ").
		Pluck("node_releases.doc_id", &docIds).Error; err != nil {
		return nil, err
	}
	return docIds, nil
}

// GetNodeIdsByDocIds 批量获取 doc_id 到 node_id 的映射
func (r *NodeRepository) GetNodeIdsByDocIds(ctx context.Context, docIds []string) (map[string]string, error) {
	if len(docIds) == 0 {
		return make(map[string]string), nil
	}

	type Result struct {
		DocID  string `gorm:"column:doc_id"`
		NodeID string `gorm:"column:node_id"`
	}

	results := make([]Result, 0)
	if err := r.db.WithContext(ctx).
		Model(&domain.NodeRelease{}).
		Select("doc_id, node_id").
		Where("doc_id IN (?)", docIds).
		Find(&results).Error; err != nil {
		return nil, err
	}

	// 构建 doc_id -> node_id 的映射
	docToNodeMap := make(map[string]string, len(results))
	for _, result := range results {
		docToNodeMap[result.DocID] = result.NodeID
	}

	return docToNodeMap, nil
}

func (r *NodeRepository) DeleteOldNodeReleaseBackups(ctx context.Context, before time.Time) error {
	return r.db.WithContext(ctx).
		Where("deleted_at < ?", before).
		Delete(&domain.NodeReleaseBackup{}).Error
}

func (r *NodeRepository) GetNodeCount(ctx context.Context) (int, error) {
	var count int64
	err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Count(&count).Error
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

func (r *NodeRepository) CountNodeByNavId(ctx context.Context, kbId, navId string) (int64, error) {
	var count int64
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ?", kbId).
		Where("nav_id = ?", navId).
		Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (r *NodeRepository) GetNodeIDsByNavId(ctx context.Context, kbId, navId string) ([]string, error) {
	var ids []string
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ? AND nav_id = ?", kbId, navId).
		Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

func (r *NodeRepository) GetNodeListByStatus(ctx context.Context, kbId, status, search string) ([]*domain.NodeListItemResp, error) {
	var nodes []*domain.NodeListItemResp
	query := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Joins("LEFT JOIN users cu ON nodes.creator_id = cu.id").
		Joins("LEFT JOIN users eu ON nodes.editor_id = eu.id").
		Where("nodes.kb_id = ?", kbId).
		Select("cu.account AS creator, eu.account AS editor, nodes.editor_id, nodes.nav_id, nodes.rag_info, nodes.creator_id, nodes.id, nodes.permissions, nodes.type, nodes.status, nodes.name, nodes.parent_id, nodes.position, nodes.created_at, nodes.edit_time as updated_at, nodes.meta->>'summary' as summary, nodes.meta->>'emoji' as emoji, nodes.meta->>'content_type' as content_type")

	if search != "" {
		searchPattern := "%" + search + "%"
		query = query.Where("name LIKE ? OR content LIKE ?", searchPattern, searchPattern)
	}

	switch status {
	// 发布后允许可配置的
	case "released":
		query = query.Where("nodes.status IN ?", []domain.NodeStatus{domain.NodeStatusDraft, domain.NodeStatusPublished})
	case "unpublished":
		query = query.Where("nodes.status IN ?", []domain.NodeStatus{domain.NodeStatusUnreleased, domain.NodeStatusDraft})
	case "unstudied":
		query = query.Where("nodes.type = ?", domain.NodeTypeDocument).
			Where("nodes.rag_info->>'status' NOT IN ? OR nodes.rag_info->>'status' IS NULL",
				[]string{string(consts.NodeRagStatusSucceeded), string(consts.NodeRagStatusRunning), string(consts.NodeRagStatusReindexing)})
	}

	if err := query.Find(&nodes).Error; err != nil {
		return nil, err
	}
	return nodes, nil
}

func (r *NodeRepository) GetNodeStats(ctx context.Context, kbId string) (*v1.NodeStatsResp, error) {
	var stats v1.NodeStatsResp

	// Count unpublished documents (status = 0 or 1)
	unpublishedQuery := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ? AND status IN ?", kbId, []domain.NodeStatus{domain.NodeStatusUnreleased, domain.NodeStatusDraft})

	if err := unpublishedQuery.Count(&stats.UnpublishedCount).Error; err != nil {
		return nil, err
	}

	studiedStatuses := []consts.NodeRagInfoStatus{
		consts.NodeRagStatusSucceeded,
		consts.NodeRagStatusRunning,
		consts.NodeRagStatusReindexing,
	}

	unstudiedQuery := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Where("kb_id = ?", kbId).
		Where("nodes.type = ?", domain.NodeTypeDocument).
		Where("rag_info->>'status' NOT IN ? OR rag_info->>'status' IS NULL", studiedStatuses)

	if err := unstudiedQuery.Count(&stats.UnstudiedCount).Error; err != nil {
		return nil, err
	}

	return &stats, nil
}

// ValidateNodesBelongToKB 校验全部节点属于指定 KB，任一不属于即拒绝（跨 KB 写防护）
func (r *NodeRepository) ValidateNodesBelongToKB(ctx context.Context, kbID string, nodeIds []string) error {
	if kbID == "" || len(nodeIds) == 0 {
		return nil
	}
	// 去重：调用方可能传重复 id，IN 计数按去重后比较，避免误拒
	uniq := make([]string, 0, len(nodeIds))
	seen := make(map[string]struct{}, len(nodeIds))
	for _, id := range nodeIds {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return nil
	}
	var count int64
	if err := r.db.WithContext(ctx).Model(&domain.Node{}).
		Where("kb_id = ? AND id IN (?)", kbID, uniq).
		Count(&count).Error; err != nil {
		return fmt.Errorf("validate nodes belong to kb failed: %w", err)
	}
	if count != int64(len(uniq)) {
		return domain.ErrPermissionDenied
	}
	return nil
}

// RevertNodeReleases 补偿发布流程：CreateKBRelease 失败时回退 CreateNodeReleases
// 已提交的结果。回退前先锁节点行并校验最新 release 归属本轮，仅回退归属本轮的节点，
// 且按是否仍有历史 release 恢复为 Draft（曾发布）或 Unreleased（首次发布），绝不一刀切改 Unreleased。
func (r *NodeRepository) RevertNodeReleases(ctx context.Context, kbID string, releaseIDs []string) error {
	if len(releaseIDs) == 0 {
		return nil
	}
	releaseSet := make(map[string]struct{}, len(releaseIDs))
	for _, id := range releaseIDs {
		releaseSet[id] = struct{}{}
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var nodeIDs []string
		if err := tx.Model(&domain.NodeRelease{}).
			Where("kb_id = ? AND id IN (?)", kbID, releaseIDs).
			Distinct().
			Pluck("node_id", &nodeIDs).Error; err != nil {
			return fmt.Errorf("query release node ids failed: %w", err)
		}
		if len(nodeIDs) == 0 {
			return nil
		}

		// 锁定涉及的节点行，防止并发发布或编辑交错。
		var lockedNodes []domain.Node
		if err := tx.Model(&domain.Node{}).
			Where("kb_id = ? AND id IN (?)", kbID, nodeIDs).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Find(&lockedNodes).Error; err != nil {
			return fmt.Errorf("lock nodes for revert failed: %w", err)
		}

		// 检查每个节点当前的最新 release：若已被并发新发布覆盖，则不再回退其状态。
		type latestReleaseRow struct {
			NodeID string `gorm:"column:node_id"`
			ID     string `gorm:"column:id"`
		}
		var latestRows []latestReleaseRow
		if err := tx.Model(&domain.NodeRelease{}).
			Select("DISTINCT ON (node_id) node_id, id").
			Where("kb_id = ? AND node_id IN (?)", kbID, nodeIDs).
			Order("node_id, updated_at DESC, id DESC").
			Find(&latestRows).Error; err != nil {
			return fmt.Errorf("query latest node releases failed: %w", err)
		}
		ownedByThisBatch := make(map[string]bool, len(latestRows))
		for _, row := range latestRows {
			if _, ok := releaseSet[row.ID]; ok {
				ownedByThisBatch[row.NodeID] = true
			}
		}

		if err := tx.Model(&domain.NodeRelease{}).
			Where("kb_id = ? AND id IN (?)", kbID, releaseIDs).
			Delete(&domain.NodeRelease{}).Error; err != nil {
			return fmt.Errorf("delete node releases failed: %w", err)
		}

		// 查询删除本轮 release 后仍残留历史 release 的节点：这类节点之前发布过，应恢复为 Draft。
		var remainingNodeIDs []string
		if err := tx.Model(&domain.NodeRelease{}).
			Where("kb_id = ? AND node_id IN (?)", kbID, nodeIDs).
			Distinct().
			Pluck("node_id", &remainingNodeIDs).Error; err != nil {
			return fmt.Errorf("query remaining node releases failed: %w", err)
		}
		hasOlderRelease := make(map[string]bool, len(remainingNodeIDs))
		for _, id := range remainingNodeIDs {
			hasOlderRelease[id] = true
		}

		toDraft := make([]string, 0)
		toUnreleased := make([]string, 0)
		for _, node := range lockedNodes {
			if !ownedByThisBatch[node.ID] || node.Status != domain.NodeStatusPublished {
				continue
			}
			if hasOlderRelease[node.ID] {
				toDraft = append(toDraft, node.ID)
			} else {
				toUnreleased = append(toUnreleased, node.ID)
			}
		}
		if len(toDraft) > 0 {
			if err := tx.Model(&domain.Node{}).
				Where("kb_id = ? AND id IN (?)", kbID, toDraft).
				Update("status", domain.NodeStatusDraft).Error; err != nil {
				return fmt.Errorf("revert node status to draft failed: %w", err)
			}
		}
		if len(toUnreleased) > 0 {
			if err := tx.Model(&domain.Node{}).
				Where("kb_id = ? AND id IN (?)", kbID, toUnreleased).
				Update("status", domain.NodeStatusUnreleased).Error; err != nil {
				return fmt.Errorf("revert node status to unreleased failed: %w", err)
			}
		}
		return nil
	})
}

// MergeNodeTranslations 在短事务中锁行重读最新节点及 meta，仅合并本轮新生成的译文语言，
// 不覆盖并发保存的其他语种、人工摘要或 github_sync 等内部字段；若更新 0 行则返回错误。
func (r *NodeRepository) MergeNodeTranslations(
	ctx context.Context,
	kbID, nodeID, userID string,
	newTranslations map[string]domain.NodeTranslationContent,
	overwrite bool,
) (domain.NodeMeta, domain.NodeStatus, []string, error) {
	return r.MergeNodeTranslationsWithContentKey(ctx, kbID, nodeID, userID, newTranslations, overwrite, "", "")
}

// MergeNodeTranslationsWithContentKey 在 MergeNodeTranslations 基础上可选校验源内容版本、租约与记录幂等键（F11 / R2-F8）。
// 若 expectedSourceKey 非空且当前原文已变更，则返回 ErrStaleTranslationSource 拒绝覆写。
func (r *NodeRepository) MergeNodeTranslationsWithContentKey(
	ctx context.Context,
	kbID, nodeID, userID string,
	newTranslations map[string]domain.NodeTranslationContent,
	overwrite bool,
	translateContentKey string,
	expectedSourceKey string,
) (domain.NodeMeta, domain.NodeStatus, []string, error) {
	var mergedMeta domain.NodeMeta
	var finalStatus domain.NodeStatus
	var appliedLanguages []string
	lease, _ := domain.RagJobLeaseFromContext(ctx)

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := AssertLeaseTx(tx, lease); err != nil {
			return err
		}
		var mergeErr error
		mergedMeta, finalStatus, appliedLanguages, mergeErr = mergeNodeTranslationsTx(
			tx, kbID, nodeID, userID, newTranslations, overwrite, translateContentKey, expectedSourceKey,
		)
		return mergeErr
	})
	if err != nil {
		return domain.NodeMeta{}, 0, nil, err
	}
	return mergedMeta, finalStatus, appliedLanguages, nil
}

func mergeNodeTranslationsTx(
	tx *gorm.DB,
	kbID, nodeID, userID string,
	newTranslations map[string]domain.NodeTranslationContent,
	overwrite bool,
	translateContentKey string,
	expectedSourceKey string,
) (domain.NodeMeta, domain.NodeStatus, []string, error) {
	var current domain.Node
	if err := tx.Model(&domain.Node{}).
		Where("id = ? AND kb_id = ?", nodeID, kbID).
		Clauses(clause.Locking{Strength: "UPDATE"}).
		First(&current).Error; err != nil {
		return domain.NodeMeta{}, 0, nil, err
	}

	if expectedSourceKey != "" && NodeSourceContentKey(current.Name, current.Content, current.Meta.Summary) != expectedSourceKey {
		return domain.NodeMeta{}, 0, nil, ErrStaleTranslationSource
	}

	normalized := make(map[string]domain.NodeTranslationContent, len(current.Meta.Translations)+len(newTranslations))
	for lang, tr := range current.Meta.Translations {
		code := utils.NormalizeLanguageCode(lang)
		if code == "" {
			continue
		}
		normalized[code] = tr
	}

	appliedLanguages := make([]string, 0, len(newTranslations))
	for lang, tr := range newTranslations {
		code := utils.NormalizeLanguageCode(lang)
		if code == "" {
			continue
		}
		if !overwrite {
			if existing, ok := normalized[code]; ok &&
				(strings.TrimSpace(existing.Name) != "" || strings.TrimSpace(existing.Content) != "" || strings.TrimSpace(existing.Summary) != "") {
				continue
			}
		}
		normalized[code] = tr
		appliedLanguages = append(appliedLanguages, code)
	}

	mergedMeta := current.Meta
	mergedMeta.Translations = normalized
	if translateContentKey != "" {
		mergedMeta.LastTranslateContentKey = translateContentKey
	}
	finalStatus := current.Status

	if len(appliedLanguages) == 0 && (translateContentKey == "" || current.Meta.LastTranslateContentKey == translateContentKey) {
		return mergedMeta, finalStatus, appliedLanguages, nil
	}

	updateMap := map[string]any{
		"meta":      mergedMeta,
		"editor_id": userID,
	}
	if len(appliedLanguages) > 0 && current.Status != domain.NodeStatusUnreleased {
		updateMap["status"] = domain.NodeStatusDraft
		updateMap["edit_time"] = time.Now()
		finalStatus = domain.NodeStatusDraft
	}

	result := tx.Model(&domain.Node{}).
		Where("id = ? AND kb_id = ?", nodeID, kbID).
		Updates(updateMap)
	if result.Error != nil {
		return domain.NodeMeta{}, 0, nil, result.Error
	}
	if result.RowsAffected == 0 {
		return domain.NodeMeta{}, 0, nil, gorm.ErrRecordNotFound
	}
	return mergedMeta, finalStatus, appliedLanguages, nil
}

// UpdateNodeGitHubSync 更新节点的 github_sync 幂等映射（读-改-写 meta）
func (r *NodeRepository) UpdateNodeGitHubSync(ctx context.Context, kbID, nodeID string, sync *domain.NodeGitHubSync) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var node domain.Node
		if err := tx.Model(&domain.Node{}).
			Where("id = ? AND kb_id = ?", nodeID, kbID).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&node).Error; err != nil {
			return fmt.Errorf("get node for sync meta failed: %w", err)
		}
		node.Meta.GitHubSync = sync
		result := tx.Model(&domain.Node{}).
			Where("id = ? AND kb_id = ?", nodeID, kbID).
			Update("meta", node.Meta)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}
