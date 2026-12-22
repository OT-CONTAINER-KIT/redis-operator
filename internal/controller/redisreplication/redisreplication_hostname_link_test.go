package redisreplication

import (
	"testing"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func externalSentinelForTest(name, resolve string, deleting bool) *rsvb2.RedisSentinel {
	rs := &rsvb2.RedisSentinel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rsvb2.RedisSentinelSpec{
			RedisSentinelConfig: &rsvb2.RedisSentinelConfig{
				RedisSentinelConfig: common.RedisSentinelConfig{
					RedisReplicationName: "example-replication",
					SentinelConfig:       common.SentinelConfig{ResolveHostnames: resolve},
				},
			},
		},
	}
	if deleting {
		now := metav1.NewTime(time.Now())
		rs.DeletionTimestamp = &now
		rs.Finalizers = []string{"redisSentinelFinalizer"}
	}
	return rs
}

func newHostnamePolicyReconciler(t *testing.T, inst *rrvb2.RedisReplication, extra ...client.Object) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, rrvb2.AddToScheme(scheme))
	require.NoError(t, rsvb2.AddToScheme(scheme))
	objs := append([]client.Object{inst}, extra...)
	return &Reconciler{
		Client:    clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		K8sClient: k8sClientFake.NewSimpleClientset(),
		Checker:   keyCountsOf(map[string]int64{"example-replication-0": 10}),
	}
}

func TestLinkReplicationByHostname(t *testing.T) {
	resolving := &rrvb2.Sentinel{Size: 3, SentinelConfig: common.SentinelConfig{ResolveHostnames: "yes"}}
	announcing := &rrvb2.Sentinel{Size: 3, SentinelConfig: common.SentinelConfig{AnnounceHostnames: "yes"}}

	tests := []struct {
		name      string
		embedded  *rrvb2.Sentinel
		sentinels []client.Object
		want      bool
		wantErr   bool
	}{
		{name: "embedded Sentinel resolves hostnames", embedded: resolving, want: true},
		{name: "embedded Sentinel only announces hostnames", embedded: announcing},
		{name: "active external Sentinel resolves hostnames", sentinels: []client.Object{externalSentinelForTest("s-active", "yes", false)}, want: true},
		{
			name: "terminating external Sentinel is ignored in favor of active one",
			sentinels: []client.Object{
				externalSentinelForTest("s-old", "no", true),
				externalSentinelForTest("s-new", "yes", false),
			},
			want: true,
		},
		{
			name: "terminating resolving Sentinel does not override active IP-mode Sentinel",
			sentinels: []client.Object{
				externalSentinelForTest("s-old", "yes", true),
				externalSentinelForTest("s-new", "no", false),
			},
		},
		{
			name: "multiple active external Sentinels return an error",
			sentinels: []client.Object{
				externalSentinelForTest("s-a", "yes", false),
				externalSentinelForTest("s-b", "no", false),
			},
			wantErr: true,
		},
		{name: "no Sentinel configured uses IP mode"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := &rrvb2.RedisReplication{
				ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
				Spec:       rrvb2.RedisReplicationSpec{Sentinel: tt.embedded},
			}
			r := newHostnamePolicyReconciler(t, inst, tt.sentinels...)

			got, err := r.linkReplicationByHostname(t.Context(), inst)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCreateRedisReplicationLinkUsesControllerHostnamePolicy(t *testing.T) {
	t.Run("hostname mode bypasses pod IP lookup", func(t *testing.T) {
		inst := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
			Spec: rrvb2.RedisReplicationSpec{
				Sentinel: &rrvb2.Sentinel{Size: 3, SentinelConfig: common.SentinelConfig{ResolveHostnames: "yes"}},
			},
		}
		r := newHostnamePolicyReconciler(t, inst)

		err := r.createRedisReplicationLink(t.Context(), inst, []string{"example-replication-0"}, []string{"example-replication-0"}, "example-replication-0")
		require.NoError(t, err)
	})

	t.Run("IP mode requires master pod IP", func(t *testing.T) {
		inst := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
		}
		r := newHostnamePolicyReconciler(t, inst)

		err := r.createRedisReplicationLink(t.Context(), inst, []string{"example-replication-0"}, []string{"example-replication-0"}, "example-replication-0")
		require.ErrorContains(t, err, "empty master IP")
	})

	t.Run("propagates Sentinel lookup ambiguity error", func(t *testing.T) {
		inst := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
		}
		r := newHostnamePolicyReconciler(t, inst,
			externalSentinelForTest("sentinel-a", "yes", false),
			externalSentinelForTest("sentinel-b", "yes", false),
		)

		err := r.createRedisReplicationLink(t.Context(), inst, []string{"example-replication-0"}, []string{"example-replication-0"}, "example-replication-0")
		require.ErrorContains(t, err, "multiple active RedisSentinels")
	})
}
