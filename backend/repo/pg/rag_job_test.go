package pg

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/chaitin/panda-wiki/domain"
)

func TestRagJobEligibleToClaimDeferredBackoffPreventsTightLoop(t *testing.T) {
	now := time.Now()

	// Newly enqueued job (attempts=0, locked_at=nil) is immediately claimable.
	assert.True(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 0, nil, now))

	// Deferred job (attempts=0, locked_at=NOW()) must wait 2s before reclaim (R2-F18 + G4).
	lockedNow := now
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 0, &lockedNow, now))
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 0, &lockedNow, now.Add(1500*time.Millisecond)))
	assert.True(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 0, &lockedNow, now.Add(2*time.Second)))

	// Failed retry job (attempts=1, locked_at=NOW()) waits 10s exponential backoff.
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 1, &lockedNow, now.Add(5*time.Second)))
	assert.True(t, ragJobEligibleToClaim(domain.RagJobStatusPending, 1, &lockedNow, now.Add(10*time.Second)))

	// Processing/done/failed jobs are never claimable.
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusProcessing, 0, nil, now))
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusDone, 0, nil, now))
	assert.False(t, ragJobEligibleToClaim(domain.RagJobStatusFailed, 0, nil, now))

	// Claim SQL itself must not contain unconditional "attempts = 0" without locked_at check.
	assert.Contains(t, ragJobClaimSQL, "(attempts = 0 AND locked_at IS NULL)")
	assert.Contains(t, ragJobClaimSQL, "attempts = 0 AND locked_at <= NOW() - INTERVAL '2 seconds'")
}
