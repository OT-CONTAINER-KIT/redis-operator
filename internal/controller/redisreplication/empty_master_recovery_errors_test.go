package redisreplication

import (
	"context"
	"errors"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type failingPromoter struct {
	attempts int
}

func (p *failingPromoter) PromoteToMaster(context.Context, redis.ConnectionInfo) error {
	p.attempts++
	return errors.New("READONLY")
}

type failingKeyCounts struct {
	fakeChecker
}

func (*failingKeyCounts) GetReplicationKeyCounts(context.Context, *rrvb2.RedisReplication, []string) (map[string]int64, error) {
	return nil, errors.New("list pods: timeout")
}

func completeTopology() k8sutils.RedisReplicationTopology {
	return k8sutils.RedisReplicationTopology{Masters: []string{pod1}, Slaves: []string{pod0, pod2}}
}

func TestEmptyMasterRecoveryAttachesNothingWhenThePromotionFails(t *testing.T) {
	f := newEmptyMasterFixture(t, true)
	promoter := &failingPromoter{}
	f.promoter = promoter
	recorded := f.recordedMaster(t)

	for range 3 {
		_, _ = f.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.inst)})
	}

	require.Positive(t, promoter.attempts)
	require.Empty(t, f.links)
	require.Empty(t, f.configured)
	require.Equal(t, recorded, f.recordedMaster(t))
}

func TestEmptyMasterRecoveryAttachesAfterAPromotionItCouldNotRecord(t *testing.T) {
	f := newEmptyMasterFixture(t, true)
	working := f.Client
	statusUnavailable := errors.New("etcd leader changed")
	f.Client = clientfake.NewClientBuilder().WithScheme(f.Scheme()).WithStatusSubresource(f.inst).WithObjects(f.inst.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return statusUnavailable
			},
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return statusUnavailable
			},
		}).Build()

	require.Equal(t, promotedMasterRecheckInterval, f.reconcile(t))
	require.Equal(t, []string{pod0IP}, f.promoted)
	require.Empty(t, f.links)
	require.NotEqual(t, pod0, f.recordedMaster(t))

	f.Client = working
	require.Equal(t, 30*time.Second, f.reconcile(t))
	require.Equal(t, []string{pod0IP}, f.promoted, "the promoted pod is not promoted again")
	require.Equal(t, []replicationLink{{pods: []string{pod1, pod0, pod2}, master: pod0}}, f.links)
	require.Equal(t, pod0, f.recordedMaster(t))
}

func TestEmptyMasterRecoveryDoesNotSurveyWithoutKeyCounts(t *testing.T) {
	f := newEmptyMasterFixture(t, true)
	f.Checker = &failingKeyCounts{}

	_, err := f.surveyReplication(context.Background(), f.inst, completeTopology())
	require.ErrorContains(t, err, "list pods: timeout")
}

func TestEmptyMasterRecoveryNeedsTheRedisCredentials(t *testing.T) {
	for name, breakSpec := range map[string]func(*rrvb2.RedisReplication){
		"the password secret is missing": func(inst *rrvb2.RedisReplication) {
			inst.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("missing"), Key: ptr.To("password")}
		},
		"the TLS secret is missing": func(inst *rrvb2.RedisReplication) {
			inst.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "missing"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, true)
			breakSpec(f.inst)

			_, err := f.surveyReplication(context.Background(), f.inst, completeTopology())
			require.Error(t, err)

			dataHolder := newRunningPodForTest("default", pod0, pod0IP, nil, true)
			err = f.promoteDataHoldingPod(context.Background(), f.inst, dataHolder)
			require.Error(t, err)
			require.NotErrorIs(t, err, errMasterPromoted)
			require.Empty(t, f.promoted)
		})
	}
}

func TestReplicationRoundReobservesWithTheRoundObservationWhenThereIsNoSentinel(t *testing.T) {
	obs, err := (&replicationRound{}).reobserve()
	require.NoError(t, err)
	require.Nil(t, obs)
}
