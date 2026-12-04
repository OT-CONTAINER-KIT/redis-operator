package common

import (
	"context"
	"encoding/json"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/utils/ptr"
)

// SecretReferences maps each referenced Secret name to whether the pod requires it.
type SecretReferences map[string]bool

// ReferencedSecrets collects the Secret volumes and passwords consumed by a workload.
func ReferencedSecrets(tls *commonapi.TLSConfig, acl *commonapi.ACLConfig, passwords ...*commonapi.ExistingPasswordSecret) SecretReferences {
	refs := SecretReferences{}
	addVolume := func(source *corev1.SecretVolumeSource) {
		if source != nil && source.SecretName != "" {
			refs[source.SecretName] = refs[source.SecretName] || !ptr.Deref(source.Optional, false)
		}
	}
	if tls != nil {
		addVolume(&tls.Secret)
	}
	if acl != nil {
		addVolume(acl.Secret)
	}
	for _, password := range passwords {
		if password != nil && ptr.Deref(password.Name, "") != "" {
			refs[*password.Name] = true
		}
	}
	return refs
}

// StampVersions records Kubernetes resource versions without exposing a digest of Secret data.
func (refs SecretReferences) StampVersions(ctx context.Context, secrets typedcorev1.SecretInterface, annotations map[string]string) error {
	versions := make(map[string]string, len(refs))
	for name, required := range refs {
		secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if !required && apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		versions[name] = secret.ResourceVersion
	}
	if len(versions) > 0 {
		value, err := json.Marshal(versions)
		if err != nil {
			return err
		}
		annotations[AnnotationKeySecretVersions] = string(value)
	}
	return nil
}

// AdditionalConfigMap returns the external ConfigMap referenced by a Redis configuration.
func AdditionalConfigMap(config *commonapi.RedisConfig) *string {
	if config == nil {
		return nil
	}
	return config.AdditionalRedisConfig
}
