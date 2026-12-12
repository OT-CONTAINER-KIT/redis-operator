package rediscluster

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	client "sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type fakeChecker struct {
	redis.Checker
	slotsAssigned int
	err           error
	called        bool
}

func (f *fakeChecker) GetClusterSlotsAssigned(ctx context.Context, cr *rcvb2.RedisCluster) (int, error) {
	f.called = true
	return f.slotsAssigned, f.err
}

func TestShouldScaleUpExistingCluster(t *testing.T) {
	tests := []struct {
		name           string
		leaderCount    int32
		slotsAssigned  int
		checkErr       error
		wantScaleUp    bool
		wantCheckerHit bool
	}{
		{name: "formed single leader scales up", leaderCount: 1, slotsAssigned: 16384, wantScaleUp: true, wantCheckerHit: true},
		{name: "fresh single leader", leaderCount: 1, wantCheckerHit: true},
		{name: "formed two leaders scale up", leaderCount: 2, slotsAssigned: 16384, wantScaleUp: true, wantCheckerHit: true},
		{name: "no leaders", wantCheckerHit: true},
		{name: "three leaders already formed", leaderCount: 3, wantScaleUp: true},
		{name: "slot check error", leaderCount: 1, checkErr: errors.New("connection refused"), wantCheckerHit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checker := &fakeChecker{slotsAssigned: tt.slotsAssigned, err: tt.checkErr}
			r := &Reconciler{Checker: checker}

			scaleUp, err := r.shouldScaleUpExistingCluster(context.Background(), &rcvb2.RedisCluster{}, tt.leaderCount)

			assert.ErrorIs(t, err, tt.checkErr)
			assert.Equal(t, tt.wantScaleUp, scaleUp)
			assert.Equal(t, tt.wantCheckerHit, checker.called)
		})
	}
}

type fakeStatefulSet struct {
	replicas int32
	ready    bool
}

func (f *fakeStatefulSet) IsStatefulSetReady(context.Context, string, string) bool {
	return f.ready
}

func (f *fakeStatefulSet) GetStatefulSetReplicas(context.Context, string, string) int32 {
	return f.replicas
}

func TestReconcileFollowerRemovesDisabledMetricsServiceAtZeroReplicas(t *testing.T) {
	instance := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "default", UID: "cluster-uid"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize:   ptr.To(int32(3)),
			RedisFollower: rcvb2.RedisFollower{RedisFollower: commonapi.RedisFollower{Replicas: ptr.To(int32(0))}},
			RedisExporter: &commonapi.RedisExporter{Enabled: false},
		},
		Status: rcvb2.RedisClusterStatus{ReadyLeaderReplicas: 3},
	}
	instance.SetDefault()
	metrics := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:            "cache-follower-metrics",
		Namespace:       instance.Namespace,
		UID:             "service-uid",
		OwnerReferences: []metav1.OwnerReference{{Name: instance.Name, UID: instance.UID}},
	}}
	client := k8sfake.NewSimpleClientset(metrics)
	r := &Reconciler{K8sClient: client, StatefulSet: &fakeStatefulSet{ready: true}}

	result, err := r.reconcileFollower(t.Context(), instance)
	require.NoError(t, err)
	require.True(t, result.IsZero())
	_, err = client.CoreV1().Services(instance.Namespace).Get(t.Context(), metrics.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "expected follower metrics Service to be deleted, got %v", err)
}

// A RedisCluster whose desired leader count is 0 while its leader StatefulSet
// still has pods must not panic with "integer divide by zero" (issue #1942).
func TestReconcileRefusesDownscaleToZeroLeaders(t *testing.T) {
	tests := []struct {
		name string
		spec rcvb2.RedisClusterSpec
	}{
		{
			name: "clusterSize 0",
			spec: rcvb2.RedisClusterSpec{ClusterSize: ptr.To(int32(0))},
		},
		{
			name: "redisLeader.replicas 0",
			spec: rcvb2.RedisClusterSpec{
				ClusterSize: ptr.To(int32(3)),
				RedisLeader: rcvb2.RedisLeader{RedisLeader: commonapi.RedisLeader{Replicas: ptr.To(int32(0))}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, rcvb2.AddToScheme(scheme))

			instance := &rcvb2.RedisCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
				Spec:       tt.spec,
			}
			recorder := record.NewFakeRecorder(10)
			r := &Reconciler{
				Client:      clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build(),
				StatefulSet: &fakeStatefulSet{replicas: 3, ready: true},
				K8sClient:   k8sfake.NewSimpleClientset(),
				Checker:     &fakeChecker{},
				Recorder:    recorder,
			}

			var result ctrl.Result
			var err error
			require.NotPanics(t, func() {
				result, err = r.Reconcile(context.Background(), ctrl.Request{
					NamespacedName: types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace},
				})
			})
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)

			require.Len(t, recorder.Events, 1)
			event := <-recorder.Events
			assert.Contains(t, event, corev1.EventTypeWarning)
			assert.Contains(t, event, "Refusing to downscale Redis cluster from 3 to 0 leaders")
		})
	}
}

func TestReapplyDynamicConfigIfReady(t *testing.T) {
	newCluster := func(state rcvb2.RedisClusterState, maxmemory string) *rcvb2.RedisCluster {
		return &rcvb2.RedisCluster{
			Spec: rcvb2.RedisClusterSpec{
				RedisConfig: &commonapi.RedisConfig{
					DynamicConfig: []string{"maxmemory " + maxmemory},
				},
			},
			Status: rcvb2.RedisClusterStatus{State: state},
		}
	}

	t.Run("re-applies on successive reconciles once Ready, picking up spec edits", func(t *testing.T) {
		var applied [][]string
		r := &Reconciler{setDynamicConfig: func(_ context.Context, _ kubernetes.Interface, cr *rcvb2.RedisCluster) error {
			applied = append(applied, cr.Spec.RedisConfig.DynamicConfig)
			return nil
		}}

		assert.NoError(t, r.reapplyDynamicConfigIfReady(context.TODO(), newCluster(rcvb2.RedisClusterReady, "100mb")))
		assert.NoError(t, r.reapplyDynamicConfigIfReady(context.TODO(), newCluster(rcvb2.RedisClusterReady, "200mb")))
		assert.Equal(t, [][]string{{"maxmemory 100mb"}, {"maxmemory 200mb"}}, applied)
	})

	t.Run("skips clusters that are not Ready", func(t *testing.T) {
		for _, state := range []rcvb2.RedisClusterState{
			rcvb2.RedisClusterInitializing,
			rcvb2.RedisClusterBootstrap,
			rcvb2.RedisClusterFailed,
			"",
		} {
			called := false
			r := &Reconciler{setDynamicConfig: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error {
				called = true
				return nil
			}}
			assert.NoError(t, r.reapplyDynamicConfigIfReady(context.TODO(), newCluster(state, "100mb")))
			assert.False(t, called, "dynamic config applied in state %q", state)
		}
	})

	t.Run("returns the apply error", func(t *testing.T) {
		wantErr := errors.New("CONFIG SET failed")
		r := &Reconciler{setDynamicConfig: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error {
			return wantErr
		}}
		assert.ErrorIs(t, r.reapplyDynamicConfigIfReady(context.TODO(), newCluster(rcvb2.RedisClusterReady, "100mb")), wantErr)
	})
}

func TestReconcileRetriesWhenClusterTopologyIsUnavailable(t *testing.T) {
	// A local non-Redis endpoint causes topology discovery to fail.
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	addr := server.Listener.Addr().(*net.TCPAddr)
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))

	scheme := runtime.NewScheme()
	require.NoError(t, rcvb2.AddToScheme(scheme))
	instance := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", UID: "cluster-uid"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize: ptr.To(int32(1)),
			Port:        ptr.To(addr.Port),
		},
		Status: rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterReady,
			ReadyLeaderReplicas:   1,
			ReadyFollowerReplicas: 1,
		},
	}
	leader := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "example-leader-0", Namespace: instance.Namespace},
		Status:     corev1.PodStatus{PodIP: addr.IP.String()},
	}
	for _, tt := range []struct {
		name      string
		slots     int
		wantError string
	}{
		{"bootstrap probes the leader before reset", 0, "bootstrapping example-leader-0: checking topology before CLUSTER RESET"},
		{"formed cluster checks membership", 16384, "failed to get Redis cluster topology"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{
				Client:      clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(instance).Build(),
				StatefulSet: &fakeStatefulSet{replicas: 1, ready: true},
				K8sClient:   k8sfake.NewSimpleClientset(leader),
				Checker:     &fakeChecker{slotsAssigned: tt.slots},
				Recorder:    record.NewFakeRecorder(10),
			}

			_, err := r.Reconcile(t.Context(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace},
			})
			require.ErrorContains(t, err, tt.wantError)
		})
	}
}

func TestMembershipRefusesPartialSlotCoverage(t *testing.T) {
	cr := &rcvb2.RedisCluster{Spec: rcvb2.RedisClusterSpec{ClusterSize: ptr.To(int32(1))}}
	r := &Reconciler{Checker: &fakeChecker{slotsAssigned: 8192}}
	_, err := r.reconcileMembership(t.Context(), cr)
	require.ErrorContains(t, err, "8192 of 16384 slots assigned")

	cr.Spec.ClusterSize = ptr.To(int32(3))
	_, err = r.reconcileLeaderMembership(t.Context(), cr, 2, 3)
	require.ErrorContains(t, err, "8192 of 16384 slots assigned")
}

func TestBootstrapRefusesFullyAssignedSlotsWithNoVisibleLeaders(t *testing.T) {
	cr := &rcvb2.RedisCluster{Spec: rcvb2.RedisClusterSpec{ClusterSize: ptr.To(int32(3))}}
	r := &Reconciler{Checker: &fakeChecker{slotsAssigned: 16384}}
	_, err := r.reconcileLeaderMembership(t.Context(), cr, 0, 3)
	require.ErrorContains(t, err, "all slots are assigned but no leaders are visible")
}

func TestBootstrapPropagatesCreationError(t *testing.T) {
	cr := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize: ptr.To(int32(3)), ClusterVersion: ptr.To("v7"), Port: ptr.To(6379),
			KubernetesConfig: commonapi.KubernetesConfig{ExistingPasswordSecret: &commonapi.ExistingPasswordSecret{Name: ptr.To("redis-auth"), Key: ptr.To("password")}},
		},
	}
	r := &Reconciler{
		Checker: &fakeChecker{}, K8sClient: k8sfake.NewSimpleClientset(),
		probeTopology: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error) {
			return false, nil
		},
	}
	_, err := r.reconcileLeaderMembership(t.Context(), cr, 1, 3)
	require.ErrorContains(t, err, "error checking pod authentication config")
}

func TestLeaderMembershipProbesBeforeBootstrap(t *testing.T) {
	cr := &rcvb2.RedisCluster{Spec: rcvb2.RedisClusterSpec{ClusterSize: ptr.To(int32(3))}}
	for _, tt := range []struct {
		name       string
		remembered bool
		err        error
	}{
		{"isolated leader zero, another pod remembers", true, nil},
		{"leader unreadable, other leaders fresh", false, errors.New("leader probe failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var repaired, probed bool
			r := &Reconciler{
				Checker: &fakeChecker{slotsAssigned: 0},
				probeTopology: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error) {
					probed = true
					return tt.remembered, tt.err
				},
				repairNodes: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error {
					repaired = true
					return nil
				},
			}
			result, err := r.reconcileLeaderMembership(t.Context(), cr, 1, 3)
			require.True(t, probed)
			require.Equal(t, tt.remembered, repaired)
			require.ErrorIs(t, err, tt.err)
			if tt.remembered {
				require.Equal(t, 15*time.Second, result.RequeueAfter)
			}
		})
	}
}

func TestReconcileKeepsWorkloadUntilRetirementCompletes(t *testing.T) {
	stop := errors.New("retained peer rejected CLUSTER FORGET")
	for _, tt := range []struct {
		role, outcome string
		pending       bool
		err           error
	}{
		{"leader", "waiting", true, nil}, {"leader", "error", false, stop}, {"follower", "waiting", true, nil}, {"follower", "error", false, stop},
	} {
		t.Run(tt.role+"/"+tt.outcome, func(t *testing.T) {
			cr := &rcvb2.RedisCluster{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "default"}, Spec: rcvb2.RedisClusterSpec{ClusterSize: ptr.To(int32(3))}}
			cr.Spec.RedisFollower.Replicas = ptr.To(int32(2))
			cr.Status.ReadyLeaderReplicas, cr.Status.ReadyFollowerReplicas = 3, 2
			replicas := int32(3)
			if tt.role == "leader" {
				replicas = 4
			}
			scheme := runtime.NewScheme()
			require.NoError(t, rcvb2.AddToScheme(scheme))
			recorder := record.NewFakeRecorder(2)
			kube := k8sfake.NewSimpleClientset()
			r := &Reconciler{
				Client:    clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build(),
				K8sClient: kube, StatefulSet: &fakeStatefulSet{ready: true, replicas: replicas}, Recorder: recorder,
			}
			called := false
			retire := func(_ context.Context, _ kubernetes.Interface, _ *rcvb2.RedisCluster, current, desired int32) (bool, error) {
				called = true
				require.Equal(t, replicas, current)
				require.Equal(t, replicas-1, desired)
				return tt.pending, tt.err
			}
			if tt.role == "leader" {
				r.retireLeaders = retire
			} else {
				r.retireFollowers = retire
			}
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: cr.Name, Namespace: cr.Namespace}})
			require.True(t, called)
			require.ErrorIs(t, err, tt.err)
			if tt.pending {
				require.Equal(t, 10*time.Second, result.RequeueAfter)
			} else {
				require.Len(t, recorder.Events, 1)
				require.Contains(t, <-recorder.Events, "Warning RedisClusterDownscale "+stop.Error())
			}
			for _, action := range kube.Actions() {
				require.False(t, action.Matches("update", "statefulsets"))
				require.False(t, action.Matches("patch", "statefulsets"))
			}
		})
	}
}

// A RedisCluster that is already Ready must still be verified against the
// cluster itself: the readiness counters come from the StatefulSets, so they
// stay at the desired values even when the cluster has lost a shard (issue
// #1985).
func TestReconcileReadyStatusRechecksHealthAfterReady(t *testing.T) {
	tests := []readyStatusCase{
		{
			name:        "unhealthy cluster leaves Ready",
			state:       rcvb2.RedisClusterReady,
			healthy:     false,
			counts:      true,
			wantState:   rcvb2.RedisClusterFailed,
			wantReason:  "RedisCluster health check failed",
			wantChecked: true,
		},
		{
			name:        "healthy cluster stays Ready",
			state:       rcvb2.RedisClusterReady,
			healthy:     true,
			counts:      true,
			wantState:   rcvb2.RedisClusterReady,
			wantReason:  rcvb2.ReadyClusterReason,
			wantChecked: true,
		},
		{
			name:        "unhealthy cluster keeps a non-ready state",
			state:       rcvb2.RedisClusterBootstrap,
			healthy:     false,
			counts:      true,
			wantState:   rcvb2.RedisClusterBootstrap,
			wantChecked: true,
		},
		{
			name:        "not ready replicas short-circuit before the health check",
			state:       rcvb2.RedisClusterReady,
			healthy:     false,
			counts:      false,
			wantState:   rcvb2.RedisClusterReady,
			wantReason:  rcvb2.ReadyClusterReason,
			wantChecked: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runReadyStatusCase(t, tt)
		})
	}
}

type readyStatusCase struct {
	name        string
	state       rcvb2.RedisClusterState
	healthy     bool
	counts      bool
	wantState   rcvb2.RedisClusterState
	wantReason  string
	wantChecked bool
}

func runReadyStatusCase(t *testing.T, tt readyStatusCase) {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, rcvb2.AddToScheme(scheme))

	instance := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "default"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize:   ptr.To(int32(3)),
			RedisFollower: rcvb2.RedisFollower{RedisFollower: commonapi.RedisFollower{Replicas: ptr.To(int32(3))}},
		},
		Status: rcvb2.RedisClusterStatus{
			State:                 tt.state,
			Reason:                rcvb2.ReadyClusterReason,
			ReadyLeaderReplicas:   3,
			ReadyFollowerReplicas: 3,
		},
	}
	if !tt.counts {
		instance.Status.ReadyFollowerReplicas = 2
	}
	client := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	checked := false
	r := &Reconciler{
		Client:    client,
		K8sClient: k8sfake.NewSimpleClientset(),
		healthCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) bool {
			checked = true
			return tt.healthy
		},
	}

	result, err := r.reconcileReadyStatus(t.Context(), instance)
	require.NoError(t, err)
	require.True(t, result.IsZero())
	assert.Equal(t, tt.wantChecked, checked)

	updated := &rcvb2.RedisCluster{}
	require.NoError(t, client.Get(t.Context(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated))
	assert.Equal(t, tt.wantState, updated.Status.State)
	if tt.wantReason != "" {
		assert.Equal(t, tt.wantReason, updated.Status.Reason)
	}
}

// The health check must not turn into a status write loop once the cluster is
// already reported as Failed for the same reason.
func TestReconcileReadyStatusDoesNotRewriteUnchangedFailedStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, rcvb2.AddToScheme(scheme))

	instance := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "default"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize: ptr.To(int32(3)),
		},
		Status: rcvb2.RedisClusterStatus{
			State:               rcvb2.RedisClusterFailed,
			Reason:              "RedisCluster health check failed",
			ReadyLeaderReplicas: 3,
		},
	}
	unexpectedWrite := errors.New("unchanged status must not be written")
	client := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return unexpectedWrite
			},
		}).
		Build()
	r := &Reconciler{
		Client:    client,
		K8sClient: k8sfake.NewSimpleClientset(),
		healthCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) bool {
			return false
		},
	}

	result, err := r.reconcileReadyStatus(t.Context(), instance)
	require.NoError(t, err)
	require.True(t, result.IsZero())
}
