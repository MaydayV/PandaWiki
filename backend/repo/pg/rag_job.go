package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/store/pg"
)

var (
	ErrNoRagJob            = errors.New("no rag job available")
	ErrRagJobOwnershipLost = errors.New("rag job ownership lost")
	ErrRagJobDeferred      = errors.New("rag job deferred awaiting prerequisites")
)

// AssertLeaseTx 校验当前作业在事务内仍归属本 worker 与本轮 attempt（F5）。
func AssertLeaseTx(tx *gorm.DB, lease domain.RagJobLease) error {
	if lease.JobID == "" || lease.WorkerID == "" || lease.Attempts <= 0 {
		return nil
	}
	var id string
	err := tx.Raw(`
SELECT id FROM rag_jobs
WHERE id = ? AND status = ? AND locked_by = ? AND attempts = ?
FOR SHARE
`, lease.JobID, domain.RagJobStatusProcessing, lease.WorkerID, lease.Attempts).Scan(&id).Error
	if err != nil {
		return err
	}
	if id == "" {
		return ErrRagJobOwnershipLost
	}
	return nil
}

type RagJobRepository struct {
	db     *pg.DB
	logger *log.Logger
}

func NewRagJobRepository(db *pg.DB, logger *log.Logger) *RagJobRepository {
	return &RagJobRepository{
		db:     db,
		logger: logger.WithModule("repo.pg.rag_job"),
	}
}

func (r *RagJobRepository) Enqueue(ctx context.Context, requests []*domain.NodeReleaseVectorRequest) error {
	return EnqueueRagJobsTx(r.db.WithContext(ctx), requests)
}

// EnqueueRagJobsTx enqueues rag_jobs inside an existing GORM transaction so business
// mutations and async RAG tasks commit or roll back atomically.
func EnqueueRagJobsTx(tx *gorm.DB, requests []*domain.NodeReleaseVectorRequest) error {
	if len(requests) == 0 {
		return nil
	}
	jobs := make([]domain.RagJob, 0, len(requests))
	for _, req := range requests {
		payload, err := json.Marshal(req)
		if err != nil {
			return fmt.Errorf("marshal rag job payload: %w", err)
		}
		jobs = append(jobs, domain.RagJob{
			Payload:     payload,
			Status:      domain.RagJobStatusPending,
			MaxAttempts: 5,
		})
	}
	// 分批插入：rag_jobs 10 列，单语句最多约 6553 行（PG 65535 参数上限），
	// 全站迁移/大 KB 全量发布一次性入队会直接报 too many SQL variables
	if err := tx.CreateInBatches(&jobs, 500).Error; err != nil {
		return fmt.Errorf("create rag jobs: %w", err)
	}
	return nil
}

type claimedRagJob struct {
	ID          string
	Payload     []byte
	Attempts    int
	MaxAttempts int
}

const (
	ragJobDeferredBackoffSeconds = 2
	ragJobClaimSQL               = `
WITH picked AS (
    SELECT id
    FROM rag_jobs
    WHERE status = 'pending'
      AND (
        (attempts = 0 AND locked_at IS NULL)
        OR (attempts = 0 AND locked_at <= NOW() - INTERVAL '2 seconds')
        OR (attempts > 0 AND (locked_at IS NULL OR locked_at <= NOW() - (LEAST(attempts * attempts * 10, 300) || ' seconds')::interval))
      )
    ORDER BY created_at
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
UPDATE rag_jobs AS j
SET status = 'processing',
    locked_at = NOW(),
    locked_by = ?,
    attempts = j.attempts + 1,
    updated_at = NOW()
FROM picked
WHERE j.id = picked.id
RETURNING j.id, j.payload, j.attempts, j.max_attempts
`
)

// ragJobEligibleToClaim 镜像 Claim SQL 的退避判定逻辑，便于单元测试验证不会在延迟任务上紧循环（R2-F18 + G4）。
func ragJobEligibleToClaim(status string, attempts int, lockedAt *time.Time, now time.Time) bool {
	if status != domain.RagJobStatusPending {
		return false
	}
	if attempts == 0 {
		if lockedAt == nil {
			return true
		}
		return !now.Before(lockedAt.Add(ragJobDeferredBackoffSeconds * time.Second))
	}
	if lockedAt == nil {
		return true
	}
	backoffSec := attempts * attempts * 10
	if backoffSec > 300 {
		backoffSec = 300
	}
	return !now.Before(lockedAt.Add(time.Duration(backoffSec) * time.Second))
}

func (r *RagJobRepository) Claim(ctx context.Context, workerID string) (*claimedRagJob, *domain.NodeReleaseVectorRequest, error) {
	var row claimedRagJob
	// 1) 新入队任务（attempts=0 且 locked_at IS NULL）立即领取；
	// 2) RequeueDeferred 延迟任务（attempts=0 且 locked_at=NOW()）退避 2s，避免紧循环空转（R2-F18 + G4）；
	// 3) 失败重试任务（attempts>0）按 attempts^2*10s 指数退避（上限 5 分钟）。
	err := r.db.WithContext(ctx).Raw(ragJobClaimSQL, workerID).Scan(&row).Error
	if err != nil {
		return nil, nil, fmt.Errorf("claim rag job: %w", err)
	}
	if row.ID == "" {
		return nil, nil, ErrNoRagJob
	}

	var req domain.NodeReleaseVectorRequest
	if err := json.Unmarshal(row.Payload, &req); err != nil {
		if markErr := r.markFailed(ctx, row.ID, workerID, row.Attempts, row.MaxAttempts, err); markErr != nil {
			r.logger.Error("mark malformed rag job failed", log.Error(markErr))
		}
		return nil, nil, fmt.Errorf("unmarshal rag job payload: %w", err)
	}
	return &row, &req, nil
}

func (r *RagJobRepository) MarkDone(ctx context.Context, jobID, workerID string, attempts int) error {
	result := r.db.WithContext(ctx).Model(&domain.RagJob{}).
		Where("id = ? AND status = ? AND locked_by = ? AND attempts = ?",
			jobID, domain.RagJobStatusProcessing, workerID, attempts).
		Updates(map[string]interface{}{
			"status":     domain.RagJobStatusDone,
			"updated_at": gorm.Expr("NOW()"),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrRagJobOwnershipLost
	}
	return nil
}

func (r *RagJobRepository) MarkFailed(ctx context.Context, jobID, workerID string, attempts, maxAttempts int, jobErr error) error {
	return r.markFailed(ctx, jobID, workerID, attempts, maxAttempts, jobErr)
}

// RequeueDeferred 用于 switch_dataset 等等待前置 upsert 完成的任务：不消耗重试次数（回退 attempts），
// 设置短暂退避后重新入队等待下一次调度（F6）。
func (r *RagJobRepository) RequeueDeferred(ctx context.Context, jobID, workerID string, attempts int) error {
	result := r.db.WithContext(ctx).Model(&domain.RagJob{}).
		Where("id = ? AND status = ? AND locked_by = ? AND attempts = ?",
			jobID, domain.RagJobStatusProcessing, workerID, attempts).
		Updates(map[string]interface{}{
			"status":     domain.RagJobStatusPending,
			"attempts":   gorm.Expr("GREATEST(attempts - 1, 0)"),
			"locked_by":  "",
			"locked_at":  gorm.Expr("NOW()"),
			"updated_at": gorm.Expr("NOW()"),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrRagJobOwnershipLost
	}
	return nil
}

// CountRebuildUpsertJobsTx 在事务内统计该 KB 的活跃/失败 upsert 任务：
// 既包含本轮 request_id 的 staging upsert，也包含重建期间并发产生的普通/旧库 upsert（R2-F3 + G2）。
func CountRebuildUpsertJobsTx(tx *gorm.DB, requestID, kbID, oldDatasetID string) (active int64, failed int64, err error) {
	type agg struct {
		Active int64
		Failed int64
	}
	var row agg
	err = tx.Raw(`
SELECT
    COUNT(*) FILTER (
        WHERE status IN ('pending', 'processing')
          AND (
            payload->>'request_id' = ?
            OR COALESCE(payload->>'dataset_id', '') = ''
            OR payload->>'dataset_id' = ?
          )
    ) AS active,
    COUNT(*) FILTER (
        WHERE status = 'failed'
          AND payload->>'request_id' = ?
    ) AS failed
FROM rag_jobs
WHERE payload->>'kb_id' = ?
  AND payload->>'action' = 'upsert'
`, requestID, oldDatasetID, requestID, kbID).Scan(&row).Error
	if err != nil {
		return 0, 0, err
	}
	return row.Active, row.Failed, nil
}

// FindMissingRebuildReleaseIDsTx 在 KB 锁内比对当前最新已发布非目录文档快照与本轮 request_id 已完成的 upsert，
// 返回尚未写入 staging dataset 的并发新发布 node_release_id 列表（R2-F3 + G2）。
func FindMissingRebuildReleaseIDsTx(tx *gorm.DB, kbID, requestID string) ([]string, error) {
	var missing []string
	err := tx.Raw(`
WITH latest_releases AS (
    SELECT DISTINCT ON (node_id) id, type
    FROM node_releases
    WHERE kb_id = ?
    ORDER BY node_id, updated_at DESC, id DESC
)
SELECT lr.id
FROM latest_releases lr
WHERE lr.type != ?
  AND NOT EXISTS (
    SELECT 1
    FROM rag_jobs j
    WHERE j.status = 'done'
      AND j.payload->>'action' = 'upsert'
      AND j.payload->>'kb_id' = ?
      AND j.payload->>'request_id' = ?
      AND j.payload->>'node_release_id' = lr.id
  )
`, kbID, domain.NodeTypeFolder, kbID, requestID).Scan(&missing).Error
	if err != nil {
		return nil, err
	}
	return missing, nil
}

// CountRebuildUpsertJobs 统计指定 request_id + kb_id 下仍在运行（pending/processing）和已失败的 upsert 任务数（F6）。
func (r *RagJobRepository) CountRebuildUpsertJobs(ctx context.Context, requestID, kbID string) (active int64, failed int64, err error) {
	return CountRebuildUpsertJobsTx(r.db.WithContext(ctx), requestID, kbID, "")
}

func (r *RagJobRepository) PurgeDone(ctx context.Context, before time.Time) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("status = ? AND updated_at < ?", domain.RagJobStatusDone, before).
		Delete(&domain.RagJob{})
	if result.Error != nil {
		return 0, fmt.Errorf("purge done rag jobs: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// RequeueStale 将 processing 超过 timeout 的僵尸任务重回 pending（仅限未耗尽
// max_attempts 的任务）；已耗尽重试次数的超时任务标记为 failed，避免毒丸任务无限循环。
func (r *RagJobRepository) RequeueStale(ctx context.Context, timeout time.Duration) (int64, error) {
	intervalArg := fmt.Sprintf("%d seconds", int(timeout.Seconds()))
	if err := r.db.WithContext(ctx).Exec(`
UPDATE rag_jobs
SET status = 'failed',
    last_error = 'worker timed out after max attempts',
    locked_at = NULL,
    locked_by = '',
    updated_at = NOW()
WHERE status = 'processing'
  AND attempts >= max_attempts
  AND locked_at <= NOW() - ?::interval
`, intervalArg).Error; err != nil {
		return 0, fmt.Errorf("fail stale exhausted rag jobs: %w", err)
	}

	result := r.db.WithContext(ctx).Exec(`
UPDATE rag_jobs
SET status = 'pending',
    locked_at = NULL,
    locked_by = '',
    updated_at = NOW()
WHERE status = 'processing'
  AND attempts < max_attempts
  AND locked_at <= NOW() - ?::interval
`, intervalArg)
	if result.Error != nil {
		return 0, fmt.Errorf("requeue stale rag jobs: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// PurgeFailed 清理最终失败且超过保留期的任务记录，避免表无限增长
func (r *RagJobRepository) PurgeFailed(ctx context.Context, before time.Time) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("status = ? AND updated_at < ?", domain.RagJobStatusFailed, before).
		Delete(&domain.RagJob{})
	if result.Error != nil {
		return 0, fmt.Errorf("purge failed rag jobs: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (r *RagJobRepository) markFailed(ctx context.Context, jobID, workerID string, attempts, maxAttempts int, jobErr error) error {
	status := domain.RagJobStatusPending
	if attempts >= maxAttempts {
		status = domain.RagJobStatusFailed
	}
	updates := map[string]interface{}{
		"status":     status,
		"last_error": jobErr.Error(),
		"locked_by":  "",
		"updated_at": gorm.Expr("NOW()"),
	}
	if status == domain.RagJobStatusPending {
		// 保留 locked_at 作为重试退避的起点（Claim 按它计算等待窗口）
		updates["locked_at"] = gorm.Expr("NOW()")
	} else {
		updates["locked_at"] = nil
	}
	result := r.db.WithContext(ctx).Model(&domain.RagJob{}).
		Where("id = ? AND status = ? AND locked_by = ? AND attempts = ?",
			jobID, domain.RagJobStatusProcessing, workerID, attempts).
		Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrRagJobOwnershipLost
	}
	return nil
}
