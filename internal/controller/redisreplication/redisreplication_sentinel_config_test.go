package redisreplication

import (
	"fmt"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func setGenerateConfigInInitContainer(t *testing.T, enabled bool) {
	t.Helper()
	original := features.Enabled(features.GenerateConfigInInitContainer)
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", original)))
	})
	require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", enabled)))
}

// A Sentinel with everything that reaches its pod template: TLS, both
// passwords, hostnames and a restricted container with a read-only root.
func readOnlyRootSentinelForTest() *rrvb2.RedisReplication {
	rr := newSentinelReplicationInstanceForTest()
	rr.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "redis-tls-cert"}}
	rr.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("redis-secret"), Key: ptr.To("password")}
	sentinel := rr.Spec.Sentinel
	sentinel.Image = "quay.io/opstree/redis-sentinel:v7.0.15"
	sentinel.ImagePullPolicy = corev1.PullIfNotPresent
	sentinel.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("sentinel-secret"), Key: ptr.To("password")}
	sentinel.ResolveHostnames = "yes"
	sentinel.AnnounceHostnames = "yes"
	sentinel.Resources = &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
	sentinel.PodSecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(int64(1000))}
	sentinel.SecurityContext = &corev1.SecurityContext{
		RunAsUser:                ptr.To(int64(1000)),
		RunAsNonRoot:             ptr.To(true),
		ReadOnlyRootFilesystem:   ptr.To(true),
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	return rr
}

func readOnlyRootSentinelEnv() []corev1.EnvVar {
	secretEnv := func(name, secret string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "password",
		}}}
	}
	return []corev1.EnvVar{
		{Name: "QUORUM", Value: "2"},
		{Name: "RESOLVE_HOSTNAMES", Value: "yes"},
		{Name: "ANNOUNCE_HOSTNAMES", Value: "yes"},
		{Name: "SENTINEL_PORT", Value: "26379"},
		secretEnv("MASTER_PASSWORD", "redis-secret"),
		secretEnv("REDIS_PASSWORD", "sentinel-secret"),
		secretEnv("REDISCLI_AUTH", "sentinel-secret"),
		{Name: "TLS_MODE", Value: "true"},
		{Name: "REDIS_TLS_CA_KEY", Value: "/tls/ca.crt"},
		{Name: "REDIS_TLS_CA_CERT", Value: "/tls/ca.crt"},
		{Name: "REDIS_TLS_CERT", Value: "/tls/tls.crt"},
		{Name: "REDIS_TLS_CERT_KEY", Value: "/tls/tls.key"},
	}
}

// entrypointSentinelPodSpec is the pod the embedded Sentinel has always had:
// the image entrypoint renders sentinel.conf inside the container.
func entrypointSentinelPodSpec(rr *rrvb2.RedisReplication) corev1.PodSpec {
	return corev1.PodSpec{
		Containers: []corev1.Container{{
			Name:            "sentinel",
			Image:           "quay.io/opstree/redis-sentinel:v7.0.15",
			ImagePullPolicy: corev1.PullIfNotPresent,
			Ports:           []corev1.ContainerPort{{Name: "sentinel", ContainerPort: 26379, Protocol: corev1.ProtocolTCP}},
			Env:             readOnlyRootSentinelEnv(),
			Resources:       *rr.Spec.Sentinel.Resources,
			SecurityContext: rr.Spec.Sentinel.SecurityContext,
			ReadinessProbe:  k8sutils.GetProbeInfo(nil, true, true),
			LivenessProbe:   k8sutils.GetProbeInfo(nil, true, true),
			VolumeMounts: []corev1.VolumeMount{
				{Name: "tls-certs", MountPath: "/tls", ReadOnly: true},
				{Name: "external-config", MountPath: "/etc/redis/external.conf.d", ReadOnly: true},
			},
		}},
		SecurityContext: rr.Spec.Sentinel.PodSecurityContext,
		Volumes: []corev1.Volume{
			{Name: "tls-certs", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "redis-tls-cert"}}},
			{Name: "external-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "example-replication-s-tls"},
			}}},
		},
	}
}

// Any change to the rendered template rolls every Sentinel pod, so without the
// feature gate the pod must stay exactly as it was, read-only root or not.
func TestBuildSentinelPodTemplateIsUnchangedWithoutConfigInitContainer(t *testing.T) {
	setGenerateConfigInInitContainer(t, false)
	rr := readOnlyRootSentinelForTest()

	assert.Equal(t, entrypointSentinelPodSpec(rr), buildSentinelPodTemplate(rr, nil).Spec)
}

// With the feature gate the config comes from the init container, like a
// RedisSentinel's: sentinel.conf lives in a volume Sentinel can rewrite, and
// the image entrypoint, which appends to that file on every start, is bypassed.
func TestBuildSentinelPodTemplateWithConfigInitContainer(t *testing.T) {
	setGenerateConfigInInitContainer(t, true)
	rr := readOnlyRootSentinelForTest()

	configMount := corev1.VolumeMount{Name: "config", MountPath: "/etc/redis"}
	want := entrypointSentinelPodSpec(rr)
	want.Containers[0].Command = []string{"redis-sentinel"}
	want.Containers[0].Args = []string{"/etc/redis/sentinel.conf"}
	want.Containers[0].VolumeMounts = append(want.Containers[0].VolumeMounts, configMount)
	want.Volumes = append(want.Volumes, corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	want.InitContainers = []corev1.Container{{
		Name:            "init-config",
		Image:           envs.GetInitContainerImage(),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/operator", "agent"},
		Args:            []string{"bootstrap", "--sentinel"},
		Env:             readOnlyRootSentinelEnv(),
		Resources:       *rr.Spec.Sentinel.Resources,
		SecurityContext: rr.Spec.Sentinel.SecurityContext,
		VolumeMounts: []corev1.VolumeMount{
			configMount,
			{Name: "external-config", MountPath: "/etc/redis/external.conf.d", ReadOnly: true},
		},
	}}

	assert.Equal(t, want, buildSentinelPodTemplate(rr, nil).Spec)
}

func TestBuildSentinelPodTemplateWithConfigInitContainerWithoutTLS(t *testing.T) {
	setGenerateConfigInInitContainer(t, true)
	rr := newSentinelReplicationInstanceForTest()

	spec := buildSentinelPodTemplate(rr, nil).Spec

	configMount := corev1.VolumeMount{Name: "config", MountPath: "/etc/redis"}
	assert.Equal(t, []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}, spec.Volumes)
	require.Len(t, spec.Containers, 1)
	assert.Equal(t, []corev1.VolumeMount{configMount}, spec.Containers[0].VolumeMounts)
	require.Len(t, spec.InitContainers, 1)
	init := spec.InitContainers[0]
	assert.Equal(t, []corev1.VolumeMount{configMount}, init.VolumeMounts)
	assert.Equal(t, spec.Containers[0].Env, init.Env)
	assert.Nil(t, init.SecurityContext)
	assert.Empty(t, init.Resources)
}
