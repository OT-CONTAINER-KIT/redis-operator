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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
		})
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
