package redisreplication

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	controllercommon "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/testutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("Redis Replication Controller", func() {
	It("rotates both StatefulSets when Redis or embedded Sentinel credentials change", func() {
		createSecret := func(name string) *corev1.Secret {
			GinkgoHelper()
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: map[string][]byte{"password": []byte("first")}}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
			return secret
		}
		redisAuth, sentinelAuth := createSecret("master-auth"), createSecret("sentinel-auth")
		config := func(secret *corev1.Secret) common.KubernetesConfig {
			return common.KubernetesConfig{
				Image:                  testutil.DefaultRedisImage,
				ExistingPasswordSecret: &common.ExistingPasswordSecret{Name: &secret.Name, Key: ptr.To("password")},
			}
		}
		rr := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "sentinel-rotation", Namespace: ns},
			Spec: rrvb2.RedisReplicationSpec{
				Size: ptr.To(int32(3)), KubernetesConfig: config(redisAuth),
				Sentinel: &rrvb2.Sentinel{Size: 3, KubernetesConfig: config(sentinelAuth)},
			},
		}
		Expect(k8sClient.Create(ctx, rr)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, rr)).To(Succeed()) })
		assertVersions := func() {
			GinkgoHelper()
			for _, name := range []string{rr.Name, rr.SentinelStatefulSet()} {
				Eventually(func() (map[string]string, error) {
					var sts appsv1.StatefulSet
					if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &sts); err != nil {
						return nil, err
					}
					var versions map[string]string
					err := json.Unmarshal([]byte(sts.Spec.Template.Annotations[controllercommon.AnnotationKeySecretVersions]), &versions)
					return versions, err
				}, timeout, interval).Should(Equal(map[string]string{redisAuth.Name: redisAuth.ResourceVersion, sentinelAuth.Name: sentinelAuth.ResourceVersion}))
			}
		}
		assertVersions()
		for _, secret := range []*corev1.Secret{redisAuth, sentinelAuth} {
			secret.Data["password"] = []byte("second")
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			assertVersions()
		}
	})

	Context("When deploying Redis Replication from testdata", func() {
		var (
			redisReplication *rrvb2.RedisReplication
			testFile         string
		)

		BeforeEach(func() {
			testFile = filepath.Join("testdata", "full.yaml")
			redisReplication = &rrvb2.RedisReplication{}

			yamlFile, err := os.ReadFile(testFile)
			Expect(err).NotTo(HaveOccurred())

			err = yaml.Unmarshal(yamlFile, redisReplication)
			Expect(err).NotTo(HaveOccurred())

			redisReplication.Namespace = ns

			Expect(k8sClient.Create(context.Background(), redisReplication)).Should(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(context.Background(), redisReplication)).Should(Succeed())
		})

		It("should create all required resources", func() {
			By("verifying the StatefulSet is created")
			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisReplication.Name,
					Namespace: ns,
				}, sts)
			}, timeout, interval).Should(Succeed())

			By("verifying the headless Service is created")
			headlessSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisReplication.Name + "-headless",
					Namespace: ns,
				}, headlessSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying the additional Service is created")
			additionalSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisReplication.Name + "-additional",
					Namespace: ns,
				}, additionalSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying owner references")
			for _, obj := range []client.Object{sts, headlessSvc, additionalSvc} {
				ownerRefs := obj.GetOwnerReferences()
				Expect(ownerRefs).To(HaveLen(1))
				Expect(ownerRefs[0].Name).To(Equal(redisReplication.Name))
			}

			By("verifying StatefulSet specifications")
			Expect(sts.Spec.Template.Spec.SecurityContext).To(Equal(redisReplication.Spec.PodSecurityContext))
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(redisReplication.Spec.KubernetesConfig.Image))

			By("verifying PVC specifications")
			Expect(sts.Spec.VolumeClaimTemplates).To(HaveLen(1))
			Expect(sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage()).To(Equal(
				redisReplication.Spec.Storage.VolumeClaimTemplate.Spec.Resources.Requests.Storage()))

			By("verifying replication configuration")
			Expect(sts.Spec.Replicas).NotTo(BeNil())
			expectedReplicas := int32(3)
			Expect(*sts.Spec.Replicas).To(Equal(expectedReplicas))

			By("verifying Redis Exporter configuration")
			By("verifying Redis Exporter container")
			var exporterContainer *corev1.Container
			for i := range sts.Spec.Template.Spec.Containers {
				if sts.Spec.Template.Spec.Containers[i].Name == "redis-exporter" {
					exporterContainer = &sts.Spec.Template.Spec.Containers[i]
					break
				}
			}
			Expect(exporterContainer).NotTo(BeNil())
			Expect(exporterContainer.Image).To(Equal(redisReplication.Spec.RedisExporter.Image))
			Expect(exporterContainer.ImagePullPolicy).To(Equal(redisReplication.Spec.RedisExporter.ImagePullPolicy))

			By("verifying the metrics Service exposes only the exporter port")
			metricsSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: redisReplication.Name + "-metrics", Namespace: ns}, metricsSvc)
			}, timeout, interval).Should(Succeed())
			Expect(metricsSvc.Labels).To(HaveKeyWithValue("app.kubernetes.io/component", "metrics"))
			Expect(metricsSvc.Spec.Ports).To(HaveLen(1))
			Expect(metricsSvc.Spec.Ports[0].Port).To(Equal(int32(controllercommon.RedisExporterPort)))
			Expect(metricsSvc.GetOwnerReferences()).To(HaveLen(1))
			Expect(metricsSvc.GetOwnerReferences()[0].Name).To(Equal(redisReplication.Name))
		})
	})

	It("propagates embedded sentinel placement fields into the sentinel StatefulSet", func() {
		tolerations := []corev1.Toleration{{
			Key: "sentinel-dedicated", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule,
		}}
		topology := []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"role": "sentinel"}},
		}}
		affinity := &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						TopologyKey:   "kubernetes.io/hostname",
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "replication"}},
					},
				}},
			},
		}
		podSC := &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(1000)), FSGroup: ptr.To(int64(1000))}
		rr := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "repl-sentinel-placement", Namespace: ns},
			Spec: rrvb2.RedisReplicationSpec{
				Size:             ptr.To(int32(3)),
				KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
				Sentinel: &rrvb2.Sentinel{
					Size: 3,
					KubernetesConfig: common.KubernetesConfig{
						Image: "quay.io/opstree/redis-sentinel:latest",
					},
					NodeSelector:                  map[string]string{"kubernetes.io/os": "linux"},
					Tolerations:                   &tolerations,
					TopologySpreadConstraints:     topology,
					Affinity:                      affinity,
					PodSecurityContext:            podSC,
					TerminationGracePeriodSeconds: ptr.To(int64(42)),
				},
			},
		}
		Expect(k8sClient.Create(ctx, rr)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rr)) })

		sts := &appsv1.StatefulSet{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: rr.SentinelStatefulSet(), Namespace: ns}, sts)
		}, timeout, interval).Should(Succeed())
		Expect(sts.GetOwnerReferences()).To(HaveLen(1))
		Expect(sts.GetOwnerReferences()[0].Name).To(Equal(rr.Name))
		podSpec := sts.Spec.Template.Spec
		Expect(podSpec.NodeSelector).To(Equal(rr.Spec.Sentinel.NodeSelector))
		Expect(podSpec.Tolerations).To(Equal(tolerations))
		Expect(podSpec.TopologySpreadConstraints).To(Equal(topology))
		Expect(podSpec.Affinity).To(Equal(affinity))
		Expect(podSpec.SecurityContext).To(Equal(podSC))
		Expect(podSpec.TerminationGracePeriodSeconds).To(Equal(ptr.To(int64(42))))
	})

	It("reconciles embedded sentinel PodDisruptionBudget lifecycle and preserves foreign PDBs", func() {
		rr := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "repl-sentinel-pdb", Namespace: ns},
			Spec: rrvb2.RedisReplicationSpec{
				Size:             ptr.To(int32(3)),
				KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
				Sentinel: &rrvb2.Sentinel{
					Size:                3,
					KubernetesConfig:    common.KubernetesConfig{Image: "quay.io/opstree/redis-sentinel:latest"},
					PodDisruptionBudget: &common.RedisPodDisruptionBudget{Enabled: true},
				},
			},
		}
		Expect(k8sClient.Create(ctx, rr)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rr)) })

		pdbKey := types.NamespacedName{Name: rr.SentinelStatefulSet(), Namespace: ns}
		pdb := &policyv1.PodDisruptionBudget{}
		Eventually(func() error { return k8sClient.Get(ctx, pdbKey, pdb) }, timeout, interval).Should(Succeed())
		Expect(pdb.GetOwnerReferences()).To(HaveLen(1))
		Expect(pdb.GetOwnerReferences()[0].Name).To(Equal(rr.Name))
		Expect(pdb.Spec.MinAvailable).To(Equal(ptr.To(intstr.FromInt32(2))))
		Expect(pdb.Spec.MaxUnavailable).To(BeNil())
		Expect(pdb.Spec.Selector.MatchLabels).To(Equal(map[string]string{"app": rr.SentinelStatefulSet(), "role": "sentinel"}))

		patchPDB := func(cfg *common.RedisPodDisruptionBudget) {
			Eventually(func() error {
				cur := &rrvb2.RedisReplication{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(rr), cur); err != nil {
					return err
				}
				base := cur.DeepCopy()
				cur.Spec.Sentinel.PodDisruptionBudget = cfg
				return k8sClient.Patch(ctx, cur, client.MergeFrom(base))
			}, timeout, interval).Should(Succeed())
		}

		patchPDB(&common.RedisPodDisruptionBudget{Enabled: true, MaxUnavailable: ptr.To(int32(1))})
		Eventually(func() (*intstr.IntOrString, error) {
			got := &policyv1.PodDisruptionBudget{}
			if err := k8sClient.Get(ctx, pdbKey, got); err != nil {
				return nil, err
			}
			return got.Spec.MaxUnavailable, nil
		}, timeout, interval).Should(Equal(ptr.To(intstr.FromInt32(1))))
		Expect(k8sClient.Get(ctx, pdbKey, pdb)).To(Succeed())
		Expect(pdb.Spec.MinAvailable).To(BeNil())

		patchPDB(&common.RedisPodDisruptionBudget{Enabled: false, MaxUnavailable: ptr.To(int32(1))})
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, pdbKey, &policyv1.PodDisruptionBudget{}))
		}, timeout, interval).Should(BeTrue())

		foreign := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: rr.SentinelStatefulSet(), Namespace: ns},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MaxUnavailable: ptr.To(intstr.FromInt32(2)),
				Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": rr.SentinelStatefulSet(), "role": "sentinel"}},
			},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, foreign)) })

		patchPDB(&common.RedisPodDisruptionBudget{Enabled: true, MaxUnavailable: ptr.To(int32(1))})
		Consistently(func() *intstr.IntOrString {
			got := &policyv1.PodDisruptionBudget{}
			Expect(k8sClient.Get(ctx, pdbKey, got)).To(Succeed())
			Expect(got.GetOwnerReferences()).To(BeEmpty())
			return got.Spec.MaxUnavailable
		}, time.Second, interval).Should(Equal(ptr.To(intstr.FromInt32(2))))

		patchPDB(&common.RedisPodDisruptionBudget{Enabled: false})
		Consistently(func() *intstr.IntOrString {
			got := &policyv1.PodDisruptionBudget{}
			Expect(k8sClient.Get(ctx, pdbKey, got)).To(Succeed())
			Expect(got.GetOwnerReferences()).To(BeEmpty())
			return got.Spec.MaxUnavailable
		}, time.Second, interval).Should(Equal(ptr.To(intstr.FromInt32(2))))
	})

	It("respects storage.keepAfterDelete and wires ACL PVC mounts", func() {
		for _, tc := range []struct {
			name string
			keep bool
		}{
			{name: "repl-keep-pvc-true", keep: true},
			{name: "repl-keep-pvc-false", keep: false},
		} {
			pvcNames := []string{tc.name + "-" + tc.name + "-0", tc.name + "-" + tc.name + "-1", tc.name + "-" + tc.name + "-2"}
			for _, pName := range pvcNames {
				pvc := &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: pName, Namespace: ns},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
						},
					},
				}
				Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
				DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, pvc)) })
			}

			rr := &rrvb2.RedisReplication{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: ns},
				Spec: rrvb2.RedisReplicationSpec{
					Size:             ptr.To(int32(3)),
					KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
					ACL:              &common.ACLConfig{PersistentVolumeClaim: ptr.To("acl-pvc")},
					Storage: &common.Storage{
						KeepAfterDelete: tc.keep,
						VolumeClaimTemplate: corev1.PersistentVolumeClaim{
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, rr)).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: tc.name, Namespace: ns}, sts)
			}, timeout, interval).Should(Succeed())
			Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("PersistentVolumeClaim.ClaimName", "acl-pvc")))
			Expect(sts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis"}))
			Expect(sts.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "ACL_FILE_PATH", Value: "/data/redis/user.acl"}))

			Eventually(func() bool {
				cur := &rrvb2.RedisReplication{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(rr), cur); err != nil {
					return false
				}
				return controllerutil.ContainsFinalizer(cur, RedisReplicationFinalizer)
			}, timeout, interval).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, rr)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(rr), &rrvb2.RedisReplication{}))
			}, timeout, interval).Should(BeTrue())

			for _, pName := range pvcNames {
				gotPVC := &corev1.PersistentVolumeClaim{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: pName, Namespace: ns}, gotPVC)
				if tc.keep {
					Expect(err).NotTo(HaveOccurred())
					Expect(gotPVC.DeletionTimestamp.IsZero()).To(BeTrue())
				} else {
					Expect(apierrors.IsNotFound(err) || !gotPVC.DeletionTimestamp.IsZero()).To(BeTrue())
				}
			}
		}
	})

	Context("When deploying Redis Replication with the embedded Sentinel", func() {
		newSentinelReplication := func(name string, tls *common.TLSConfig) *rrvb2.RedisReplication {
			rr := &rrvb2.RedisReplication{
				ObjectMeta: testutil.CreateTestObject(name, ns, nil),
				Spec: rrvb2.RedisReplicationSpec{
					Size:             ptr.To(int32(3)),
					KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
					TLS:              tls,
					Sentinel:         &rrvb2.Sentinel{Size: 3},
				},
			}
			rr.Spec.Sentinel.Image = "quay.io/opstree/redis-sentinel:latest"
			return rr
		}
		getSentinelStatefulSet := func(rr *rrvb2.RedisReplication) *appsv1.StatefulSet {
			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{Name: rr.SentinelStatefulSet(), Namespace: ns}, sts)
			}, timeout, interval).Should(Succeed())
			return sts
		}

		It("should mount the TLS secret and the TLS sentinel config when TLS is enabled", func() {
			rr := newSentinelReplication("redis-replication-sentinel-tls", &common.TLSConfig{
				Secret: corev1.SecretVolumeSource{SecretName: "redis-tls-cert"},
			})
			Expect(k8sClient.Create(context.Background(), rr)).Should(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), rr)).Should(Succeed()) })

			By("verifying the owned TLS sentinel ConfigMap")
			cm := &corev1.ConfigMap{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{Name: rr.SentinelStatefulSet() + "-tls", Namespace: ns}, cm)
			}, timeout, interval).Should(Succeed())
			Expect(cm.Data).To(HaveKeyWithValue("redis-sentinel-additional.conf", "tls-replication yes\ntls-auth-clients yes\n"))
			Expect(cm.GetOwnerReferences()).To(HaveLen(1))
			Expect(cm.GetOwnerReferences()[0].Name).To(Equal(rr.Name))

			By("verifying the sentinel pod template")
			podSpec := getSentinelStatefulSet(rr).Spec.Template.Spec
			Expect(podSpec.Volumes).To(ContainElements(
				HaveField("Secret.SecretName", "redis-tls-cert"),
				HaveField("ConfigMap.Name", cm.Name),
			))
			Expect(podSpec.Containers[0].VolumeMounts).To(ContainElements(
				HaveField("MountPath", "/tls"),
				HaveField("MountPath", "/etc/redis/external.conf.d"),
			))
			Expect(podSpec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "TLS_MODE", Value: "true"}))
		})

		It("should not render TLS for the sentinel when TLS is disabled", func() {
			rr := newSentinelReplication("redis-replication-sentinel-plain", nil)
			Expect(k8sClient.Create(context.Background(), rr)).Should(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), rr)).Should(Succeed()) })

			// The ConfigMap would be reconciled before the StatefulSet.
			podSpec := getSentinelStatefulSet(rr).Spec.Template.Spec
			err := k8sClient.Get(context.Background(), types.NamespacedName{Name: rr.SentinelStatefulSet() + "-tls", Namespace: ns}, &corev1.ConfigMap{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "unexpected TLS sentinel ConfigMap: %v", err)
			Expect(podSpec.Volumes).To(BeEmpty())
			Expect(podSpec.Containers[0].VolumeMounts).To(BeEmpty())
		})

		It("should follow sentinel.tlsAuthClients in the TLS sentinel config and the pod template", func() {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "sentinel-auth-clients-tls", Namespace: ns}}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, secret)).To(Succeed()) })
			tlsConfig := &common.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: secret.Name}}

			By("rejecting a value Sentinel does not know")
			invalid := newSentinelReplication("redis-replication-sentinel-auth-clients-invalid", tlsConfig)
			invalid.Spec.Sentinel.TLSAuthClients = "sometimes"
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, invalid))).To(BeTrue())

			rr := newSentinelReplication("redis-replication-sentinel-auth-clients", tlsConfig)
			Expect(k8sClient.Create(ctx, rr)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, rr)).To(Succeed()) })
			key := client.ObjectKeyFromObject(rr)

			// The checksum on the pod template is what replaces the Sentinel
			// pods; without the field, or with the default, there is none.
			rendered := func() (string, error) {
				var cm corev1.ConfigMap
				if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: rr.SentinelStatefulSet() + "-tls"}, &cm); err != nil {
					return "", err
				}
				var sts appsv1.StatefulSet
				if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: rr.SentinelStatefulSet()}, &sts); err != nil {
					return "", err
				}
				checksum := sts.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum]
				return cm.Data["redis-sentinel-additional.conf"] + "checksum=" + checksum, nil
			}
			requireCertificate := "tls-replication yes\ntls-auth-clients yes\nchecksum="
			Eventually(rendered, timeout, interval).Should(Equal(requireCertificate))

			var seen []string
			for _, value := range []string{"optional", "no"} {
				Eventually(func() error {
					if err := k8sClient.Get(ctx, key, rr); err != nil {
						return err
					}
					rr.Spec.Sentinel.TLSAuthClients = value
					return k8sClient.Update(ctx, rr)
				}, timeout, interval).Should(Succeed())
				var got string
				Eventually(func() (string, error) {
					var err error
					got, err = rendered()
					return got, err
				}, timeout, interval).Should(MatchRegexp(`^tls-replication yes\ntls-auth-clients %s\nchecksum=[0-9a-f]{64}$`, value))
				Expect(seen).NotTo(ContainElement(got))
				seen = append(seen, got)
			}

			By("requiring a certificate again once the field is back to the default")
			Eventually(func() error {
				if err := k8sClient.Get(ctx, key, rr); err != nil {
					return err
				}
				rr.Spec.Sentinel.TLSAuthClients = "yes"
				return k8sClient.Update(ctx, rr)
			}, timeout, interval).Should(Succeed())
			Eventually(rendered, timeout, interval).Should(Equal(requireCertificate))
		})
	})

	Context("When testing skip-reconcile annotation behavior", func() {
		It("should trigger reconcile when skip-reconcile annotation changes from true to false", func() {
			testutil.RunSkipReconcileTest(k8sClient, testutil.SkipReconcileTestConfig{
				Object: &rrvb2.RedisReplication{
					ObjectMeta: testutil.CreateTestObject("redis-replication-skip-test", ns, nil),
					Spec: rrvb2.RedisReplicationSpec{
						Size: ptr.To(int32(3)),
						KubernetesConfig: common.KubernetesConfig{
							Image: testutil.DefaultRedisImage,
						},
					},
				},
				SkipAnnotationKey: controllercommon.RedisReplicationSkipReconcileAnnotation,
				StatefulSetName:   "redis-replication-skip-test",
				Namespace:         ns,
				Timeout:           timeout,
				Interval:          interval,
			})
		})
	})
})
