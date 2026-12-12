package rediscluster

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
func readyStatusCases() []readyStatusCase {
	return []readyStatusCase{
		{
			name: "unhealthy cluster leaves Ready", state: rcvb2.RedisClusterReady, counts: true,
			wantState: rcvb2.RedisClusterFailed, wantReason: "RedisCluster health check failed",
			wantHealthCheck: true, wantRequeueAfter: 10 * time.Second,
		},
		{
			name: "observation error keeps Ready and requeues", state: rcvb2.RedisClusterReady,
			healthErr: errors.New("transient read error"), counts: true,
			wantState: rcvb2.RedisClusterReady, wantReason: rcvb2.ReadyClusterReason,
			wantHealthCheck: true, wantErr: true,
		},
		{
			name: "healthy cluster stays Ready without running cluster check exec", state: rcvb2.RedisClusterReady,
			healthy: true, counts: true, wantState: rcvb2.RedisClusterReady,
			wantReason: rcvb2.ReadyClusterReason, wantHealthCheck: true,
		},
		{
			name: "unhealthy cluster keeps a non-ready state", state: rcvb2.RedisClusterBootstrap,
			counts: true, wantState: rcvb2.RedisClusterBootstrap, wantHealthCheck: true,
		},
		{
			name: "healthy Failed cluster recovers to Ready when clusterReadyCheck passes", state: rcvb2.RedisClusterFailed,
			healthy: true, readyCheck: true, counts: true, wantState: rcvb2.RedisClusterReady,
			wantReason: rcvb2.ReadyClusterReason, wantHealthCheck: true, wantReadyCheck: true, wantDynamicConfig: true,
		},
		{
			name: "healthy Failed cluster stays Failed when clusterReadyCheck fails", state: rcvb2.RedisClusterFailed,
			healthy: true, counts: true, wantState: rcvb2.RedisClusterFailed,
			wantHealthCheck: true, wantReadyCheck: true,
		},
		{
			name: "not ready replicas short-circuit before the health check", state: rcvb2.RedisClusterReady,
			wantState: rcvb2.RedisClusterReady, wantReason: rcvb2.ReadyClusterReason,
		},
	}
}

func TestReconcileReadyStatusRechecksHealthAfterReady(t *testing.T) {
	for _, tt := range readyStatusCases() {
		t.Run(tt.name, func(t *testing.T) {
			runReadyStatusCase(t, tt)
		})
	}
}

type readyStatusCase struct {
	name              string
	state             rcvb2.RedisClusterState
	healthy           bool
	healthErr         error
	readyCheck        bool
	counts            bool
	wantState         rcvb2.RedisClusterState
	wantReason        string
	wantHealthCheck   bool
	wantReadyCheck    bool
	wantDynamicConfig bool
	wantRequeueAfter  time.Duration
	wantErr           bool
}

func runReadyStatusCase(t *testing.T, tt readyStatusCase) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, rcvb2.AddToScheme(scheme))

	instance := newReadyReconcileCluster(3, 3, 6379)
	instance.Status.State = tt.state
	if !tt.counts {
		instance.Status.ReadyFollowerReplicas = 2
	}
	client := clientfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(instance).WithObjects(instance).Build()
	var healthChecked, readyChecked, dynamicApplied bool
	r := &Reconciler{
		Client:    client,
		K8sClient: k8sfake.NewSimpleClientset(),
		clusterHealthCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error) {
			healthChecked = true
			return tt.healthy, tt.healthErr
		},
		clusterReadyCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) bool {
			readyChecked = true
			return tt.readyCheck
		},
		setDynamicConfig: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error {
			dynamicApplied = true
			return nil
		},
	}

	result, err := r.reconcileReadyStatus(t.Context(), instance)
	assert.Equal(t, tt.wantErr, err != nil)
	assert.Equal(t, tt.wantRequeueAfter, result.RequeueAfter)
	assert.Equal(t, tt.wantHealthCheck, healthChecked)
	assert.Equal(t, tt.wantReadyCheck, readyChecked)
	assert.Equal(t, tt.wantDynamicConfig, dynamicApplied)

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
			State:                 rcvb2.RedisClusterFailed,
			Reason:                "RedisCluster health check failed",
			ReadyLeaderReplicas:   3,
			ReadyFollowerReplicas: 3,
		},
	}
	statusWrites := 0
	client := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				statusWrites++
				return errors.New("unchanged status must not be written")
			},
		}).
		Build()
	healthChecked, readyChecked := false, false
	r := &Reconciler{
		Client:    client,
		K8sClient: k8sfake.NewSimpleClientset(),
		clusterHealthCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error) {
			healthChecked = true
			return false, nil
		},
		clusterReadyCheck: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) bool {
			readyChecked = true
			return false
		},
	}

	result, err := r.reconcileReadyStatus(t.Context(), instance)
	require.NoError(t, err)
	require.True(t, result.IsZero())
	assert.True(t, healthChecked)
	assert.False(t, readyChecked)
	assert.Zero(t, statusWrites)
}

func TestReconcileMarksReadyClusterFailedWhenMembershipLosesShard(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	nodesReply := strings.Join([]string{
		"id-1 127.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460",
		"id-2 127.0.0.1:6379@16379 master - 0 0 2 connected 5461-10921",
		"id-3 127.0.0.1:6379@16379 slave id-1 0 0 3 connected",
		"id-4 127.0.0.1:6379@16379 slave id-2 0 0 4 connected",
	}, "\n")
	infoReply := "cluster_state:fail\r\ncluster_slots_assigned:10922\r\ncluster_slots_ok:10922\r\ncluster_slots_fail:0\r\n"
	host, port := startFakeClusterRESPServer(t, nodesReply, infoReply, "id-1")

	instance := newReadyReconcileCluster(3, 3, port)
	pods := makeReadyClusterPods(instance.Namespace, instance.Name, host, 3, 3)
	r, cl, dynamicCalled := newFullReconcileTestReconciler(t, instance, 3, 10922, pods)

	_, err := r.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace},
	})
	require.ErrorContains(t, err, "10922 of 16384 slots assigned")
	assert.False(t, *dynamicCalled)

	updated := &rcvb2.RedisCluster{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated))
	assert.Equal(t, rcvb2.RedisClusterFailed, updated.Status.State)
	assert.Equal(t, "RedisCluster health check failed", updated.Status.Reason)
}

func TestReconcileSkipsDynamicConfigAfterHealthFailure(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "absent"))
	nodesReply := strings.Join([]string{
		"id-1 127.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-16383",
		"id-2 127.0.0.1:6379@16379 slave id-1 0 0 2 connected",
	}, "\n")
	infoReply := "cluster_state:fail\r\ncluster_slots_assigned:10923\r\ncluster_slots_ok:10923\r\ncluster_slots_fail:5461\r\n"
	host, port := startFakeClusterRESPServer(t, nodesReply, infoReply, "id-1")

	instance := newReadyReconcileCluster(1, 1, port)
	pods := makeReadyClusterPods(instance.Namespace, instance.Name, host, 1, 1)
	r, cl, dynamicCalled := newFullReconcileTestReconciler(t, instance, 1, 16384, pods)

	result, err := r.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace},
	})
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)
	assert.False(t, *dynamicCalled)

	updated := &rcvb2.RedisCluster{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}, updated))
	assert.Equal(t, rcvb2.RedisClusterFailed, updated.Status.State)
	assert.Equal(t, "RedisCluster health check failed", updated.Status.Reason)
}

func newReadyReconcileCluster(leaders, followers int32, port int) *rcvb2.RedisCluster {
	return &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "example",
			Namespace:  "default",
			UID:        "cluster-uid",
			Finalizers: []string{RedisClusterFinalizer},
		},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize: ptr.To(leaders),
			Port:        ptr.To(port),
			RedisFollower: rcvb2.RedisFollower{
				RedisFollower: commonapi.RedisFollower{Replicas: ptr.To(followers)},
			},
		},
		Status: rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterReady,
			Reason:                rcvb2.ReadyClusterReason,
			ReadyLeaderReplicas:   leaders,
			ReadyFollowerReplicas: followers,
		},
	}
}

func makeReadyClusterPods(namespace, name, ip string, leaders, followers int32) []runtime.Object {
	var pods []runtime.Object
	for i := range leaders {
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-leader-%d", name, i), Namespace: namespace},
			Status:     corev1.PodStatus{PodIP: ip},
		})
	}
	for i := range followers {
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-follower-%d", name, i), Namespace: namespace},
			Status:     corev1.PodStatus{PodIP: ip},
		})
	}
	return pods
}

func newFullReconcileTestReconciler(t *testing.T, instance *rcvb2.RedisCluster, replicas int32, slots int, pods []runtime.Object) (*Reconciler, client.Client, *bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, rcvb2.AddToScheme(scheme))

	cl := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(instance).
		WithObjects(instance).
		Build()
	dynamicCalled := false
	r := &Reconciler{
		Client:      cl,
		StatefulSet: &fakeStatefulSet{replicas: replicas, ready: true},
		K8sClient:   k8sfake.NewSimpleClientset(pods...),
		Checker:     &fakeChecker{slotsAssigned: slots},
		Recorder:    record.NewFakeRecorder(10),
		setDynamicConfig: func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error {
			dynamicCalled = true
			return nil
		},
	}
	return r, cl, &dynamicCalled
}

func startFakeClusterRESPServer(t *testing.T, nodesReply, infoReply, myID string) (string, int) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var mu sync.Mutex
	var conns []net.Conn
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				serveFakeClusterRESPConn(c, nodesReply, infoReply, myID)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	return host, port
}

func serveFakeClusterRESPConn(conn net.Conn, nodesReply, infoReply, myID string) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		args, err := readTestRESPCommand(reader)
		if err != nil {
			return
		}
		reply := fakeClusterRESPReply(args, nodesReply, infoReply, myID)
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func fakeClusterRESPReply(args []string, nodesReply, infoReply, myID string) string {
	if len(args) == 0 {
		return "-ERR empty command\r\n"
	}
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		return "%1\r\n$5\r\nproto\r\n:3\r\n"
	case "CLIENT":
		return "+OK\r\n"
	case "PING":
		return "+PONG\r\n"
	case "INFO":
		const linkUp = "master_link_status:up\r\n"
		return fmt.Sprintf("$%d\r\n%s\r\n", len(linkUp), linkUp)
	case "CLUSTER":
		if len(args) > 1 {
			return fakeClusterSubcommandReply(strings.ToUpper(args[1]), nodesReply, infoReply, myID)
		}
	}
	return "-ERR unknown command\r\n"
}

func fakeClusterSubcommandReply(sub, nodesReply, infoReply, myID string) string {
	switch sub {
	case "NODES":
		return fmt.Sprintf("$%d\r\n%s\r\n", len(nodesReply), nodesReply)
	case "INFO":
		return fmt.Sprintf("$%d\r\n%s\r\n", len(infoReply), infoReply)
	case "MYID":
		return fmt.Sprintf("$%d\r\n%s\r\n", len(myID), myID)
	case "SLOTS":
		return fmt.Sprintf("*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n$9\r\n127.0.0.1\r\n:6379\r\n$%d\r\n%s\r\n", len(myID), myID)
	default:
		return "-ERR unknown command\r\n"
	}
}

func readTestRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP prefix %q", line)
	}
	argc, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, argc)
	for range argc {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(hdr, "$"), "\r\n"))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:n]))
	}
	return args, nil
}
