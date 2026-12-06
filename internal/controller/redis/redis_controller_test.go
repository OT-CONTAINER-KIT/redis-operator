package redis

import (
	"context"
	"os"
	"path/filepath"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	controllercommon "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/testutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("Redis Controller", func() {
	Context("When deploying Redis from testdata", func() {
		var (
			redis    *rvb2.Redis
			testFile string
		)

		BeforeEach(func() {
			testFile = filepath.Join("testdata", "full.yaml")
			redis = &rvb2.Redis{}

			yamlFile, err := os.ReadFile(testFile)
			Expect(err).NotTo(HaveOccurred())

			err = yaml.Unmarshal(yamlFile, redis)
			Expect(err).NotTo(HaveOccurred())

			redis.Namespace = ns

			Expect(k8sClient.Create(context.Background(), redis)).Should(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(context.Background(), redis)).Should(Succeed())
		})

		It("should create all required resources", func() {
			By("verifying the StatefulSet is created")
			sts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redis.Name,
					Namespace: ns,
				}, sts)
			}, timeout, interval).Should(Succeed())

			By("verifying the headless Service is created")
			headlessSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redis.Name + "-headless",
					Namespace: ns,
				}, headlessSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying the additional Service is created")
			additionalSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redis.Name + "-additional",
					Namespace: ns,
				}, additionalSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying owner references")
			for _, obj := range []client.Object{sts, headlessSvc, additionalSvc} {
				ownerRefs := obj.GetOwnerReferences()
				Expect(ownerRefs).To(HaveLen(1))
				Expect(ownerRefs[0].Name).To(Equal(redis.Name))
			}

			By("verifying StatefulSet specifications")
			Expect(sts.Spec.Template.Spec.SecurityContext).To(Equal(redis.Spec.PodSecurityContext))
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(redis.Spec.KubernetesConfig.Image))

			By("verifying PVC specifications")
			Expect(sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage()).To(Equal(
				redis.Spec.Storage.VolumeClaimTemplate.Spec.Resources.Requests.Storage()))

			By("verifying Redis Exporter configuration")
			var exporterContainer *corev1.Container
			for _, container := range sts.Spec.Template.Spec.Containers {
				if container.Name == "redis-exporter" {
					exporterContainer = &container //nolint:copyloopvar
					break
				}
			}
			Expect(exporterContainer).NotTo(BeNil(), "Redis Exporter container should exist")
			Expect(exporterContainer.Image).To(Equal(redis.Spec.RedisExporter.Image))
			Expect(exporterContainer.ImagePullPolicy).To(Equal(redis.Spec.RedisExporter.ImagePullPolicy))
			Expect(exporterContainer.Resources).To(Equal(*redis.Spec.RedisExporter.Resources))

			By("verifying the metrics Service exposes only the exporter port")
			metricsSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: redis.Name + "-metrics", Namespace: ns}, metricsSvc)
			}, timeout, interval).Should(Succeed())
			Expect(metricsSvc.Labels).To(HaveKeyWithValue("app.kubernetes.io/component", "metrics"))
			Expect(metricsSvc.Spec.Ports).To(HaveLen(1))
			Expect(metricsSvc.Spec.Ports[0].Port).To(Equal(int32(controllercommon.RedisExporterPort)))
			Expect(metricsSvc.GetOwnerReferences()).To(HaveLen(1))
			Expect(metricsSvc.GetOwnerReferences()[0].Name).To(Equal(redis.Name))
		})
	})

	It("reloads the StatefulSet only when its referenced ConfigMap changes", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "cfg-reload", Namespace: ns},
			Data:       map[string]string{"redis-additional.conf": "tcp-keepalive 400"},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, cm)) })

		unrelated := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated-cfg", Namespace: ns},
			Data:       map[string]string{"foo": "bar"},
		}
		Expect(k8sClient.Create(ctx, unrelated)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, unrelated)) })

		r := &rvb2.Redis{
			ObjectMeta: metav1.ObjectMeta{Name: "redis-cfg-reload", Namespace: ns},
			Spec: rvb2.RedisSpec{
				KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
				RedisConfig:      &common.RedisConfig{AdditionalRedisConfig: &cm.Name},
			},
		}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, r)) })

		getSTS := func() (*appsv1.StatefulSet, error) {
			var sts appsv1.StatefulSet
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(r), &sts)
			return &sts, err
		}
		Eventually(getSTS, timeout, interval).Should(HaveField("Spec.Template.Annotations", HaveKey(controllercommon.AnnotationKeyExternalConfigChecksum)))
		before, err := getSTS()
		Expect(err).NotTo(HaveOccurred())
		beforeChecksum := before.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum]
		Expect(beforeChecksum).NotTo(BeEmpty())

		cmBase := cm.DeepCopy()
		cm.Data["redis-additional.conf"] = "tcp-keepalive 500\nmaxmemory 256mb\n"
		Expect(k8sClient.Patch(ctx, cm, client.MergeFrom(cmBase))).To(Succeed())
		Eventually(func() (string, error) {
			sts, err := getSTS()
			if err != nil {
				return "", err
			}
			return sts.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum], nil
		}, timeout, interval).ShouldNot(Equal(beforeChecksum))

		after, err := getSTS()
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Generation).To(BeNumerically(">", before.Generation))
		afterChecksum := after.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum]

		unrelatedBase := unrelated.DeepCopy()
		unrelated.Data["foo"] = "baz"
		Expect(k8sClient.Patch(ctx, unrelated, client.MergeFrom(unrelatedBase))).To(Succeed())
		Consistently(func() (int64, error) {
			sts, err := getSTS()
			if err != nil {
				return 0, err
			}
			Expect(sts.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum]).To(Equal(afterChecksum))
			return sts.Generation, nil
		}, time.Second, interval).Should(Equal(after.Generation))
	})

	It("blocks PVC shrink while still allowing subsequent expansion", func() {
		const (
			name   = "redis-pvc-shrink"
			scName = "expandable-sc"
		)
		sc := &storagev1.StorageClass{
			ObjectMeta:           metav1.ObjectMeta{Name: scName},
			Provisioner:          "kubernetes.io/no-provisioner",
			AllowVolumeExpansion: ptr.To(true),
		}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, sc)) })

		r := &rvb2.Redis{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rvb2.RedisSpec{
				KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
				Storage: &common.Storage{
					VolumeClaimTemplate: corev1.PersistentVolumeClaim{
						Spec: corev1.PersistentVolumeClaimSpec{
							StorageClassName: ptr.To(scName),
							AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, r)) })

		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, &appsv1.StatefulSet{})
		}, timeout, interval).Should(Succeed())

		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-" + name + "-0",
				Namespace: ns,
				Labels:    map[string]string{"app": name, "app.kubernetes.io/component": "middleware"},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				StorageClassName: ptr.To(scName),
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, pvc)) })
		pvc.Status = corev1.PersistentVolumeClaimStatus{
			Phase:    corev1.ClaimBound,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
		}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())

		patchStorage := func(size string) {
			Eventually(func() error {
				cur := &rvb2.Redis{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(r), cur); err != nil {
					return err
				}
				base := cur.DeepCopy()
				cur.Spec.Storage.VolumeClaimTemplate.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(size)
				return k8sClient.Patch(ctx, cur, client.MergeFrom(base))
			}, timeout, interval).Should(Succeed())
		}

		patchStorage("512Mi")
		Consistently(func() resource.Quantity {
			got := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), got)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(r), sts)).To(Succeed())
			Expect(sts.Annotations["storageCapacity"]).NotTo(Equal("536870912"))
			return *got.Spec.Resources.Requests.Storage()
		}, time.Second, interval).Should(Equal(resource.MustParse("1Gi")))

		patchStorage("2Gi")
		Eventually(func() (resource.Quantity, error) {
			got := &corev1.PersistentVolumeClaim{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), got); err != nil {
				return resource.Quantity{}, err
			}
			return *got.Spec.Resources.Requests.Storage(), nil
		}, timeout, interval).Should(Equal(resource.MustParse("2Gi")))
		Eventually(func() (string, error) {
			sts := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(r), sts); err != nil {
				return "", err
			}
			return sts.Annotations["storageCapacity"], nil
		}, timeout, interval).Should(Equal("2147483648"))

		patchStorage("1Gi")
		Consistently(func() resource.Quantity {
			got := &corev1.PersistentVolumeClaim{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), got)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(r), sts)).To(Succeed())
			Expect(sts.Annotations["storageCapacity"]).To(Equal("2147483648"))
			return *got.Spec.Resources.Requests.Storage()
		}, time.Second, interval).Should(Equal(resource.MustParse("2Gi")))
	})

	It("respects storage.keepAfterDelete when deleting Redis", func() {
		for _, tc := range []struct {
			name string
			keep bool
		}{
			{name: "redis-keep-pvc-true", keep: true},
			{name: "redis-keep-pvc-false", keep: false},
		} {
			r := &rvb2.Redis{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: ns},
				Spec: rvb2.RedisSpec{
					KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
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
			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name + "-" + tc.name + "-0", Namespace: ns},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					},
				},
			}
			Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
			DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, pvc)) })
			Expect(k8sClient.Create(ctx, r)).To(Succeed())

			Eventually(func() bool {
				cur := &rvb2.Redis{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(r), cur); err != nil {
					return false
				}
				return controllerutil.ContainsFinalizer(cur, RedisFinalizer)
			}, timeout, interval).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, r)).To(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(r), &rvb2.Redis{}))
			}, timeout, interval).Should(BeTrue())

			gotPVC := &corev1.PersistentVolumeClaim{}
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), gotPVC)
			if tc.keep {
				Expect(err).NotTo(HaveOccurred())
				Expect(gotPVC.DeletionTimestamp.IsZero()).To(BeTrue())
			} else {
				Expect(errors.IsNotFound(err) || !gotPVC.DeletionTimestamp.IsZero()).To(BeTrue())
			}
		}
	})

	It("keeps the pod template when its ConfigMap is deleted and updates it after recovery", func() {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "reload-config", Namespace: ns}, Data: map[string]string{"redis-additional.conf": "tcp-keepalive 300"}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		r := &rvb2.Redis{ObjectMeta: metav1.ObjectMeta{Name: "reload", Namespace: ns}}
		r.Spec.KubernetesConfig.Image = testutil.DefaultRedisImage
		r.Spec.RedisConfig = &common.RedisConfig{AdditionalRedisConfig: &cm.Name}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, r)).To(Succeed()) })
		get := func() (*appsv1.StatefulSet, error) {
			var sts appsv1.StatefulSet
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(r), &sts)
			return &sts, err
		}
		Eventually(get, timeout, interval).Should(HaveField("Spec.Template.Annotations", HaveKey(controllercommon.AnnotationKeyExternalConfigChecksum)))
		before, err := get()
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
		Consistently(get, time.Second, interval).Should(HaveField("Generation", Equal(before.Generation)))
		recreated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cm.Name, Namespace: ns}, Data: map[string]string{"redis-additional.conf": "tcp-keepalive 500"}}
		Expect(k8sClient.Create(ctx, recreated)).To(Succeed())
		previous := before.Spec.Template.Annotations[controllercommon.AnnotationKeyExternalConfigChecksum]
		Eventually(get, timeout, interval).Should(HaveField("Spec.Template.Annotations",
			HaveKeyWithValue(controllercommon.AnnotationKeyExternalConfigChecksum, Not(Equal(previous)))))
	})

	It("removes old source references from the cache on change and deletion", func() {
		r := &rvb2.Redis{ObjectMeta: metav1.ObjectMeta{Name: "watch-index", Namespace: ns}}
		r.Spec.KubernetesConfig.Image = testutil.DefaultRedisImage
		r.Spec.RedisConfig = &common.RedisConfig{AdditionalRedisConfig: ptr.To("first")}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		count := func(name string) func() (int, error) {
			return func() (int, error) {
				var list rvb2.RedisList
				err := workloadCache.List(ctx, &list, client.InNamespace(ns), client.MatchingFields{controllercommon.ConfigSourcesIndex: "ConfigMap/" + name})
				return len(list.Items), err
			}
		}
		Eventually(count("first"), timeout, interval).Should(Equal(1))
		base := r.DeepCopy()
		r.Spec.RedisConfig.AdditionalRedisConfig = ptr.To("second")
		Expect(k8sClient.Patch(ctx, r, client.MergeFrom(base))).To(Succeed())
		Eventually(count("second"), timeout, interval).Should(Equal(1))
		Expect(count("first")()).To(Equal(0))
		Expect(k8sClient.Delete(ctx, r)).To(Succeed())
		Eventually(count("second"), timeout, interval).Should(Equal(0))
	})

	Context("When testing skip-reconcile annotation behavior", func() {
		It("should trigger reconcile when skip-reconcile annotation changes from true to false", func() {
			testutil.RunSkipReconcileTest(k8sClient, testutil.SkipReconcileTestConfig{
				Object: &rvb2.Redis{
					ObjectMeta: testutil.CreateTestObject("redis-skip-test", ns, nil),
					Spec: rvb2.RedisSpec{
						KubernetesConfig: common.KubernetesConfig{
							Image: testutil.DefaultRedisImage,
						},
					},
				},
				SkipAnnotationKey: controllercommon.RedisSkipReconcileAnnotation,
				StatefulSetName:   "redis-skip-test",
				Namespace:         ns,
				Timeout:           timeout,
				Interval:          interval,
			})
		})
	})
})
