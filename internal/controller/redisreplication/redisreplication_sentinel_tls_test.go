package redisreplication

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	redischecker "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A standalone RedisSentinel with spec.TLS only accepts TLS connections: the
// RedisReplication controller must reach it the way the RedisSentinel
// controller does, otherwise it misses a running failover and undoes it.
func tlsSentinelReconciler(t *testing.T) *Reconciler {
	t.Helper()
	rs := newStandaloneSentinelForTest("redis-sentinel", "example-replication")
	rs.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "sentinel-tls"}}
	objects := append(standaloneSentinelObjects(rs), selfSignedTLSSecret(t, "default", "sentinel-tls"))
	return &Reconciler{
		Client:    ctrlClientWith(t, rs),
		K8sClient: fake.NewSimpleClientset(objects...),
	}
}

func assertSentinelConnectionsUseTLS(t *testing.T, connections []*redis.ConnectionInfo) {
	t.Helper()
	require.Len(t, connections, 3)
	for _, info := range connections {
		assert.NotNil(t, info.TLSConfig, "sentinel %s reached without TLS", info.Host)
		assert.True(t, strings.HasPrefix(info.Host, "redis-sentinel-sentinel-"), "TLS needs the pod DNS name, got %s", info.Host)
		assert.Equal(t, "26379", info.Port)
	}
}

func TestQuerySentinelMonitoredMasterReachesTLSSentinelsOverTLS(t *testing.T) {
	redisClient := &fakeSentinelInfoClient{}

	_, err := tlsSentinelReconciler(t).querySentinelMonitoredMaster(context.Background(), redisClient, newReplicationInstanceForTest(), []string{"example-replication-0", "example-replication-2"})

	require.NoError(t, err)
	assertSentinelConnectionsUseTLS(t, redisClient.connections)
}

func TestStandaloneSentinelDefersTrackedMasterOverTLS(t *testing.T) {
	r := tlsSentinelReconciler(t)
	inst := newReplicationInstanceForTest()
	rs, err := r.linkedStandaloneSentinel(t.Context(), inst)
	require.NoError(t, err)
	require.NotNil(t, rs)
	r.Client = clientfake.NewClientBuilder().WithScheme(r.Scheme()).WithStatusSubresource(inst).WithObjects(rs, inst).Build()
	r.RedisReplicationTopology = topologyOf([]string{pod0, pod2}, nil, nil)
	healer := &fakeHealer{}
	r.Healer = healer
	sentinels := &fakeSentinelInfoClient{infoByHost: map[string]map[string]string{}, replicasByHost: map[string][]string{}}
	for i := range 3 {
		host := replicationPodHostname(inst, fmt.Sprintf("%s-%d", rs.GetStatefulSetName(), i))
		sentinels.infoByHost[host] = standaloneSentinelInfo(rs.Spec.RedisSentinelConfig.MasterGroupName, "10.0.0.10")
		sentinels.replicasByHost[host] = []string{"10.0.0.12:6379"}
	}
	r.sentinelClient = sentinels
	result, err := r.reconcileReplication(t.Context(), inst)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, result.RequeueAfter)
	require.Equal(t, pod0, healer.master)
	require.Len(t, sentinels.connections, 6)
	assertSentinelConnectionsUseTLS(t, sentinels.connections[:3])
	assertSentinelConnectionsUseTLS(t, sentinels.connections[3:])
}

func selfSignedTLSSecret(t *testing.T, namespace, name string) *corev1.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sentinel"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data: map[string][]byte{
			"ca.crt":  certPEM,
			"tls.crt": certPEM,
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

// With spec.TLS the embedded Sentinel only listens on TLS (#1990), so the
// failover_in_progress guard must reach it with the replication's TLS config.
func TestQuerySentinelFailoverInProgressReachesTheEmbeddedSentinelOverTLS(t *testing.T) {
	ca := newTestCA(t)
	instance := newSentinelReplicationInstanceForTest()
	instance.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "redis-tls-cert"}}
	objects := []runtime.Object{replicationSTS(instance), embeddedSentinelSTS(instance), ca.secret(t, "redis-tls-cert", instance.Namespace, 1)}
	sentinelLabels := common.GetRedisLabels(instance.SentinelStatefulSet(), common.SetupTypeSentinel, "sentinel", instance.GetLabels())
	for i, ip := range []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"} {
		objects = append(objects, newRunningPodForTest(instance.Namespace, fmt.Sprintf("%s-%d", instance.SentinelStatefulSet(), i), ip, sentinelLabels, true))
	}
	redisClient := &fakeSentinelInfoClient{}
	r := &Reconciler{K8sClient: fake.NewSimpleClientset(objects...)}

	r.sentinelClient = redisClient
	obs, err := r.observeSentinels(context.Background(), instance, false)

	require.NoError(t, err)
	assert.False(t, obs.FailoverInProgress)
	require.Len(t, redisClient.connections, 3)
	for _, conn := range redisClient.connections {
		require.NotNil(t, conn.TLSConfig, "sentinel %s", conn.Host)
		assert.Equal(t, secretLeafDER(t, r, "redis-tls-cert"), conn.TLSConfig.Certificates[0].Certificate[0])
	}
}

func TestSentinelConnectionInfoUsesEffectiveNamespace(t *testing.T) {
	const ns = "redis-team"
	k8s := fake.NewSimpleClientset(selfSignedTLSSecret(t, ns, "tls"))
	cfg := &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "tls"}}
	for _, tc := range []struct{ name, argument, podNamespace string }{
		{"namespace argument", ns, ""},
		{"pod namespace fallback", "", ns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "redis-sentinel-0", Namespace: tc.podNamespace}}
			conn, err := redischecker.SentinelConnectionInfo(context.Background(), k8s, pod, "", cfg, tc.argument)
			require.NoError(t, err)
			assert.Contains(t, conn.Host, ".redis-team.svc.")
		})
	}
}
