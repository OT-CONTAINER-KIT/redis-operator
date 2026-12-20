package k8sutils

import (
	"testing"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/go-redis/redismock/v9"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
)

var replicationMasterDetails = RedisDetails{PodName: "example-replication-0", Namespace: "default"}

func replicationClientWithMasterPod(podIP string) *k8sClientFake.Clientset {
	var pods []runtime.Object
	if podIP != "" {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: replicationMasterDetails.PodName, Namespace: replicationMasterDetails.Namespace},
			Status:     corev1.PodStatus{PodIP: podIP},
		}
		pods = append(pods, pod)
	}
	return k8sClientFake.NewSimpleClientset(pods...)
}

func TestCreateMasterSlaveReplicationTargetAddress(t *testing.T) {
	tests := []struct {
		name           string
		dnsDomain      string
		tls            *common.TLSConfig
		linkByHostname bool
		wantAddr       string
	}{
		{
			name:     "TLS links the master by hostname",
			tls:      &common.TLSConfig{},
			wantAddr: "example-replication-0.example-replication-headless.default.svc.cluster.local",
		},
		{
			name:           "hostname mode links the master by hostname without TLS",
			linkByHostname: true,
			wantAddr:       "example-replication-0.example-replication-headless.default.svc.cluster.local",
		},
		{
			name:           "hostname mode honors custom service DNS domain",
			dnsDomain:      "corp.internal",
			linkByHostname: true,
			wantAddr:       "example-replication-0.example-replication-headless.default.svc.corp.internal",
		},
		{
			name:     "IP mode keeps the pod IP for non-TLS connections",
			wantAddr: "10.0.0.10",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.dnsDomain != "" {
				t.Setenv("SERVICE_DNS_DOMAIN", tt.dnsDomain)
			}
			cr := newRedisReplication()
			cr.Spec.TLS = tt.tls
			replicaClient, replicaMock := redismock.NewClientMock()
			replicaMock.ExpectSlaveOf(tt.wantAddr, "6379").SetVal("OK")

			var dialed []string
			err := createMasterSlaveReplication(t.Context(), replicationClientWithMasterPod("10.0.0.10"), cr,
				[]string{"example-replication-0", "example-replication-1"}, "example-replication-0", tt.linkByHostname,
				func(podName string) *redis.Client {
					dialed = append(dialed, podName)
					return replicaClient
				},
			)
			require.NoError(t, err)
			assert.Equal(t, []string{"example-replication-1"}, dialed)
			assert.NoError(t, replicaMock.ExpectationsWereMet())
		})
	}
}

func TestCreateMasterSlaveReplicationRefusesAnUnreadableMaster(t *testing.T) {
	cr := newRedisReplication()
	dialed := false

	err := createMasterSlaveReplication(t.Context(), replicationClientWithMasterPod(""), cr,
		[]string{"example-replication-0", "example-replication-1"}, "example-replication-0", false,
		func(string) *redis.Client {
			dialed = true
			return nil
		},
	)

	require.Error(t, err)
	assert.False(t, dialed)
}
