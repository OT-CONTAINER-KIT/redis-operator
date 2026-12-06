package k8sutils

import (
	"context"
	"fmt"
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var defaultExporterPortProvider exporterPortProvider = func() (int, bool) {
	return common.RedisExporterPort, true
}

func TestGenerateServiceDef(t *testing.T) {
	sentinelPort := corev1.ServicePort{
		Name: "sentinel-client", Protocol: corev1.ProtocolTCP,
		Port: common.SentinelPort, TargetPort: intstr.FromInt(common.SentinelPort),
	}
	redisPort := corev1.ServicePort{
		Name: "redis-client", Protocol: corev1.ProtocolTCP,
		Port: common.RedisPort, TargetPort: intstr.FromInt(common.RedisPort),
	}
	for _, tt := range []struct {
		name          string
		role          string
		port          corev1.ServicePort
		clusterIP     string
		enableMetrics exporterPortProvider
		wantPorts     []corev1.ServicePort
	}{
		{"sentinel ClusterIP", "sentinel", sentinelPort, "", disableMetrics, []corev1.ServicePort{sentinelPort}},
		{"sentinel headless", "sentinel", sentinelPort, "None", disableMetrics, []corev1.ServicePort{sentinelPort}},
		{"redis ClusterIP", "redis", redisPort, "", disableMetrics, []corev1.ServicePort{redisPort}},
		{"redis headless", "redis", redisPort, "None", disableMetrics, []corev1.ServicePort{redisPort}},
		{"redis ClusterIP with metrics", "redis", redisPort, "", defaultExporterPortProvider, []corev1.ServicePort{redisPort, *enableMetricsPort(common.RedisExporterPort)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := map[string]string{"role": tt.role}
			meta := metav1.ObjectMeta{Name: "test-service", Labels: labels}
			owner := metav1.OwnerReference{UID: "redis-uid"}
			expected := &corev1.Service{
				TypeMeta: metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Name: meta.Name, Labels: labels, OwnerReferences: []metav1.OwnerReference{owner},
				},
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeClusterIP, ClusterIP: tt.clusterIP,
					Selector: labels, Ports: tt.wantPorts,
				},
			}

			actual := generateServiceDef(meta, tt.enableMetrics, owner, tt.clusterIP == "None", "ClusterIP", int(tt.port.Port))
			assert.Equal(t, expected, actual)
		})
	}
}

func TestGenerateServiceType(t *testing.T) {
	tests := []struct {
		name         string
		serviceType  string
		expectedType corev1.ServiceType
	}{
		{
			name:         "LoadBalancer service type",
			serviceType:  "LoadBalancer",
			expectedType: corev1.ServiceTypeLoadBalancer,
		},
		{
			name:         "NodePort service type",
			serviceType:  "NodePort",
			expectedType: corev1.ServiceTypeNodePort,
		},
		{
			name:         "ClusterIP service type",
			serviceType:  "ClusterIP",
			expectedType: corev1.ServiceTypeClusterIP,
		},
		{
			name:         "Default service type",
			serviceType:  "InvalidServiceType",
			expectedType: corev1.ServiceTypeClusterIP,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualType := generateServiceType(tt.serviceType)
			if actualType != tt.expectedType {
				t.Errorf("Expected service type %v, but got %v", tt.expectedType, actualType)
			}
		})
	}
}

func Test_createService(t *testing.T) {
	tests := []struct {
		name    string
		service *corev1.Service
		exist   bool
		wantErr bool
	}{
		{
			name: "Service created successfully",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "test-namespace",
				},
			},
			wantErr: false,
		},
		{
			name: "Service creation failed already exists",
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "test-namespace",
				},
			},
			exist:   true,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var k8sClient *k8sClientFake.Clientset
			if tt.exist {
				k8sClient = k8sClientFake.NewSimpleClientset(tt.service.DeepCopyObject())
			} else {
				k8sClient = k8sClientFake.NewSimpleClientset()
			}

			err := createService(context.TODO(), k8sClient, tt.service.GetNamespace(), tt.service)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				// Verify the service was created
				got, err := k8sClient.CoreV1().Services(tt.service.GetNamespace()).Get(context.TODO(), tt.service.GetName(), metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Equal(t, tt.service, got)
			}
		})
	}
}

func Test_updateService(t *testing.T) {
	current := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test-service", Namespace: "test-namespace"},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{
			Name: "test-port", Protocol: corev1.ProtocolTCP, Port: 6379, TargetPort: intstr.FromInt(6379),
		}}},
	}
	updated := current.DeepCopy()
	updated.Spec.Ports[0] = corev1.ServicePort{
		Name: "fake-port", Protocol: corev1.ProtocolUDP, Port: 6380, TargetPort: intstr.FromInt(6380),
	}

	t.Run("Service updated successfully", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset(current)
		require.NoError(t, updateService(t.Context(), client, updated.Namespace, updated))
		got, err := client.CoreV1().Services(updated.Namespace).Get(t.Context(), updated.Name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, updated, got)
	})

	t.Run("Service does not exist", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		err := updateService(t.Context(), client, updated.Namespace, updated)
		assert.True(t, apierrors.IsNotFound(err))
	})
}

func Test_getService(t *testing.T) {
	tests := []struct {
		name    string
		have    *corev1.Service
		want    *corev1.Service
		wantErr bool
	}{
		{
			name: "Service exists",
			have: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "test-namespace",
				},
			},
			want: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "test-namespace",
				},
			},
		},
		{
			name: "Service does not exist",
			have: &corev1.Service{},
			want: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service",
					Namespace: "test-namespace",
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var k8sClient *k8sClientFake.Clientset
			if tt.have != nil {
				k8sClient = k8sClientFake.NewSimpleClientset(tt.have.DeepCopyObject())
			} else {
				k8sClient = k8sClientFake.NewSimpleClientset()
			}

			got, err := getService(context.TODO(), k8sClient, tt.want.GetNamespace(), tt.want.GetName())
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestReconcileMetricsService(t *testing.T) {
	namespace := "test-namespace"
	serviceName := "test-redis-metrics"
	selectorLabels := map[string]string{"app": "test-redis"}
	ownerDef := metav1.OwnerReference{
		APIVersion: "redis.redis.opstreelabs.in/v1beta2",
		Kind:       "RedisReplication",
		Name:       "test-redis",
		UID:        "abc-123",
	}
	existingMetricsService := ownedMetricsService(namespace, serviceName, ownerDef)

	for _, tt := range []struct {
		name      string
		enabled   bool
		existing  []runtime.Object
		wantVerbs []string
	}{
		{"enabled creates absent metrics Service", true, nil, []string{"get", "create"}},
		{"enabled updates existing metrics Service", true, []runtime.Object{existingMetricsService}, []string{"get", "update"}},
		{"disabled deletes owned metrics Service", false, []runtime.Object{existingMetricsService}, []string{"get", "delete"}},
		{"disabled skips absent metrics Service", false, nil, []string{"get"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := k8sClientFake.NewSimpleClientset(tt.existing...)
			err := ReconcileMetricsService(t.Context(), namespace, serviceName, selectorLabels, ownerDef, common.RedisExporterPort, tt.enabled, client)
			require.NoError(t, err)

			var verbs []string
			for _, action := range client.Actions() {
				verbs = append(verbs, action.GetVerb())
			}
			assert.Equal(t, tt.wantVerbs, verbs)

			got, err := client.CoreV1().Services(namespace).Get(t.Context(), serviceName, metav1.GetOptions{})
			if !tt.enabled {
				assert.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "metrics", got.Labels["app.kubernetes.io/component"])
			require.Len(t, got.Spec.Ports, 1)
			assert.Equal(t, int32(common.RedisExporterPort), got.Spec.Ports[0].Port)
		})
	}
	t.Run("disabled propagates get errors", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		getErr := apierrors.NewInternalError(fmt.Errorf("simulated apiserver failure"))
		client.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, getErr
		})
		err := ReconcileMetricsService(t.Context(), namespace, serviceName, nil, ownerDef, common.RedisExporterPort, false, client)
		assert.ErrorIs(t, err, getErr)
		require.Len(t, client.Actions(), 1)
		assert.True(t, client.Actions()[0].Matches("get", "services"))
	})
}

func TestReconcileMetricsServicePreservesNameCollisions(t *testing.T) {
	for _, tt := range []struct {
		name     string
		ownerUID types.UID
		refs     []metav1.OwnerReference
	}{
		{"foreign primary Service", "cache-uid", []metav1.OwnerReference{{Name: "cache-metrics", UID: "other-cr-uid"}}},
		{"unowned Service", "cache-uid", nil},
		{"empty owner UID", "", []metav1.OwnerReference{{Name: "cache"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			owner := metav1.OwnerReference{Name: "cache", UID: tt.ownerUID}
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: "cache-metrics", Namespace: "default", UID: "service-uid", OwnerReferences: tt.refs,
			}}
			client := k8sClientFake.NewSimpleClientset(service)

			err := ReconcileMetricsService(t.Context(), service.Namespace, service.Name, nil, owner, common.RedisExporterPort, false, client)
			require.NoError(t, err)
			got, err := client.CoreV1().Services(service.Namespace).Get(t.Context(), service.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, service, got)
		})
	}
}

func TestReconcileMetricsServiceDeleteErrors(t *testing.T) {
	owner := metav1.OwnerReference{Name: "cache", UID: "cache-uid"}
	service := ownedMetricsService("default", "cache-metrics", owner)
	resource := corev1.Resource("services")
	forbidden := apierrors.NewForbidden(resource, service.Name, fmt.Errorf("delete denied"))
	for _, tt := range []struct {
		name      string
		deleteErr error
		wantErr   error
	}{
		{"already deleted", apierrors.NewNotFound(resource, service.Name), nil},
		{"delete forbidden", forbidden, forbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := k8sClientFake.NewSimpleClientset(service.DeepCopy())
			deleteCalled := false
			client.PrependReactor("delete", "services", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deleteCalled = true
				opts := action.(k8stesting.DeleteAction).GetDeleteOptions()
				assert.Equal(t, &metav1.Preconditions{UID: &service.UID}, opts.Preconditions)
				return true, nil, tt.deleteErr
			})

			err := ReconcileMetricsService(t.Context(), service.Namespace, service.Name, nil, owner, common.RedisExporterPort, false, client)
			assert.True(t, deleteCalled)
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}
