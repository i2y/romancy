package romancy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkflowResumptionBackoffDefaultCeiling(t *testing.T) {
	tests := []struct {
		base time.Duration
		want []time.Duration
	}{
		{
			base: time.Second,
			want: []time.Duration{
				1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
				16 * time.Second, 32 * time.Second, 32 * time.Second, 32 * time.Second,
				32 * time.Second, 32 * time.Second, 32 * time.Second,
			},
		},
		{
			base: 2 * time.Second,
			want: []time.Duration{
				2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
				32 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second,
				60 * time.Second, 60 * time.Second, 60 * time.Second,
			},
		},
	}

	for _, tt := range tests {
		for count := 0; count <= 10; count++ {
			require.Equal(t, tt.want[count], workflowResumptionBackoff(tt.base, 0, count),
				"base %s, empty claims %d", tt.base, count)
		}
	}
}

func TestWorkflowResumptionBackoffConfiguredCeiling(t *testing.T) {
	for count, want := range []time.Duration{
		1 * time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second,
		5 * time.Second, 5 * time.Second,
	} {
		require.Equal(t, want, workflowResumptionBackoff(time.Second, 5*time.Second, count),
			"empty claims %d", count)
	}
}

func TestWorkflowResumptionBackoffCeilingBelowBaseMeansBase(t *testing.T) {
	for count := 0; count <= 10; count++ {
		require.Equal(t, 2*time.Second, workflowResumptionBackoff(2*time.Second, time.Second, count),
			"empty claims %d", count)
	}
}

func TestWorkflowResumptionBackoffDoesNotCapTheExponentAtFive(t *testing.T) {
	require.Equal(t, 32*time.Second, workflowResumptionBackoff(time.Second, 40*time.Second, 5))
	require.Equal(t, 40*time.Second, workflowResumptionBackoff(time.Second, 40*time.Second, 6))
}

func TestWorkflowResumptionBackoffHugeCountsDoNotOverflow(t *testing.T) {
	hugeCount := int(^uint(0) >> 1)
	require.Equal(t, 32*time.Second, workflowResumptionBackoff(time.Second, 0, hugeCount))

	maxDuration := time.Duration(1<<63 - 1)
	require.Equal(t, maxDuration, workflowResumptionBackoff(maxDuration/4, maxDuration, hugeCount))
}
