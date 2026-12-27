package pg

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNextMonotonicReleaseTimeAdvancesWhenClockNotAhead(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	// No previous release: keep now.
	assert.Equal(t, base, nextMonotonicReleaseTime(base, nil))

	// Clock ahead of previous: keep now.
	later := base.Add(5 * time.Millisecond)
	assert.Equal(t, later, nextMonotonicReleaseTime(later, &base))

	// Clock equal to or behind previous (e.g. concurrent publish or clock skew): strictly advance by 1ms (R2-F4).
	assert.Equal(t, base.Add(time.Millisecond), nextMonotonicReleaseTime(base, &base))
	earlier := base.Add(-10 * time.Millisecond)
	assert.Equal(t, base.Add(time.Millisecond), nextMonotonicReleaseTime(earlier, &base))
}
