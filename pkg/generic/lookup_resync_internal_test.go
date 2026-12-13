package generic

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	dcrreconcile "github.com/runetes/dynamic-controller-runtime/pkg/reconcile"
)

// A reconcile that looked up something that is not there is run again soon (the object may be
// generated any moment); one that found everything waits for the resync; one that looked up nothing
// asks for nothing.
func TestResyncOfAMissingLookupIsShort(t *testing.T) {
	cache := NewLookupCacheWithRetry(time.Hour, 15*time.Second)
	cases := map[string]struct {
		used, missing bool
		want          time.Duration
	}{
		"nothing looked up": {want: 0},
		"found":             {used: true, want: time.Hour + 6*time.Minute},
		"missing":           {used: true, missing: true, want: 15 * time.Second},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := &clusterLookup{cache: cache, used: tc.used, missing: tc.missing}

			res := l.resync(dcrreconcile.Result{}, nil)

			assert.Equal(t, tc.want, res.RequeueAfter)
		})
	}
}

func TestResyncOfAMissingLookupNeverExceedsTheResync(t *testing.T) {
	l := &clusterLookup{cache: NewLookupCacheWithRetry(time.Second, time.Minute), used: true, missing: true}

	res := l.resync(dcrreconcile.Result{}, nil)

	assert.Equal(t, 1100*time.Millisecond, res.RequeueAfter)
}
