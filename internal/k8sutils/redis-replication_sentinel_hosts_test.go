package k8sutils

import (
	"context"
	"testing"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestReplicationContainerParamsListEachSentinelPod(t *testing.T) {
	cr := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "my-replication"},
		Spec:       rrvb2.RedisReplicationSpec{Size: ptr.To(int32(3))},
	}

	got := generateRedisReplicationContainerParams(context.TODO(), cr, nil)
	assert.Empty(t, got.SentinelHosts, "no Sentinel hosts without an embedded Sentinel")

	cr.Spec.Sentinel = &rrvb2.Sentinel{Size: 3}
	got = generateRedisReplicationContainerParams(context.TODO(), cr, nil)
	assert.Equal(t, []string{
		"my-replication-s-0.my-replication-s-hl",
		"my-replication-s-1.my-replication-s-hl",
		"my-replication-s-2.my-replication-s-hl",
	}, got.SentinelHosts)
}
