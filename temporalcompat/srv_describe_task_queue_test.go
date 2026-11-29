package temporalcompat_test

// Ported from the functional tests of Temporal server v1.28.1 (MIT
// license; see NOTICE.md).

// Ported from go.temporal.io/server tests/describe_task_queue_test.go (v1.28.1).
// TestAddSingleTaskPerVersion_ValidateStats uses worker deployments/versioning
// and the matching service. TestAddNoTasks_ValidateStats and
// TestAddMultipleTasks_MultiplePartitions_ValidateStats need matching partition
// dynamic config. Those tests are present but skip as unsupported/no option.

import (
	"context"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
)

func TestSrvDescribeTaskQueueNonRoot(t *testing.T) {
	t.Parallel()
	s := newSrvSuite(t, nil)
	resp, err := s.FrontendClient().DescribeTaskQueue(context.Background(), &workflowservice.DescribeTaskQueueRequest{
		Namespace: s.Namespace().String(),
		TaskQueue: &taskqueuepb.TaskQueue{Name: "/_sys/foo/1", Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
	})
	s.NoError(err)
	s.NotNil(resp)

	_, err = s.FrontendClient().DescribeTaskQueue(context.Background(),
		&workflowservice.DescribeTaskQueueRequest{
			Namespace:   s.Namespace().String(),
			TaskQueue:   &taskqueuepb.TaskQueue{Name: "/_sys/foo/1", Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			ReportStats: true,
		})
	s.ErrorContains(err, "DescribeTaskQueue stats are only supported for the root partition")
}

func TestSrvDescribeTaskQueueAddNoTasks_ValidateStats(t *testing.T) {
	t.Skip("not supported: worker versioning (deployment versions, partition counts)")
}

func TestSrvDescribeTaskQueueAddSingleTaskPerVersion_ValidateStats(t *testing.T) {
	t.Skip("not supported: worker versioning")
}

func TestSrvDescribeTaskQueueAddMultipleTasks_MultiplePartitions_ValidateStats(t *testing.T) {
	t.Skip("not supported: worker versioning (deployment versions, partition counts)")
}

func TestSrvDescribeTaskQueueAddSingleTaskPerVersion_SinglePartition_ValidateStats(t *testing.T) {
	t.Skip("not supported: worker versioning")
}
