package service

import (
	"context"
	"errors"
	"testing"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newExpected(t *testing.T) *corev1.Service {
	t.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "redis",
			Namespace:   "default",
			Labels:      map[string]string{"app": "redis"},
			Annotations: map[string]string{"example.com/owner": "redis"},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "redis"},
			Ports:    []corev1.ServicePort{{Name: "redis", Port: 6379}},
		},
	}
	require.NoError(t, recordAppliedSpec(svc))
	return svc
}

// asStored returns svc as the API server stores it, with its defaults filled in.
func asStored(svc *corev1.Service) *corev1.Service {
	stored := svc.DeepCopy()
	stored.Spec.Type = corev1.ServiceTypeClusterIP
	stored.Spec.ClusterIP = "10.96.0.10"
	stored.Spec.ClusterIPs = []string{"10.96.0.10"}
	stored.Spec.SessionAffinity = corev1.ServiceAffinityNone
	stored.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	stored.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicySingleStack)
	stored.Spec.InternalTrafficPolicy = ptr.To(corev1.ServiceInternalTrafficPolicyCluster)
	for i := range stored.Spec.Ports {
		stored.Spec.Ports[i].Protocol = corev1.ProtocolTCP
		stored.Spec.Ports[i].TargetPort = intstr.FromInt32(stored.Spec.Ports[i].Port)
	}
	return stored
}

type needUpdateCase struct {
	name         string
	expected     *corev1.Service
	existed      func() *corev1.Service
	wantMetadata bool
	wantSpec     bool
}

func assertNeedUpdateCases(t *testing.T, tests []needUpdateCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadataChanged, specChanged, err := needUpdate(tt.expected, tt.existed())
			require.NoError(t, err)
			assert.Equal(t, tt.wantMetadata, metadataChanged, "metadataChanged")
			assert.Equal(t, tt.wantSpec, specChanged, "specChanged")
		})
	}
}

func TestNeedUpdateNoOpsAndPreUpgrade(t *testing.T) {
	expected := newExpected(t)
	assertNeedUpdateCases(t, []needUpdateCase{
		{
			name:     "server defaults alone do not need an update",
			expected: expected,
			existed:  func() *corev1.Service { return asStored(expected) },
		},
		{
			name:     "extra external annotation on live service does not need an update",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				s.Annotations["external.io/note"] = "keep"
				return s
			},
		},
		{
			name:     "missing last-applied annotation on pre-upgrade service triggers spec record",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				delete(s.Annotations, patch.LastAppliedConfig)
				return s
			},
			wantSpec: true,
		},
	})
}

func TestNeedUpdateSelectorAndPortDrift(t *testing.T) {
	expected := newExpected(t)
	changedPort := newExpected(t)
	changedPort.Spec.Ports[0].Port = 6380
	require.NoError(t, recordAppliedSpec(changedPort))

	assertNeedUpdateCases(t, []needUpdateCase{
		{
			name:     "desired port change is detected",
			expected: changedPort,
			existed:  func() *corev1.Service { return asStored(expected) },
			wantSpec: true,
		},
		{
			name:     "live port edited with identical last-applied annotation is detected",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				s.Spec.Ports[0].Port = 6380
				return s
			},
			wantSpec: true,
		},
		{
			name:     "live selector value edited is detected",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				s.Spec.Selector = map[string]string{"app": "other"}
				return s
			},
			wantSpec: true,
		},
		{
			name:     "extra live selector key is detected",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				s.Spec.Selector["zone"] = "west"
				return s
			},
			wantSpec: true,
		},
		{
			name:     "extra live port is detected",
			expected: expected,
			existed: func() *corev1.Service {
				s := asStored(expected)
				s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "extra", Port: 9999, Protocol: corev1.ProtocolTCP})
				return s
			},
			wantSpec: true,
		},
	})
}

func TestReconcile(t *testing.T) {
	ctx := context.Background()
	cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	desired := func() corev1.Service {
		svc := *newExpected(t)
		delete(svc.Annotations, patch.LastAppliedConfig)
		return svc
	}

	created, err := Reconcile(ctx, cli, desired(), nil)
	require.NoError(t, err)
	assert.Contains(t, created.Annotations, patch.LastAppliedConfig)

	again, err := Reconcile(ctx, cli, desired(), nil)
	require.NoError(t, err)
	assert.Equal(t, created.ResourceVersion, again.ResourceVersion)
}

func TestReconcileRemovesExtraSelectorAndPortsWhilePreservingClusterIP(t *testing.T) {
	ctx := context.Background()
	live := asStored(newExpected(t))
	live.Spec.Selector["zone"] = "west"
	live.Spec.Ports = append(live.Spec.Ports, corev1.ServicePort{Name: "extra", Port: 9999, Protocol: corev1.ProtocolTCP})

	cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(live).Build()
	desired := *newExpected(t)
	delete(desired.Annotations, patch.LastAppliedConfig)

	updated, err := Reconcile(ctx, cli, desired, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"app": "redis"}, updated.Spec.Selector)
	assert.Equal(t, []corev1.ServicePort{{Name: "redis", Port: 6379}}, updated.Spec.Ports)
	assert.Equal(t, "10.96.0.10", updated.Spec.ClusterIP)
	assert.Equal(t, []string{"10.96.0.10"}, updated.Spec.ClusterIPs)
}

func TestReconcileReturnsErrorWithoutPanicking(t *testing.T) {
	ctx := context.Background()
	live := asStored(newExpected(t))
	live.Spec.Selector["zone"] = "west"
	boom := errors.New("update rejected")

	cli := clientfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(live).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return boom
			},
		}).
		Build()

	desired := *newExpected(t)
	delete(desired.Annotations, patch.LastAppliedConfig)

	got, err := Reconcile(ctx, cli, desired, nil)
	require.ErrorIs(t, err, boom)
	assert.Equal(t, types.NamespacedName{Namespace: "default", Name: "redis"}, types.NamespacedName{Namespace: got.Namespace, Name: got.Name})
}
