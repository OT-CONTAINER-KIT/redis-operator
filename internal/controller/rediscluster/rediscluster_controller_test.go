package rediscluster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	controllercommon "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/testutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("Redis Cluster Controller", func() {
	Context("When deploying Redis Cluster from testdata", func() {
		var (
			redisCluster *rcvb2.RedisCluster
			testFile     string
		)

		BeforeEach(func() {
			testFile = filepath.Join("testdata", "full.yaml")
			redisCluster = &rcvb2.RedisCluster{}

			yamlFile, err := os.ReadFile(testFile)
			Expect(err).NotTo(HaveOccurred())

			err = yaml.Unmarshal(yamlFile, redisCluster)
			Expect(err).NotTo(HaveOccurred())

			redisCluster.Namespace = ns

			Expect(k8sClient.Create(context.Background(), redisCluster)).Should(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(context.Background(), redisCluster)).Should(Succeed())
		})

		It("should create all required resources", func() {
			By("verifying the Redis Cluster StatefulSet is created")
			leaderSts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisCluster.Name + "-leader",
					Namespace: ns,
				}, leaderSts)
			}, timeout, interval).Should(Succeed())

			By("verifying the Redis Cluster Leader Service is created")
			leaderSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisCluster.Name + "-leader",
					Namespace: ns,
				}, leaderSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying the Redis Cluster headless Service is created")
			headlessSvc := &corev1.Service{}
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisCluster.Name + "-leader-headless",
					Namespace: ns,
				}, headlessSvc)
			}, timeout, interval).Should(Succeed())

			By("verifying owner references")
			for _, obj := range []client.Object{leaderSts, leaderSvc, headlessSvc} {
				ownerRefs := obj.GetOwnerReferences()
				Expect(ownerRefs).To(HaveLen(1))
				Expect(ownerRefs[0].Name).To(Equal(redisCluster.Name))
			}

			By("verifying StatefulSet specifications")
			Expect(leaderSts.Spec.Template.Spec.SecurityContext).To(Equal(redisCluster.Spec.PodSecurityContext))
			Expect(leaderSts.Spec.Template.Spec.Containers[0].Image).To(Equal(redisCluster.Spec.KubernetesConfig.Image))
			Expect(leaderSts.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(Equal(redisCluster.Spec.KubernetesConfig.ImagePullPolicy))
			Expect(leaderSts.Spec.Template.Spec.Containers[0].Resources).To(Equal(*redisCluster.Spec.GetRedisLeaderResources()))

			By("verifying Service specifications")
			expectedLabels := map[string]string{
				"app":              redisCluster.Name + "-leader",
				"redis_setup_type": "cluster",
				"role":             "leader",
			}
			Expect(leaderSvc.Labels).To(Equal(expectedLabels))

			expectedHeadlessLabels := map[string]string{
				"app":              redisCluster.Name + "-leader",
				"redis_setup_type": "cluster",
				"role":             "leader",
			}
			Expect(headlessSvc.Labels).To(Equal(expectedHeadlessLabels))

			By("verifying cluster configuration")
			Expect(leaderSts.Spec.Replicas).NotTo(BeNil())
			expectedReplicas := int32(3)
			Expect(*leaderSts.Spec.Replicas).To(Equal(expectedReplicas))

			By("verifying Redis Cluster configuration")
			Expect(leaderSts.Spec.ServiceName).To(Equal(redisCluster.Name + "-leader-headless"))

			By("verifying resource requirements") // when set resources in redisLeader, it should be used instead of kubernetesConfig.resources
			container := leaderSts.Spec.Template.Spec.Containers[0]
			Expect(container.Resources.Limits).To(Equal(redisCluster.Spec.RedisLeader.Resources.Limits))
			Expect(container.Resources.Requests).To(Equal(redisCluster.Spec.RedisLeader.Resources.Requests))

			By("verifying Redis Exporter configuration")
			var exporterContainer *corev1.Container
			for _, c := range leaderSts.Spec.Template.Spec.Containers {
				if c.Name == "redis-exporter" {
					exporterContainer = &c //nolint:copyloopvar
					break
				}
			}
			Expect(exporterContainer).NotTo(BeNil(), "Redis Exporter container should exist")
			Expect(exporterContainer.Image).To(Equal(redisCluster.Spec.RedisExporter.Image))
			Expect(exporterContainer.ImagePullPolicy).To(Equal(redisCluster.Spec.RedisExporter.ImagePullPolicy))
			Expect(exporterContainer.Resources).To(Equal(*redisCluster.Spec.RedisExporter.Resources))

			By("marking leader StatefulSet ready and verifying leader and follower metrics Services")
			Eventually(func() error {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: redisCluster.Name + "-leader", Namespace: ns}, sts); err != nil {
					return err
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = *sts.Spec.Replicas
				sts.Status.ObservedGeneration = sts.Generation
				return k8sClient.Status().Update(ctx, sts)
			}, timeout, interval).Should(Succeed())

			for _, role := range []string{"leader", "follower"} {
				metricsSvc := &corev1.Service{}
				Eventually(func() error {
					return k8sClient.Get(ctx, types.NamespacedName{Name: redisCluster.Name + "-" + role + "-metrics", Namespace: ns}, metricsSvc)
				}, timeout, interval).Should(Succeed())
				Expect(metricsSvc.Labels).To(HaveKeyWithValue("app.kubernetes.io/component", "metrics"))
				Expect(metricsSvc.Spec.Ports).To(HaveLen(1))
				Expect(metricsSvc.Spec.Ports[0].Port).To(Equal(int32(controllercommon.RedisExporterPort)))
				Expect(metricsSvc.GetOwnerReferences()).To(HaveLen(1))
				Expect(metricsSvc.GetOwnerReferences()[0].Name).To(Equal(redisCluster.Name))
			}
		})
	})

	Context("When testing skip-reconcile annotation behavior", func() {
		It("should trigger reconcile when skip-reconcile annotation changes from true to false", func() {
			testutil.RunSkipReconcileTest(k8sClient, testutil.SkipReconcileTestConfig{
				Object: &rcvb2.RedisCluster{
					ObjectMeta: testutil.CreateTestObject("redis-cluster-skip-test", ns, nil),
					Spec: rcvb2.RedisClusterSpec{
						ClusterSize: ptr.To(int32(3)),
						KubernetesConfig: common.KubernetesConfig{
							Image: testutil.DefaultRedisImage,
						},
					},
				},
				SkipAnnotationKey: controllercommon.RedisClusterSkipReconcileAnnotation,
				StatefulSetName:   "redis-cluster-skip-test-leader",
				Namespace:         ns,
				Timeout:           timeout,
				Interval:          interval,
			})
		})
	})

	Context("When pods become not ready after the cluster has been Ready", func() {
		const degradedName = "redis-cluster-degraded-test"

		setStatefulSetReplicas := func(name string, readyReplicas, updatedReplicas int32) {
			Eventually(func() error {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, sts); err != nil {
					return err
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = readyReplicas
				sts.Status.AvailableReplicas = readyReplicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = updatedReplicas
				sts.Status.ObservedGeneration = sts.Generation
				return k8sClient.Status().Update(context.Background(), sts)
			}, timeout, interval).Should(Succeed())
		}

		getClusterStatus := func() (rcvb2.RedisClusterStatus, error) {
			rc := &rcvb2.RedisCluster{}
			err := k8sClient.Get(context.Background(), types.NamespacedName{Name: degradedName, Namespace: ns}, rc)
			return rc.Status, err
		}

		It("should leave the Ready state and decrease the ready replica counts", func() {
			redisCluster := &rcvb2.RedisCluster{
				ObjectMeta: testutil.CreateTestObject(degradedName, ns, nil),
				Spec: rcvb2.RedisClusterSpec{
					ClusterSize: ptr.To(int32(3)),
					KubernetesConfig: common.KubernetesConfig{
						Image: testutil.DefaultRedisImage,
					},
				},
			}
			Expect(k8sClient.Create(context.Background(), redisCluster)).Should(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.Delete(context.Background(), redisCluster)).Should(Succeed())
			})

			By("marking the leader and follower StatefulSets as ready")
			setStatefulSetReplicas(degradedName+"-leader", 3, 3)
			setStatefulSetReplicas(degradedName+"-follower", 3, 3)

			By("waiting for the operator to report all replicas as ready")
			Eventually(getClusterStatus, timeout, interval).Should(Equal(rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterBootstrap,
				Reason:                rcvb2.BootstrapClusterReason,
				ReadyLeaderReplicas:   3,
				ReadyFollowerReplicas: 3,
			}))

			By("simulating a cluster that has reached the Ready state")
			Eventually(func() error {
				rc := &rcvb2.RedisCluster{}
				if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: degradedName, Namespace: ns}, rc); err != nil {
					return err
				}
				rc.Status = rcvb2.RedisClusterStatus{
					State:                 rcvb2.RedisClusterReady,
					Reason:                rcvb2.ReadyClusterReason,
					ReadyLeaderReplicas:   3,
					ReadyFollowerReplicas: 3,
				}
				return k8sClient.Status().Update(context.Background(), rc)
			}, timeout, interval).Should(Succeed())

			By("verifying the status stays Ready while all pods are ready")
			Consistently(func() (rcvb2.RedisClusterState, error) {
				status, err := getClusterStatus()
				return status.State, err
			}, time.Second*2, interval).Should(Equal(rcvb2.RedisClusterReady))

			By("dropping one follower pod from ready")
			setStatefulSetReplicas(degradedName+"-follower", 2, 3)

			By("verifying the status leaves Ready and the follower count drops")
			Eventually(getClusterStatus, timeout, interval).Should(Equal(rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterInitializing,
				Reason:                rcvb2.InitializingClusterFollowerReason,
				ReadyLeaderReplicas:   3,
				ReadyFollowerReplicas: 2,
			}))

			By("dropping one leader pod from ready")
			setStatefulSetReplicas(degradedName+"-leader", 2, 3)

			By("verifying the leader count drops as well")
			Eventually(getClusterStatus, timeout, interval).Should(Equal(rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterInitializing,
				Reason:                rcvb2.InitializingClusterLeaderReason,
				ReadyLeaderReplicas:   2,
				ReadyFollowerReplicas: 2,
			}))

			By("recovering all pods while the follower rollout is still in progress")
			setStatefulSetReplicas(degradedName+"-leader", 3, 3)
			setStatefulSetReplicas(degradedName+"-follower", 3, 2)
			Eventually(getClusterStatus, timeout, interval).Should(Equal(rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterInitializing,
				Reason:                rcvb2.InitializingClusterFollowerReason,
				ReadyLeaderReplicas:   3,
				ReadyFollowerReplicas: 3,
			}))

			By("finishing the follower rollout without changing the ready replica counts")
			setStatefulSetReplicas(degradedName+"-follower", 3, 3)
			Eventually(getClusterStatus, timeout, interval).Should(Equal(rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterBootstrap,
				Reason:                rcvb2.BootstrapClusterReason,
				ReadyLeaderReplicas:   3,
				ReadyFollowerReplicas: 3,
			}))
		})
	})
	Context("When deploying a NodePort Redis Cluster", func() {
		var redisCluster *rcvb2.RedisCluster

		// announceEnv collects the cluster announce variables of the pod template.
		announceEnv := func(sts *appsv1.StatefulSet) map[string]string {
			env := map[string]string{}
			for _, container := range sts.Spec.Template.Spec.Containers {
				for _, e := range container.Env {
					if strings.HasPrefix(e.Name, "announce_port_") || strings.HasPrefix(e.Name, "announce_bus_port_") {
						env[e.Name] = e.Value
					}
				}
			}
			return env
		}

		// expectAnnounceEnvMatchesServices asserts that every announce variable of the
		// pod template carries the node port Kubernetes actually allocated to the
		// matching per-pod Service.
		expectAnnounceEnvMatchesServices := func(sts *appsv1.StatefulSet, role string) {
			env := announceEnv(sts)
			ExpectWithOffset(1, env).To(HaveLen(6), "every ordinal must contribute a client and a bus announce variable")
			for i := 0; i < 3; i++ {
				serviceName := fmt.Sprintf("%s-%s-%d", redisCluster.Name, role, i)
				svc := &corev1.Service{}
				ExpectWithOffset(1, k8sClient.Get(context.Background(), types.NamespacedName{Name: serviceName, Namespace: ns}, svc)).To(Succeed())

				ports := map[string]int32{}
				for _, port := range svc.Spec.Ports {
					ports[port.Name] = port.NodePort
				}
				ExpectWithOffset(1, ports["redis-client"]).NotTo(BeZero(), "Kubernetes must have allocated a client node port")
				ExpectWithOffset(1, ports["redis-bus"]).NotTo(BeZero(), "Kubernetes must have allocated a bus node port")

				prefix := strings.ReplaceAll(serviceName, "-", "_")
				ExpectWithOffset(1, env["announce_port_"+prefix]).To(Equal(strconv.Itoa(int(ports["redis-client"]))))
				ExpectWithOffset(1, env["announce_bus_port_"+prefix]).To(Equal(strconv.Itoa(int(ports["redis-bus"]))))
			}
		}

		getStatefulSet := func(name string) (*appsv1.StatefulSet, error) {
			sts := &appsv1.StatefulSet{}
			err := k8sClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, sts)
			return sts, err
		}

		BeforeEach(func() {
			redisCluster = &rcvb2.RedisCluster{}
			yamlFile, err := os.ReadFile(filepath.Join("testdata", "nodeport.yaml"))
			Expect(err).NotTo(HaveOccurred())
			Expect(yaml.Unmarshal(yamlFile, redisCluster)).To(Succeed())
			redisCluster.Namespace = ns

			Expect(k8sClient.Create(context.Background(), redisCluster)).Should(Succeed())
		})

		AfterEach(func() {
			Expect(k8sClient.Delete(context.Background(), redisCluster)).Should(Succeed())
			// The finalizer is removed on a later reconciliation, so the object
			// outlives the Delete call. Recreating it before then fails.
			Eventually(func() error {
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisCluster.Name,
					Namespace: ns,
				}, &rcvb2.RedisCluster{})
			}, timeout, interval).ShouldNot(Succeed())
		})

		It("should announce the allocated node ports from the first StatefulSet revision", func() {
			leaderName := redisCluster.Name + "-leader"
			followerName := redisCluster.Name + "-follower"

			By("waiting for the leader StatefulSet")
			var leaderSts *appsv1.StatefulSet
			Eventually(func() error {
				var err error
				leaderSts, err = getStatefulSet(leaderName)
				return err
			}, timeout, interval).Should(Succeed())

			By("verifying the leader announce variables match the node ports Kubernetes allocated")
			expectAnnounceEnvMatchesServices(leaderSts, "leader")

			By("verifying the leader pod template was not corrected by a later reconciliation")
			// The generation only stays at 1 if the first rendered spec already carried
			// the announce variables. When the per-pod Services were created after the
			// StatefulSet, the first revision was missing them and a second update
			// bumped the generation.
			Expect(leaderSts.Generation).To(BeEquivalentTo(1))
			Consistently(func() (int64, error) {
				sts, err := getStatefulSet(leaderName)
				return sts.Generation, err
			}, time.Second*2, interval).Should(BeEquivalentTo(1))

			By("marking the leader StatefulSet ready so the follower is reconciled")
			Eventually(func() error {
				sts, err := getStatefulSet(leaderName)
				if err != nil {
					return err
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = *sts.Spec.Replicas
				sts.Status.ObservedGeneration = sts.Generation
				return k8sClient.Status().Update(context.Background(), sts)
			}, timeout, interval).Should(Succeed())

			By("waiting for the follower StatefulSet")
			var followerSts *appsv1.StatefulSet
			Eventually(func() error {
				var err error
				followerSts, err = getStatefulSet(followerName)
				return err
			}, timeout, interval).Should(Succeed())

			By("verifying the follower announces its own node ports from its first revision")
			expectAnnounceEnvMatchesServices(followerSts, "follower")
			Expect(followerSts.Generation).To(BeEquivalentTo(1))

			By("verifying the leader announce variables did not leak into the follower template")
			for name := range announceEnv(followerSts) {
				Expect(name).NotTo(ContainSubstring("_leader_"))
			}
		})

		It("should delete the per-pod Services of ordinals removed by a scale-down", func() {
			// No StatefulSet controller runs in envtest, so readiness has to be
			// simulated. The operator refuses to scale down until both StatefulSets
			// report ready, and their spec changes as the test scales, so this is
			// re-applied on every poll rather than once.
			markReady := func(name string) {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, sts); err != nil {
					return
				}
				if sts.Spec.Replicas == nil {
					return
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = *sts.Spec.Replicas
				sts.Status.ObservedGeneration = sts.Generation
				_ = k8sClient.Status().Update(context.Background(), sts)
			}

			// perPodServices counts the Services named after a pod of a role, which
			// are the ones holding a node port allocation.
			perPodServices := func(role string) int {
				services := &corev1.ServiceList{}
				if err := k8sClient.List(context.Background(), services,
					client.InNamespace(ns),
					client.MatchingLabels{"app": redisCluster.Name + "-" + role},
				); err != nil {
					return -1
				}
				var count int
				for i := range services.Items {
					if _, perPod := services.Items[i].Labels["statefulset.kubernetes.io/pod-name"]; perPod {
						count++
					}
				}
				return count
			}

			setClusterSize := func(size int32) {
				Eventually(func() error {
					rc := &rcvb2.RedisCluster{}
					if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: redisCluster.Name, Namespace: ns}, rc); err != nil {
						return err
					}
					rc.Spec.ClusterSize = ptr.To(size)
					return k8sClient.Update(context.Background(), rc)
				}, timeout, interval).Should(Succeed())
			}

			countWhileReady := func(role string) func() int {
				return func() int {
					markReady(redisCluster.Name + "-leader")
					markReady(redisCluster.Name + "-follower")
					return perPodServices(role)
				}
			}

			By("waiting for the initial three shards")
			Eventually(countWhileReady("leader"), time.Second*30, interval).Should(Equal(3))

			By("scaling up to four shards")
			setClusterSize(4)
			Eventually(countWhileReady("leader"), time.Second*60, interval).Should(Equal(4))
			Eventually(countWhileReady("follower"), time.Second*60, interval).Should(Equal(4))

			By("scaling back down to three shards")
			setClusterSize(3)

			By("verifying the Service of the removed ordinal is deleted rather than left holding its node port")
			Eventually(countWhileReady("leader"), time.Second*60, interval).Should(Equal(3))
			Eventually(countWhileReady("follower"), time.Second*60, interval).Should(Equal(3))

			By("verifying the removed ordinal is gone by name")
			Consistently(func() error {
				svc := &corev1.Service{}
				return k8sClient.Get(context.Background(), types.NamespacedName{
					Name:      redisCluster.Name + "-leader-3",
					Namespace: ns,
				}, svc)
			}, time.Second*3, interval).ShouldNot(Succeed())
		})
	})

	It("ignores PodManagementPolicy changes unless recreate-statefulset is set", func() {
		const name = "cluster-pod-mgmt-policy"
		policy := string(appsv1.ParallelPodManagement)
		rc := &rcvb2.RedisCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rcvb2.RedisClusterSpec{
				ClusterSize:         ptr.To(int32(3)),
				PodManagementPolicy: &policy,
				KubernetesConfig:    common.KubernetesConfig{Image: testutil.DefaultRedisImage},
			},
		}
		Expect(k8sClient.Create(ctx, rc)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rc)) })

		markReady := func(stsName string) {
			Eventually(func() error {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: stsName, Namespace: ns}, sts); err != nil {
					return err
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = *sts.Spec.Replicas
				sts.Status.ObservedGeneration = sts.Generation
				return k8sClient.Status().Update(ctx, sts)
			}, timeout, interval).Should(Succeed())
		}

		leaderSts := &appsv1.StatefulSet{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: name + "-leader", Namespace: ns}, leaderSts)
		}, timeout, interval).Should(Succeed())
		Expect(leaderSts.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
		markReady(name + "-leader")

		followerSts := &appsv1.StatefulSet{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: name + "-follower", Namespace: ns}, followerSts)
		}, timeout, interval).Should(Succeed())
		Expect(followerSts.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
		leaderUID, followerUID := leaderSts.UID, followerSts.UID

		Eventually(func() error {
			cur := &rcvb2.RedisCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), cur); err != nil {
				return err
			}
			base := cur.DeepCopy()
			ordered := string(appsv1.OrderedReadyPodManagement)
			cur.Spec.PodManagementPolicy = &ordered
			return k8sClient.Patch(ctx, cur, client.MergeFrom(base))
		}, timeout, interval).Should(Succeed())

		Consistently(func() appsv1.PodManagementPolicyType {
			l := &appsv1.StatefulSet{}
			f := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-leader", Namespace: ns}, l)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-follower", Namespace: ns}, f)).To(Succeed())
			Expect(l.UID).To(Equal(leaderUID))
			Expect(f.UID).To(Equal(followerUID))
			Expect(f.Spec.PodManagementPolicy).To(Equal(appsv1.ParallelPodManagement))
			return l.Spec.PodManagementPolicy
		}, time.Second, interval).Should(Equal(appsv1.ParallelPodManagement))

		Eventually(func() error {
			cur := &rcvb2.RedisCluster{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), cur); err != nil {
				return err
			}
			base := cur.DeepCopy()
			if cur.Annotations == nil {
				cur.Annotations = map[string]string{}
			}
			cur.Annotations[controllercommon.AnnotationKeyRecreateStatefulset] = "true"
			return k8sClient.Patch(ctx, cur, client.MergeFrom(base))
		}, timeout, interval).Should(Succeed())

		Eventually(func() (appsv1.PodManagementPolicyType, error) {
			l := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-leader", Namespace: ns}, l); err != nil {
				return "", err
			}
			if l.UID == leaderUID {
				return "", nil
			}
			return l.Spec.PodManagementPolicy, nil
		}, timeout, interval).Should(Equal(appsv1.OrderedReadyPodManagement))
		markReady(name + "-leader")

		Eventually(func() (appsv1.PodManagementPolicyType, error) {
			f := &appsv1.StatefulSet{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name + "-follower", Namespace: ns}, f); err != nil {
				return "", err
			}
			if f.UID == followerUID {
				return "", nil
			}
			return f.Spec.PodManagementPolicy, nil
		}, timeout, interval).Should(Equal(appsv1.OrderedReadyPodManagement))
	})

	It("respects storage.keepAfterDelete and wires ACL PVC mounts", func() {
		for _, tc := range []struct {
			name string
			keep bool
		}{
			{name: "cluster-keep-pvc-true", keep: true},
			{name: "cluster-keep-pvc-false", keep: false},
		} {
			pvcNames := []string{
				tc.name + "-leader-" + tc.name + "-leader-0",
				tc.name + "-follower-" + tc.name + "-follower-0",
				"node-conf-" + tc.name + "-leader-0",
				"node-conf-" + tc.name + "-follower-0",
			}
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

			rc := &rcvb2.RedisCluster{
				ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: ns},
				Spec: rcvb2.RedisClusterSpec{
					ClusterSize:      ptr.To(int32(1)),
					KubernetesConfig: common.KubernetesConfig{Image: testutil.DefaultRedisImage},
					ACL:              &common.ACLConfig{PersistentVolumeClaim: ptr.To("acl-pvc")},
					Storage: &rcvb2.ClusterStorage{
						NodeConfVolume: true,
						Storage: common.Storage{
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
				},
			}
			Expect(k8sClient.Create(ctx, rc)).To(Succeed())

			leaderSts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: tc.name + "-leader", Namespace: ns}, leaderSts)
			}, timeout, interval).Should(Succeed())
			Expect(leaderSts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("PersistentVolumeClaim.ClaimName", "acl-pvc")))
			Expect(leaderSts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis"}))
			Expect(leaderSts.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "ACL_FILE_PATH", Value: "/data/redis/user.acl"}))

			Eventually(func() error {
				sts := &appsv1.StatefulSet{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: tc.name + "-leader", Namespace: ns}, sts); err != nil {
					return err
				}
				sts.Status.Replicas = *sts.Spec.Replicas
				sts.Status.ReadyReplicas = *sts.Spec.Replicas
				sts.Status.AvailableReplicas = *sts.Spec.Replicas
				sts.Status.CurrentReplicas = *sts.Spec.Replicas
				sts.Status.UpdatedReplicas = *sts.Spec.Replicas
				sts.Status.ObservedGeneration = sts.Generation
				return k8sClient.Status().Update(ctx, sts)
			}, timeout, interval).Should(Succeed())

			followerSts := &appsv1.StatefulSet{}
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: tc.name + "-follower", Namespace: ns}, followerSts)
			}, timeout, interval).Should(Succeed())
			Expect(followerSts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("PersistentVolumeClaim.ClaimName", "acl-pvc")))
			Expect(followerSts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis"}))
			Expect(followerSts.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: "ACL_FILE_PATH", Value: "/data/redis/user.acl"}))

			Eventually(func() bool {
				cur := &rcvb2.RedisCluster{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), cur); err != nil {
					return false
				}
				return controllerutil.ContainsFinalizer(cur, RedisClusterFinalizer)
			}, timeout, interval).Should(BeTrue())

			Expect(k8sClient.Delete(ctx, rc)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(rc), &rcvb2.RedisCluster{}))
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
})
