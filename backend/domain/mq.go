package domain

import "context"

type NodeReleaseVectorRequest struct {
	KBID             string   `json:"kb_id"`
	NodeReleaseID    string   `json:"node_release_id"`
	NodeID           string   `json:"node_id"`
	DocID            string   `json:"doc_id"`                   // for delete
	DatasetID        string   `json:"dataset_id,omitempty"`     // optional target dataset for zero-vacuum rebuild (F6)
	OldDatasetID     string   `json:"old_dataset_id,omitempty"` // for switch_dataset (F6)
	RebuildScope     string   `json:"rebuild_scope,omitempty"`  // e.g. "embedding" for model-switch rebuild generation fencing (R2-F6)
	Action           string   `json:"action"`                   // upsert, delete, summary, translate, switch_dataset
	GroupIds         []int    `json:"group_ids"`
	RequestID        string   `json:"request_id,omitempty"`
	TargetLanguages  []string `json:"target_languages,omitempty"`   // for translate
	AutoPublish      bool     `json:"auto_publish,omitempty"`       // for translate
	Overwrite        bool     `json:"overwrite,omitempty"`          // for translate: true on source update, false on missing-lang backfill (R2-F10)
	SourceContentKey string   `json:"source_content_key,omitempty"` // source content hash guard for translate (F11)
	// Force 只跳过内容级幂等检查，用于模型切换、手动重新学习等必须重跑的场景；
	// 同一个 RequestID 的重复投递仍会被请求级幂等拦截。
	Force bool `json:"force,omitempty"`
}

// RagJobLease carries the active worker ownership lease through context so DB writes
// inside job processing can assert ownership before committing (F5).
type RagJobLease struct {
	JobID    string
	WorkerID string
	Attempts int
}

type ragJobLeaseContextKey struct{}

func WithRagJobLease(ctx context.Context, lease RagJobLease) context.Context {
	return context.WithValue(ctx, ragJobLeaseContextKey{}, lease)
}

func RagJobLeaseFromContext(ctx context.Context) (RagJobLease, bool) {
	if ctx == nil {
		return RagJobLease{}, false
	}
	lease, ok := ctx.Value(ragJobLeaseContextKey{}).(RagJobLease)
	return lease, ok && lease.JobID != "" && lease.WorkerID != "" && lease.Attempts > 0
}
