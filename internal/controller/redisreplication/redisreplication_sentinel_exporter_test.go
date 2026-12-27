package redisreplication

import (
	"context"
	"errors"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	commonreconciler "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/reconciler"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const sentinelExporterTestImage = "quay.io/opstree/redis-exporter:v1.44.0"

func sentinelExporterForTest() *commonapi.RedisExporter {
	return &commonapi.RedisExporter{Enabled: true, Image: sentinelExporterTestImage}
}

// sentinelReplicationWithTLSAndPasswords is the Sentinel shape with the most
// moving parts: TLS volumes and mounts, and both password secrets.
func sentinelReplicationWithTLSAndPasswords() *rrvb2.RedisReplication {
	rr := newSentinelReplicationInstanceForTest()
	rr.Spec.Sentinel.Image = "quay.io/opstree/redis-sentinel:v7.0.15"
	rr.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "redis-tls-cert"}}
	rr.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("redis-secret"), Key: ptr.To("password")}
	rr.Spec.Sentinel.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("sentinel-secret"), Key: ptr.To("sentinel-password")}
	return rr
}

// Without spec.sentinel.redisExporter the Sentinel pod template is the one the
// operator rendered before the field existed, so adding the field to the API
// does not roll the Sentinel pods of existing RedisReplications.
func TestSentinelPodTemplateWithoutExporterIsUnchanged(t *testing.T) {
	rr := newSentinelReplicationInstanceForTest()
	rr.Spec.Sentinel.Image = "quay.io/opstree/redis-sentinel:v7.0.15"

	want := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"app": "example-replication-s", "redis_setup_type": "sentinel", "role": "sentinel"},
			Annotations: map[string]string{
				"redis.opstreelabs.in":       "true",
				"redis.opstreelabs.instance": "example-replication",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "sentinel",
				Image: "quay.io/opstree/redis-sentinel:v7.0.15",
				Ports: []corev1.ContainerPort{{Name: "sentinel", ContainerPort: 26379, Protocol: corev1.ProtocolTCP}},
				Env: []corev1.EnvVar{
					{Name: "QUORUM", Value: "2"},
					{Name: "RESOLVE_HOSTNAMES", Value: "no"},
					{Name: "ANNOUNCE_HOSTNAMES", Value: "no"},
					{Name: "SENTINEL_PORT", Value: "26379"},
				},
				ReadinessProbe: k8sutils.GetProbeInfo(nil, true, false),
				LivenessProbe:  k8sutils.GetProbeInfo(nil, true, false),
			}},
		},
	}
	assert.Equal(t, want, newSentinelStatefulSet(rr, rr.SentinelHLService()).Spec.Template)

	rr.Spec.Sentinel.RedisExporter = &commonapi.RedisExporter{Enabled: false, Image: sentinelExporterTestImage}
	assert.Equal(t, want, newSentinelStatefulSet(rr, rr.SentinelHLService()).Spec.Template, "a disabled exporter must render nothing")
}

// Enabling the exporter only appends its container: the Sentinel container,
// the volumes and the pod metadata stay as they are without it.
func TestSentinelExporterOnlyAppendsAContainer(t *testing.T) {
	rr := sentinelReplicationWithTLSAndPasswords()
	without := newSentinelStatefulSet(rr, rr.SentinelHLService()).Spec.Template
	require.Len(t, without.Spec.Containers, 1)

	rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
	with := newSentinelStatefulSet(rr, rr.SentinelHLService()).Spec.Template

	require.Len(t, with.Spec.Containers, 2)
	assert.Equal(t, "sentinel", with.Spec.Containers[0].Name, "the Sentinel container stays the default container")
	assert.Equal(t, "redis-exporter", with.Spec.Containers[1].Name)
	with.Spec.Containers = with.Spec.Containers[:1]
	assert.Equal(t, without, with)
}

func TestBuildSentinelExporterContainer(t *testing.T) {
	rr := newSentinelReplicationInstanceForTest()
	exporter := sentinelExporterForTest()
	exporter.Port = ptr.To(9121)

	container := buildSentinelExporterContainer(rr, exporter)

	assert.Equal(t, "redis-exporter", container.Name)
	assert.Equal(t, sentinelExporterTestImage, container.Image)
	assert.Equal(t, []corev1.ContainerPort{{Name: "redis-exporter", ContainerPort: 9121, Protocol: corev1.ProtocolTCP}}, container.Ports)
	// The exporter scrapes the Sentinel port of its own pod, not Redis on 6379.
	assert.Equal(t, []corev1.EnvVar{
		{Name: "REDIS_ADDR", Value: "redis://localhost:26379"},
		{Name: "REDIS_EXPORTER_WEB_LISTEN_ADDRESS", Value: ":9121"},
	}, container.Env)
	assert.Empty(t, container.VolumeMounts)
	// The pod must become ready without the exporter reaching Sentinel.
	assert.Nil(t, container.ReadinessProbe)
	assert.Nil(t, container.LivenessProbe)
	assert.Nil(t, container.StartupProbe)
}

// With spec.TLS the Sentinel requires a client certificate, so the exporter
// presents the one from the TLS secret.
func TestBuildSentinelExporterContainerTLS(t *testing.T) {
	t.Run("custom secret keys", func(t *testing.T) {
		rr := newSentinelReplicationInstanceForTest()
		rr.Spec.TLS = &commonapi.TLSConfig{
			CaCertFile: "root.pem", CertKeyFile: "client.pem", KeyFile: "client-key.pem",
			Secret: corev1.SecretVolumeSource{SecretName: "custom-tls"},
		}

		container := buildSentinelExporterContainer(rr, sentinelExporterForTest())

		assert.Equal(t, []corev1.EnvVar{
			{Name: "REDIS_ADDR", Value: "rediss://localhost:26379"},
			{Name: "REDIS_EXPORTER_SKIP_TLS_VERIFICATION", Value: "true"},
			{Name: "REDIS_EXPORTER_TLS_CA_CERT_FILE", Value: "/tls/root.pem"},
			{Name: "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE", Value: "/tls/client.pem"},
			{Name: "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE", Value: "/tls/client-key.pem"},
		}, container.Env)
		assert.Equal(t, []corev1.VolumeMount{{Name: "tls-certs", MountPath: "/tls", ReadOnly: true}}, container.VolumeMounts)
		// The mount refers to the volume the Sentinel container already uses.
		volumes := buildSentinelPodTemplate(rr, nil).Spec.Volumes
		require.NotEmpty(t, volumes)
		assert.Equal(t, container.VolumeMounts[0].Name, volumes[0].Name)
	})

	t.Run("default secret keys", func(t *testing.T) {
		rr := newSentinelReplicationInstanceForTest()
		rr.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "redis-tls-cert"}}

		container := buildSentinelExporterContainer(rr, sentinelExporterForTest())

		v, _ := envValue(container.Env, "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE")
		assert.Equal(t, "/tls/tls.crt", v)
		v, _ = envValue(container.Env, "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE")
		assert.Equal(t, "/tls/tls.key", v)
	})
}

func TestBuildSentinelExporterContainerPassword(t *testing.T) {
	t.Run("authenticates with the Sentinel password, not the Redis password", func(t *testing.T) {
		rr := sentinelReplicationWithTLSAndPasswords()

		container := buildSentinelExporterContainer(rr, sentinelExporterForTest())

		assertSecretEnv(t, container.Env, "REDIS_PASSWORD", "sentinel-secret", "sentinel-password")
	})

	t.Run("sends no password when only Redis has one", func(t *testing.T) {
		rr := sentinelReplicationWithTLSAndPasswords()
		rr.Spec.Sentinel.ExistingPasswordSecret = nil

		container := buildSentinelExporterContainer(rr, sentinelExporterForTest())

		for _, env := range container.Env {
			assert.NotEqual(t, "REDIS_PASSWORD", env.Name)
		}
	})
}

func TestBuildSentinelExporterContainerAppliesExporterSettings(t *testing.T) {
	rr := newSentinelReplicationInstanceForTest()
	resources := &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
	}
	securityContext := &corev1.SecurityContext{ReadOnlyRootFilesystem: ptr.To(true)}
	exporter := &commonapi.RedisExporter{
		Enabled:         true,
		Image:           sentinelExporterTestImage,
		ImagePullPolicy: corev1.PullAlways,
		Port:            ptr.To(9200),
		Resources:       resources,
		SecurityContext: securityContext,
		EnvVars:         &[]corev1.EnvVar{{Name: "REDIS_EXPORTER_LOG_FORMAT", Value: "json"}},
	}

	container := buildSentinelExporterContainer(rr, exporter)

	assert.Equal(t, corev1.PullAlways, container.ImagePullPolicy)
	assert.Equal(t, *resources, container.Resources)
	assert.Same(t, securityContext, container.SecurityContext)
	assert.Equal(t, int32(9200), container.Ports[0].ContainerPort)
	v, ok := envValue(container.Env, "REDIS_EXPORTER_WEB_LISTEN_ADDRESS")
	require.True(t, ok, "the exporter must listen on the port the Service targets")
	assert.Equal(t, ":9200", v)
	v, _ = envValue(container.Env, "REDIS_EXPORTER_LOG_FORMAT")
	assert.Equal(t, "json", v)
}

func TestNewSentinelMetricsService(t *testing.T) {
	rr := newSentinelReplicationInstanceForTest()
	rr.Labels = map[string]string{"team": "cache"}
	rr.Spec.RedisExporter = sentinelExporterForTest()
	rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()

	svc := newSentinelMetricsService(rr, rr.Spec.Sentinel.RedisExporter)

	assert.Equal(t, "example-replication-s-metrics", svc.Name)
	assert.NotEqual(t, rr.Name+"-metrics", svc.Name, "must not clash with the metrics Service of the Redis pods")
	assert.Equal(t, rr.Namespace, svc.Namespace)
	assert.Equal(t, map[string]string{
		"app":                         "example-replication-s",
		"redis_setup_type":            "sentinel",
		"role":                        "sentinel",
		"app.kubernetes.io/component": "metrics",
	}, svc.Labels)
	assert.Equal(t, map[string]string{"prometheus.io/scrape": "true", "prometheus.io/port": "9121"}, svc.Annotations)
	assert.Equal(t, corev1.ServiceTypeClusterIP, svc.Spec.Type)
	assert.Equal(t, []corev1.ServicePort{
		{Name: "redis-exporter", Port: 9121, TargetPort: intstr.FromInt(9121), Protocol: corev1.ProtocolTCP},
	}, svc.Spec.Ports)

	selector := labels.SelectorFromSet(svc.Spec.Selector)
	sentinelPods := newSentinelStatefulSet(rr, rr.SentinelHLService()).Spec.Template.Labels
	assert.True(t, selector.Matches(labels.Set(sentinelPods)), "must select the Sentinel pods")
	redisPods := common.GetRedisLabels(rr.RedisStatefulSet(), common.SetupTypeReplication, "replication", rr.GetLabels())
	assert.False(t, selector.Matches(labels.Set(redisPods)), "must not select the Redis pods")

	t.Run("follows a custom port", func(t *testing.T) {
		exporter := sentinelExporterForTest()
		exporter.Port = ptr.To(9200)

		svc := newSentinelMetricsService(rr, exporter)

		assert.Equal(t, "9200", svc.Annotations["prometheus.io/port"])
		assert.Equal(t, int32(9200), svc.Spec.Ports[0].Port)
		assert.Equal(t, intstr.FromInt(9200), svc.Spec.Ports[0].TargetPort)
		assert.Equal(t, int32(9200), buildSentinelExporterContainer(rr, exporter).Ports[0].ContainerPort)
	})
}

func TestReconcileSentinelMetricsService(t *testing.T) {
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))

	enabled := func(rr *rrvb2.RedisReplication) {
		rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
	}
	tests := []struct {
		name       string
		configure  func(*rrvb2.RedisReplication)
		wantExists bool
		wantPort   int32
	}{
		{name: "enabled keeps the Service", configure: enabled, wantExists: true, wantPort: 9121},
		{name: "a new port updates the Service", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.RedisExporter.Port = ptr.To(9200)
		}, wantExists: true, wantPort: 9200},
		{name: "unset removes the Service", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.RedisExporter = nil
		}},
		{name: "disabled removes the Service", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.RedisExporter.Enabled = false
		}},
		{name: "turning Sentinel off removes the Service", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.Size = 0
		}},
		{name: "removing Sentinel removes the Service", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel = nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := newSentinelReplicationInstanceForTest()
			rr.UID = "rr-uid"
			cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rr.DeepCopy()).Build()
			r := &Reconciler{Client: cli}
			key := types.NamespacedName{Namespace: rr.Namespace, Name: "example-replication-s-metrics"}

			// Start every case from a Service the operator already created.
			enabled(rr)
			require.NoError(t, r.reconcileSentinelMetricsService(context.Background(), rr))
			require.NoError(t, cli.Get(context.Background(), key, &corev1.Service{}))

			tt.configure(rr)
			require.NoError(t, r.reconcileSentinelMetricsService(context.Background(), rr))

			got := &corev1.Service{}
			err := cli.Get(context.Background(), key, got)
			if !tt.wantExists {
				assert.True(t, apierrors.IsNotFound(err), "expected no metrics Service, got %v", err)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.Spec.Ports, 1)
			assert.Equal(t, tt.wantPort, got.Spec.Ports[0].Port)
			require.NotNil(t, metav1.GetControllerOf(got))
			assert.Equal(t, rr.UID, metav1.GetControllerOf(got).UID)
		})
	}
}

// A Service of the same name that the RedisReplication does not control is not
// the operator's: it is neither adopted and rewritten when the exporter is
// enabled nor deleted when it is not.
func TestReconcileSentinelMetricsServiceLeavesForeignServiceAlone(t *testing.T) {
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))
	otherController := metav1.OwnerReference{
		APIVersion: "apps/v1", Kind: "Deployment", Name: "other", UID: "other-uid", Controller: ptr.To(true),
	}
	tests := []struct {
		name      string
		owners    []metav1.OwnerReference
		configure func(*rrvb2.RedisReplication)
		wantErr   error
	}{
		{name: "exporter enabled, Service without a controller", configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
		}, wantErr: commonreconciler.ErrNotControlledByOwner},
		{name: "exporter enabled, Service of another controller", owners: []metav1.OwnerReference{otherController}, configure: func(rr *rrvb2.RedisReplication) {
			rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
		}, wantErr: commonreconciler.ErrNotControlledByOwner},
		{name: "exporter not set", configure: func(*rrvb2.RedisReplication) {}},
		{name: "Sentinel removed", configure: func(rr *rrvb2.RedisReplication) { rr.Spec.Sentinel = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := newSentinelReplicationInstanceForTest()
			rr.UID = "rr-uid"
			tt.configure(rr)
			foreign := foreignSentinelMetricsService(rr)
			foreign.OwnerReferences = tt.owners
			cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rr.DeepCopy(), foreign.DeepCopy()).Build()
			r := &Reconciler{Client: cli}

			err := r.reconcileSentinelMetricsService(t.Context(), rr)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assertForeignSentinelMetricsServiceUntouched(t, cli, foreign)
		})
	}
}

func foreignSentinelMetricsService(rr *rrvb2.RedisReplication) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example-replication-s-metrics",
			Namespace: rr.Namespace,
			Labels:    map[string]string{"owner": "someone-else"},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "something-else"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8080}},
		},
	}
}

func assertForeignSentinelMetricsServiceUntouched(t *testing.T, cli client.Client, want *corev1.Service) {
	t.Helper()
	got := &corev1.Service{}
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(want), got))
	assert.Equal(t, want.Labels, got.Labels)
	assert.Empty(t, got.Annotations)
	assert.Equal(t, want.OwnerReferences, got.OwnerReferences)
	assert.Equal(t, want.Spec, got.Spec)
}

// Turning the exporter on adds the container and the Service; turning it off
// again, or removing Sentinel, leaves no Service behind.
func TestReconcileSentinelResourcesTogglesExporter(t *testing.T) {
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))
	rr := newSentinelReplicationInstanceForTest()
	rr.UID = "rr-uid"
	rr.Spec.RedisExporter = sentinelExporterForTest()
	cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rr.DeepCopy()).WithInterceptorFuncs(testutil.StatefulSetUpdateInterceptor()).Build()
	r := &Reconciler{Client: cli, K8sClient: fake.NewSimpleClientset()}
	stsKey := types.NamespacedName{Namespace: rr.Namespace, Name: rr.SentinelStatefulSet()}
	svcKey := types.NamespacedName{Namespace: rr.Namespace, Name: "example-replication-s-metrics"}
	containerNames := func() []string {
		var sts appsv1.StatefulSet
		require.NoError(t, cli.Get(t.Context(), stsKey, &sts))
		var names []string
		for _, c := range sts.Spec.Template.Spec.Containers {
			names = append(names, c.Name)
		}
		return names
	}

	// The exporter of the Redis pods does not reach the Sentinel pods.
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assert.Equal(t, []string{"sentinel"}, containerNames())
	assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), svcKey, &corev1.Service{})))

	rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assert.Equal(t, []string{"sentinel", "redis-exporter"}, containerNames())
	require.NoError(t, cli.Get(t.Context(), svcKey, &corev1.Service{}))

	rr.Spec.Sentinel.RedisExporter.Enabled = false
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assert.Equal(t, []string{"sentinel"}, containerNames())
	assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), svcKey, &corev1.Service{})))

	rr.Spec.Sentinel.RedisExporter.Enabled = true
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	require.NoError(t, cli.Get(t.Context(), svcKey, &corev1.Service{}))

	// Removing spec.sentinel takes the other path through
	// reconcileSentinelResources, which must clean the Service up as well.
	rr.Spec.Sentinel = nil
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), svcKey, &corev1.Service{})))
}

// The metrics Service only serves scrapes: when it cannot be reconciled, the
// Sentinel StatefulSet, headless Service and PodDisruptionBudget are still
// reconciled and the reconcile does not fail, so the operator goes on to
// configure Sentinel and replication. The Service is created on a later
// reconcile, once whatever was in its way is gone.
func TestReconcileSentinelResourcesWithoutRoomForTheMetricsService(t *testing.T) {
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))
	rr := sentinelReplicationWithExporterAndPDB()
	svcKey := types.NamespacedName{Namespace: rr.Namespace, Name: "example-replication-s-metrics"}
	quotaExceeded := true
	funcs := testutil.StatefulSetUpdateInterceptor()
	funcs.Create = func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*corev1.Service); ok && quotaExceeded && obj.GetName() == svcKey.Name {
			return apierrors.NewForbidden(corev1.Resource("services"), obj.GetName(), errors.New("exceeded quota"))
		}
		return cl.Create(ctx, obj, opts...)
	}
	cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rr.DeepCopy()).WithInterceptorFuncs(funcs).Build()
	r := &Reconciler{Client: cli, K8sClient: fake.NewSimpleClientset()}

	require.Error(t, r.reconcileSentinelMetricsService(t.Context(), rr))
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assertSentinelWorkloadReconciled(t, cli, rr)
	assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), svcKey, &corev1.Service{})))

	quotaExceeded = false
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assertSentinelMetricsServiceOwned(t, cli, rr)
}

// A foreign Service of the metrics Service's name does not stop the Sentinel
// workload from being reconciled either, and it is left alone whether the
// exporter is enabled or not.
func TestReconcileSentinelResourcesWithForeignMetricsService(t *testing.T) {
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))
	rr := sentinelReplicationWithExporterAndPDB()
	foreign := foreignSentinelMetricsService(rr)
	cli := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(rr.DeepCopy(), foreign.DeepCopy()).
		WithInterceptorFuncs(testutil.StatefulSetUpdateInterceptor()).Build()
	r := &Reconciler{Client: cli, K8sClient: fake.NewSimpleClientset()}

	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assertSentinelWorkloadReconciled(t, cli, rr)
	assertForeignSentinelMetricsServiceUntouched(t, cli, foreign)

	rr.Spec.Sentinel.RedisExporter.Enabled = false
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assertForeignSentinelMetricsServiceUntouched(t, cli, foreign)

	// Once the name is free the operator creates its own Service.
	rr.Spec.Sentinel.RedisExporter.Enabled = true
	require.NoError(t, cli.Delete(t.Context(), foreign.DeepCopy()))
	require.NoError(t, r.reconcileSentinelResources(t.Context(), rr))
	assertSentinelMetricsServiceOwned(t, cli, rr)
}

func sentinelReplicationWithExporterAndPDB() *rrvb2.RedisReplication {
	rr := newSentinelReplicationInstanceForTest()
	rr.UID = "rr-uid"
	rr.Spec.Sentinel.RedisExporter = sentinelExporterForTest()
	rr.Spec.Sentinel.PodDisruptionBudget = &commonapi.RedisPodDisruptionBudget{Enabled: true}
	return rr
}

// assertSentinelWorkloadReconciled checks the Sentinel objects that
// reconcileSentinelResources creates before and regardless of the metrics
// Service.
func assertSentinelWorkloadReconciled(t *testing.T, cli client.Client, rr *rrvb2.RedisReplication) {
	t.Helper()
	var sts appsv1.StatefulSet
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: rr.Namespace, Name: rr.SentinelStatefulSet()}, &sts))
	require.Len(t, sts.Spec.Template.Spec.Containers, 2)
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: rr.Namespace, Name: rr.SentinelHLService()}, &corev1.Service{}))
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: rr.Namespace, Name: rr.SentinelStatefulSet()}, &policyv1.PodDisruptionBudget{}))
}

func assertSentinelMetricsServiceOwned(t *testing.T, cli client.Client, rr *rrvb2.RedisReplication) {
	t.Helper()
	got := &corev1.Service{}
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: rr.Namespace, Name: "example-replication-s-metrics"}, got))
	require.NotNil(t, metav1.GetControllerOf(got))
	assert.Equal(t, rr.UID, metav1.GetControllerOf(got).UID)
}
