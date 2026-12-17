package k8sutils

import (
	"context"
	"testing"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var replicationMasterDetails = RedisDetails{PodName: "example-replication-0", Namespace: "default"}

// replicationMasterFQDN is the address redisReplicationMasterAddress returns
// when it links by hostname.
func replicationMasterFQDN() string {
	cr := &rrvb2.RedisReplication{ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"}}
	return getRedisReplicationHostname(replicationMasterDetails, cr)
}

// replicationClientWithMasterPod serves the master pod with podIP, or no pod at
// all when podIP is empty.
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

func TestRedisReplicationMasterAddress(t *testing.T) {
	for _, tt := range []struct {
		name           string
		podIP          string
		tls            *common.TLSConfig
		linkByHostname bool
		want           string
	}{
		{
			name:  "TLS links the master by hostname to match the certificate",
			podIP: "10.0.0.10",
			tls:   &common.TLSConfig{},
			want:  replicationMasterFQDN(),
		},
		{
			name:           "hostname mode links the master by hostname without TLS",
			podIP:          "10.0.0.10",
			linkByHostname: true,
			want:           replicationMasterFQDN(),
		},
		{
			name:  "IP mode keeps the pod IP for non-TLS connections",
			podIP: "10.0.0.10",
			want:  "10.0.0.10",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := newRedisReplication()
			cr.Spec.TLS = tt.tls
			client := replicationClientWithMasterPod(tt.podIP)

			addr, err := redisReplicationMasterAddress(context.TODO(), client, cr, replicationMasterDetails, tt.linkByHostname)

			assert.NoError(t, err)
			assert.Equal(t, tt.want, addr)
		})
	}
}

func TestRedisReplicationMasterAddressRefusesAnUnreadableMaster(t *testing.T) {
	cr := newRedisReplication()
	client := replicationClientWithMasterPod("")

	addr, err := redisReplicationMasterAddress(context.TODO(), client, cr, replicationMasterDetails, false)

	assert.Error(t, err)
	assert.Empty(t, addr)
}

func TestReplicationLinksByHostname(t *testing.T) {
	resolving := &rrvb2.Sentinel{Size: 3, SentinelConfig: common.SentinelConfig{ResolveHostnames: "yes"}}
	announcing := &rrvb2.Sentinel{Size: 3, SentinelConfig: common.SentinelConfig{AnnounceHostnames: "yes"}}

	for _, tt := range []struct {
		name     string
		embedded *rrvb2.Sentinel
		external bool
		want     bool
	}{
		{name: "embedded Sentinel that resolves hostnames", embedded: resolving, want: true},
		{name: "embedded Sentinel that only announces hostnames", embedded: announcing},
		{name: "external Sentinel that resolves hostnames", external: true, want: true},
		{name: "no Sentinel configured"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := newRedisReplication()
			cr.Spec.Sentinel = tt.embedded
			ctrlClient := replicationControlPlaneWithSentinel(t, cr, tt.external)

			got := ReplicationLinksByHostname(context.TODO(), ctrlClient, cr)

			assert.Equal(t, tt.want, got)
		})
	}
}

// replicationControlPlaneWithSentinel builds a controller-runtime client holding
// cr plus, when asked, an external RedisSentinel that points at it and resolves
// hostnames.
func replicationControlPlaneWithSentinel(t *testing.T, cr *rrvb2.RedisReplication, external bool) ctrlclient.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, rrvb2.AddToScheme(scheme))
	assert.NoError(t, rsvb2.AddToScheme(scheme))

	builder := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(cr)
	if external {
		rs := &rsvb2.RedisSentinel{ObjectMeta: metav1.ObjectMeta{Name: "external-sentinel", Namespace: cr.Namespace}}
		rs.Spec.RedisSentinelConfig = &rsvb2.RedisSentinelConfig{RedisSentinelConfig: common.RedisSentinelConfig{
			RedisReplicationName: cr.Name,
			SentinelConfig:       common.SentinelConfig{ResolveHostnames: "yes"},
		}}
		builder = builder.WithObjects(rs)
	}
	return builder.Build()
}
