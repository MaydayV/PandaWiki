package pg

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/store/pg"
)

// GitHubSyncRepo 封装 git 同步模式的配置存取（settings 表，kb_id + key 隔离）
// 与同步节点的幂等映射查询。
type GitHubSyncRepo struct {
	db     *pg.DB
	logger *log.Logger
}

func NewGitHubSyncRepo(db *pg.DB, logger *log.Logger) *GitHubSyncRepo {
	return &GitHubSyncRepo{
		db:     db,
		logger: logger.WithModule("repo.pg.github_sync"),
	}
}

// GetSetting 读取指定 KB 的 git 同步配置（未配置返回 nil, nil）
func (r *GitHubSyncRepo) GetSetting(ctx context.Context, kbID string) (*domain.GitHubSyncSetting, error) {
	var setting domain.Setting
	err := r.db.WithContext(ctx).Table("settings").
		Where("kb_id = ? AND key = ?", kbID, domain.SettingGitHubSync).
		First(&setting).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("get github sync setting failed: %w", err)
	}
	var cfg domain.GitHubSyncSetting
	if err := json.Unmarshal(setting.Value, &cfg); err != nil {
		return nil, fmt.Errorf("unmarshal github sync setting failed: %w", err)
	}
	cfg.KBID = setting.KBID
	return &cfg, nil
}

// SaveSettingAtomic 在 FOR UPDATE 锁行事务内基于最新持久化记录原子合并运行态字段并严格自增 ConfigVersion，
// 防止并发保存共享同一 ConfigVersion 绕过同步写回版本校验（R2-F13）。
func (r *GitHubSyncRepo) SaveSettingAtomic(
	ctx context.Context,
	kbID string,
	mutate func(existing *domain.GitHubSyncSetting) (*domain.GitHubSyncSetting, error),
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var setting domain.Setting
		err := tx.Table("settings").
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("kb_id = ? AND key = ?", kbID, domain.SettingGitHubSync).
			First(&setting).Error

		var existing *domain.GitHubSyncSetting
		hasRow := true
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				hasRow = false
			} else {
				return fmt.Errorf("lock github sync setting failed: %w", err)
			}
		} else {
			var parsed domain.GitHubSyncSetting
			if err := json.Unmarshal(setting.Value, &parsed); err != nil {
				return fmt.Errorf("unmarshal github sync setting failed: %w", err)
			}
			parsed.KBID = setting.KBID
			existing = &parsed
		}

		next, err := mutate(existing)
		if err != nil {
			return err
		}
		next.KBID = kbID
		if existing != nil {
			next.ConfigVersion = existing.ConfigVersion + 1
		} else if next.ConfigVersion <= 0 {
			next.ConfigVersion = 1
		}

		value, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("marshal github sync setting failed: %w", err)
		}
		if hasRow {
			return tx.Table("settings").
				Where("id = ?", setting.ID).
				Update("value", value).Error
		}
		newSetting := domain.Setting{
			KBID:        kbID,
			Key:         domain.SettingGitHubSync,
			Value:       value,
			Description: "github md sync config",
		}
		return tx.Table("settings").Create(&newSetting).Error
	})
}

// markGitHubSyncPendingPublishTx 在已有事务内将指定 KB 的 github_sync 设置标记为存在待发布删除，
// 确保孤儿删除后若进程崩溃或发布失败，下一轮同步绝不会漏发（R2-F12 + R2-F20）。
func markGitHubSyncPendingPublishTx(tx *gorm.DB, kbID string) error {
	var setting domain.Setting
	err := tx.Table("settings").
		Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("kb_id = ? AND key = ?", kbID, domain.SettingGitHubSync).
		First(&setting).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		return err
	}
	var cfg domain.GitHubSyncSetting
	if err := json.Unmarshal(setting.Value, &cfg); err != nil {
		return err
	}
	if cfg.LastSyncHasPendingPublish && cfg.LastSyncHasPendingWork {
		return nil
	}
	cfg.LastSyncHasPendingPublish = true
	cfg.LastSyncHasPendingWork = true
	value, err := json.Marshal(&cfg)
	if err != nil {
		return err
	}
	return tx.Table("settings").Where("id = ?", setting.ID).Update("value", value).Error
}

// SaveSetting 写入（upsert）指定 KB 的 git 同步配置
func (r *GitHubSyncRepo) SaveSetting(ctx context.Context, kbID string, cfg *domain.GitHubSyncSetting) error {
	return r.SaveSettingAtomic(ctx, kbID, func(_ *domain.GitHubSyncSetting) (*domain.GitHubSyncSetting, error) {
		cp := *cfg
		return &cp, nil
	})
}

// UpdateSyncStatus 在事务中基于最新配置记录回写同步时间、结果及 commit/pending 状态；
// 若同步期间配置已被并发保存（ConfigVersion 变化），则绝不用旧同步的 HEAD/pending 覆盖新配置（F12）。
func (r *GitHubSyncRepo) UpdateSyncStatus(
	ctx context.Context,
	kbID string,
	expectedConfigVersion int64,
	lastSyncAt time.Time,
	lastSyncResult string,
	lastCommitSHA string,
	hasPendingWork bool,
	hasPendingPublish bool,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var setting domain.Setting
		err := tx.Table("settings").
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("kb_id = ? AND key = ?", kbID, domain.SettingGitHubSync).
			First(&setting).Error
		if err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil
			}
			return fmt.Errorf("load github sync setting for status update failed: %w", err)
		}
		var cfg domain.GitHubSyncSetting
		if err := json.Unmarshal(setting.Value, &cfg); err != nil {
			return fmt.Errorf("unmarshal github sync setting failed: %w", err)
		}
		cfg.KBID = kbID
		cfg.LastSyncAt = &lastSyncAt
		cfg.LastSyncResult = lastSyncResult
		if cfg.ConfigVersion == expectedConfigVersion {
			if lastCommitSHA != "" {
				cfg.LastCommitSHA = lastCommitSHA
			}
			cfg.LastSyncHasPendingWork = hasPendingWork
			cfg.LastSyncHasPendingPublish = hasPendingPublish
		}
		value, err := json.Marshal(&cfg)
		if err != nil {
			return fmt.Errorf("marshal github sync setting failed: %w", err)
		}
		return tx.Table("settings").
			Where("id = ?", setting.ID).
			Update("value", value).Error
	})
}

// GitHubSyncedNode 是已建立同步映射的节点摘要
type GitHubSyncedNode struct {
	ID               string `gorm:"column:id"`
	Name             string `gorm:"column:name"`
	NavId            string `gorm:"column:nav_id"`
	ParentID         string `gorm:"column:parent_id"`
	Path             string `gorm:"column:path"`
	SHA              string `gorm:"column:sha"`
	Summary          string `gorm:"column:summary"`
	Type             int    `gorm:"column:type"`
	Status           int    `gorm:"column:status"`
	ImagesJSON       []byte `gorm:"column:images_json"`
	TranslationsJSON []byte `gorm:"column:translations_json"`
}

// GetSyncedNodes 返回该 KB 下全部建立了 github_sync 映射的节点（文档与目录）
func (r *GitHubSyncRepo) GetSyncedNodes(ctx context.Context, kbID, repoFullName string) ([]GitHubSyncedNode, error) {
	var nodes []GitHubSyncedNode
	err := r.db.WithContext(ctx).Model(&domain.Node{}).
		Select("id, name, nav_id, parent_id, type, status, COALESCE(meta->>'summary', '') as summary, meta->'github_sync'->>'path' as path, meta->'github_sync'->>'sha' as sha, meta->'github_sync'->'images' as images_json, meta->'translations' as translations_json").
		Where("kb_id = ? AND meta->'github_sync'->>'repo' = ?", kbID, repoFullName).
		Find(&nodes).Error
	if err != nil {
		return nil, fmt.Errorf("get github synced nodes failed: %w", err)
	}
	return nodes, nil
}

// ListEnabledSettings 返回全部开启了 git 同步且配置了仓库的 KB 配置
func (r *GitHubSyncRepo) ListEnabledSettings(ctx context.Context) ([]*domain.GitHubSyncSetting, error) {
	var settings []domain.Setting
	err := r.db.WithContext(ctx).Table("settings").
		Where("key = ? AND value->>'enabled' = 'true'", domain.SettingGitHubSync).
		Find(&settings).Error
	if err != nil {
		return nil, fmt.Errorf("list github sync settings failed: %w", err)
	}
	cfgs := make([]*domain.GitHubSyncSetting, 0, len(settings))
	for _, setting := range settings {
		var cfg domain.GitHubSyncSetting
		if err := json.Unmarshal(setting.Value, &cfg); err != nil {
			r.logger.Error("unmarshal github sync setting failed", log.String("kb_id", setting.KBID), log.Error(err))
			continue
		}
		cfg.KBID = setting.KBID
		cfgs = append(cfgs, &cfg)
	}
	return cfgs, nil
}
