package mq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	pgRepo "github.com/chaitin/panda-wiki/repo/pg"
)

const (
	ragJobPollInterval      = time.Second
	ragJobBatchSize         = 8
	defaultRAGWorkerConc    = 3
	maxRAGWorkerConcurrency = 16
	// processing 超过该时长的任务视为 worker 崩溃残留，重回队列
	ragJobStaleTimeout = 10 * time.Minute
	// 僵尸任务回收的检查间隔
	ragJobRequeueInterval = time.Minute
)

type RAGJobWorker struct {
	config  *config.Config
	logger  *log.Logger
	repo    *pgRepo.RagJobRepository
	handler *RAGMQHandler
}

func NewRAGJobWorker(
	config *config.Config,
	logger *log.Logger,
	repo *pgRepo.RagJobRepository,
	handler *RAGMQHandler,
) *RAGJobWorker {
	return &RAGJobWorker{
		config:  config,
		logger:  logger.WithModule("mq.rag_job_worker"),
		repo:    repo,
		handler: handler,
	}
}

func (w *RAGJobWorker) workerConcurrency() int {
	if w.config == nil || w.config.RAG.PG.WorkerConcurrency <= 0 {
		return defaultRAGWorkerConc
	}
	if w.config.RAG.PG.WorkerConcurrency > maxRAGWorkerConcurrency {
		return maxRAGWorkerConcurrency
	}
	return w.config.RAG.PG.WorkerConcurrency
}

func (w *RAGJobWorker) Start(ctx context.Context) {
	if !w.config.RunWorker || w.config.RAG.Provider != "pg" {
		return
	}
	baseWorkerID := uuid.NewString()
	concurrency := w.workerConcurrency()
	w.logger.Info("start rag job worker",
		log.String("worker_id", baseWorkerID),
		log.Int("concurrency", concurrency))

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		workerID := fmt.Sprintf("%s-%d", baseWorkerID, i+1)
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			w.runWorkerLoop(ctx, id)
		}(workerID)
	}

	requeueTicker := time.NewTicker(ragJobRequeueInterval)
	defer requeueTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			w.logger.Info("rag job worker stopped")
			return
		case <-requeueTicker.C:
			if n, err := w.repo.RequeueStale(ctx, ragJobStaleTimeout); err != nil {
				w.logger.Error("requeue stale rag jobs failed", log.Error(err))
			} else if n > 0 {
				w.logger.Warn("requeued stale rag jobs", log.Int64("count", n))
			}
		}
	}
}

func (w *RAGJobWorker) runWorkerLoop(ctx context.Context, workerID string) {
	ticker := time.NewTicker(ragJobPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.processBatch(ctx, workerID)
		}
	}
}

func (w *RAGJobWorker) processBatch(ctx context.Context, workerID string) {
	for i := 0; i < ragJobBatchSize; i++ {
		if ctx.Err() != nil {
			return
		}
		if !w.processOne(ctx, workerID) {
			return
		}
	}
}

func (w *RAGJobWorker) processOne(ctx context.Context, workerID string) bool {
	job, req, err := w.repo.Claim(ctx, workerID)
	if errors.Is(err, pgRepo.ErrNoRagJob) {
		return false
	}
	if err != nil {
		w.logger.Error("claim rag job failed", log.Error(err))
		return false
	}

	jobCtx := domain.WithRagJobLease(ctx, domain.RagJobLease{
		JobID:    job.ID,
		WorkerID: workerID,
		Attempts: job.Attempts,
	})
	if err := w.handler.ProcessVectorRequest(jobCtx, req); err != nil {
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if errors.Is(err, pgRepo.ErrRagJobOwnershipLost) {
			w.logger.Warn("rag job ownership lost during processing, skip state update",
				log.String("job_id", job.ID),
				log.String("worker_id", workerID))
			return true
		}
		if errors.Is(err, pgRepo.ErrRagJobDeferred) {
			if deferErr := w.repo.RequeueDeferred(markCtx, job.ID, workerID, job.Attempts); deferErr != nil && !errors.Is(deferErr, pgRepo.ErrRagJobOwnershipLost) {
				w.logger.Error("requeue deferred rag job failed", log.String("job_id", job.ID), log.Error(deferErr))
			}
			return true
		}
		w.logger.Error("process rag job failed",
			log.String("job_id", job.ID),
			log.Error(err))
		if markErr := w.repo.MarkFailed(markCtx, job.ID, workerID, job.Attempts, job.MaxAttempts, err); markErr != nil {
			if errors.Is(markErr, pgRepo.ErrRagJobOwnershipLost) {
				w.logger.Warn("rag job ownership lost before marking failed", log.String("job_id", job.ID), log.String("worker_id", workerID))
			} else {
				w.logger.Error("mark rag job failed", log.String("job_id", job.ID), log.Error(markErr))
			}
		}
		return true
	}

	doneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := w.repo.MarkDone(doneCtx, job.ID, workerID, job.Attempts); err != nil {
		if errors.Is(err, pgRepo.ErrRagJobOwnershipLost) {
			w.logger.Warn("rag job ownership lost before marking done", log.String("job_id", job.ID), log.String("worker_id", workerID))
		} else {
			w.logger.Error("mark rag job done failed", log.String("job_id", job.ID), log.Error(err))
		}
	}
	return true
}
