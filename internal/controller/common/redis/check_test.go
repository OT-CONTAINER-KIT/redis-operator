package redis

import (
	"context"
	"errors"
	"fmt"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestGetMasterFromReplicationSkipsUnreachableAndUnreadyPods(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11")
	labels := map[string]string{"app": rr.GetStatefulSetName()}
	objects = append(objects, newLabeledRedisPod(rr.GetStatefulSetName()+"-2", labels, "10.0.0.12", corev1.PodRunning, false))
	redisClient := &fakeRedisClient{
		errByHost:      map[string]error{"10.0.0.10": errors.New("dial tcp 10.0.0.10:6379: i/o timeout")},
		isMasterByHost: map[string]bool{"10.0.0.11": true, "10.0.0.12": true},
		replicasByHost: map[string]int{"10.0.0.11": 1, "10.0.0.12": 1},
	}
	c := &checker{redis: redisClient, k8s: k8sfake.NewSimpleClientset(objects...)}

	master, err := c.GetMasterFromReplication(context.Background(), rr)
	require.NoError(t, err)

	assert.Equal(t, rr.GetStatefulSetName()+"-1", master.Name)
	assert.NotContains(t, redisClient.connectHosts, "10.0.0.12")
}

func TestGetReplicationKeyCountsSkipsUnprobeableAndFailedPods(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11")
	labels := map[string]string{"app": rr.GetStatefulSetName()}
	objects = append(objects, newLabeledRedisPod(rr.GetStatefulSetName()+"-2", labels, "10.0.0.12", corev1.PodRunning, false))
	redisClient := &fakeRedisClient{
		keyCountByHost:    map[string]int64{"10.0.0.11": 120, "10.0.0.12": 120},
		keyCountErrByHost: map[string]error{"10.0.0.10": errors.New("dial tcp 10.0.0.10:6379: i/o timeout")},
	}
	c := &checker{redis: redisClient, k8s: k8sfake.NewSimpleClientset(objects...)}

	keyCounts, err := c.GetReplicationKeyCounts(context.Background(), rr, []string{
		rr.GetStatefulSetName() + "-0",
		rr.GetStatefulSetName() + "-1",
		rr.GetStatefulSetName() + "-2",
		rr.GetStatefulSetName() + "-3",
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]int64{rr.GetStatefulSetName() + "-1": 120}, keyCounts)
	assert.NotContains(t, redisClient.connectHosts, "10.0.0.12")
}

func newReplicationFixture(podIPs ...string) (*rrvb2.RedisReplication, []runtime.Object) {
	rr := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
		Spec:       rrvb2.RedisReplicationSpec{Size: ptr.To(int32(len(podIPs)))},
	}
	labels := map[string]string{"app": rr.GetStatefulSetName()}
	objects := []runtime.Object{
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: rr.GetStatefulSetName(), Namespace: "default"},
			Spec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(len(podIPs))),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
			},
		},
	}
	for i, podIP := range podIPs {
		objects = append(objects, newLabeledRedisPod(fmt.Sprintf("%s-%d", rr.GetStatefulSetName(), i), labels, podIP, corev1.PodRunning, true))
	}
	return rr, objects
}

func TestGetPassword(t *testing.T) {
	k8s := k8sfake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "auth", Namespace: "default"}, Data: map[string][]byte{"pass": []byte("secret\n")}})
	for _, tc := range []struct {
		name      string
		ref       *commonapi.ExistingPasswordSecret
		want, err string
	}{
		{name: "no secret"},
		{name: "trimmed", ref: &commonapi.ExistingPasswordSecret{Name: ptr.To("auth"), Key: ptr.To("pass")}, want: "secret"},
		{name: "nil name", ref: &commonapi.ExistingPasswordSecret{Key: ptr.To("pass")}, err: "password secret name and key must both be set"},
		{name: "nil key", ref: &commonapi.ExistingPasswordSecret{Name: ptr.To("auth")}, err: "password secret name and key must both be set"},
		{name: "empty name", ref: &commonapi.ExistingPasswordSecret{Name: ptr.To(""), Key: ptr.To("pass")}, err: "password secret name and key must both be set"},
		{name: "empty key", ref: &commonapi.ExistingPasswordSecret{Name: ptr.To("auth"), Key: ptr.To("")}, err: "password secret name and key must both be set"},
		{name: "missing key", ref: &commonapi.ExistingPasswordSecret{Name: ptr.To("auth"), Key: ptr.To("missing")}, err: "secret key not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			password, err := NewChecker(k8s).GetPassword(context.Background(), "default", tc.ref)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, password)
		})
	}
}
