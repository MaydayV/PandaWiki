package pg

import (
	"context"

	"gorm.io/gorm"

	"github.com/chaitin/panda-wiki/consts"
	"github.com/chaitin/panda-wiki/domain"
)

func (r *NodeRepository) GetNodeGroupsByGroupIdsPerm(ctx context.Context, authGroupIds []uint, perm consts.NodePermName) ([]domain.NodeAuthGroup, error) {
	nodeGroups := make([]domain.NodeAuthGroup, 0)

	if err := r.db.WithContext(ctx).
		Model(&domain.NodeAuthGroup{}).
		Where("auth_group_id in (?) and perm = ?", authGroupIds, perm).Find(&nodeGroups).Error; err != nil {
		return nil, err
	}
	return nodeGroups, nil
}

// getNodeAuthGroupIdsByNodeIdTx 在给定事务内读取节点的最新权限组：
// open -> nil；closed -> 空非 nil 切片；partial -> 正整数访问组切片（无组亦为空非 nil 切片）。
func getNodeAuthGroupIdsByNodeIdTx(tx *gorm.DB, node *domain.Node, perm consts.NodePermName) ([]int, error) {
	if node == nil {
		return make([]int, 0), nil
	}
	switch node.Permissions.Answerable {
	case consts.NodeAccessPermOpen:
		return nil, nil
	case consts.NodeAccessPermPartial:
		authGroupIds := make([]int, 0)
		if err := tx.Model(&domain.NodeAuthGroup{}).
			Where("node_id = ? AND perm = ?", node.ID, perm).
			Pluck("auth_group_id", &authGroupIds).Error; err != nil {
			return nil, err
		}
		return authGroupIds, nil
	case consts.NodeAccessPermClosed:
		return make([]int, 0), nil
	}
	return nil, nil
}

// GetNodeAuthGroupIdsByNodeId 查询该node下的用户组（非部分开放的情况下无返回）
func (r *NodeRepository) GetNodeAuthGroupIdsByNodeId(ctx context.Context, nodeId string, perm consts.NodePermName) ([]int, error) {
	node, err := r.GetNodeByID(ctx, nodeId)
	if err != nil {
		return nil, err
	}
	return getNodeAuthGroupIdsByNodeIdTx(r.db.WithContext(ctx), node, perm)
}

// GetNodeAnswerableGroupIDsMap 批量查询节点当前最新 answerable 权限（检索返回前二次复核防线，R2-F1 + G1）：
// open -> nil；closed 或无组 partial -> 空非 nil 切片；有组 partial -> 允许访问组列表。
func (r *NodeRepository) GetNodeAnswerableGroupIDsMap(ctx context.Context, nodeIDs []string) (map[string][]int, error) {
	result := make(map[string][]int, len(nodeIDs))
	if len(nodeIDs) == 0 {
		return result, nil
	}
	var nodes []domain.Node
	if err := r.db.WithContext(ctx).
		Model(&domain.Node{}).
		Select("id, permissions").
		Where("id IN ?", nodeIDs).
		Find(&nodes).Error; err != nil {
		return nil, err
	}

	partialIDs := make([]string, 0)
	for _, n := range nodes {
		switch n.Permissions.Answerable {
		case consts.NodeAccessPermClosed:
			result[n.ID] = make([]int, 0)
		case consts.NodeAccessPermPartial:
			result[n.ID] = make([]int, 0)
			partialIDs = append(partialIDs, n.ID)
		default:
			result[n.ID] = nil
		}
	}

	if len(partialIDs) > 0 {
		var groups []domain.NodeAuthGroup
		if err := r.db.WithContext(ctx).
			Model(&domain.NodeAuthGroup{}).
			Where("node_id IN ? AND perm = ?", partialIDs, consts.NodePermNameAnswerable).
			Find(&groups).Error; err != nil {
			return nil, err
		}
		for _, g := range groups {
			result[g.NodeID] = append(result[g.NodeID], int(g.AuthGroupID))
		}
	}
	return result, nil
}
