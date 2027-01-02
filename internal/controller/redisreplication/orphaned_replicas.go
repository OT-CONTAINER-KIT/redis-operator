package redisreplication

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type replicationProbe interface {
	ReplicationInfo(context.Context, redis.ConnectionInfo) (map[string]string, error)
}

type sentinelRecoveryState int

const (
	sentinelUnconfirmed sentinelRecoveryState = iota
	sentinelNeedsBootstrap
	sentinelConfirmed
)

func (r *Reconciler) recoverOrphanedReplicas(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string, obs *redishealer.SentinelObservation) (bool, error) {
	targets, bootstrap, err := r.orphanRecoveryTargets(ctx, inst, topology, master, obs)
	if err != nil {
		log.FromContext(ctx).Error(err, "Could not verify orphaned replicas", "master", master)
		return false, nil
	}
	if err := r.reattachOrphanedReplicas(ctx, inst, master, targets); err != nil {
		return false, err
	}
	return bootstrap, nil
}

func (r *Reconciler) recoverPartialOrphanedReplicas(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string) error {
	targets, _, err := r.orphanRecoveryTargets(ctx, inst, topology, master, nil)
	if err != nil {
		return err
	}
	return r.reattachOrphanedReplicas(ctx, inst, master, targets)
}

func (r *Reconciler) reattachOrphanedReplicas(ctx context.Context, inst *rrvb2.RedisReplication, master string, targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	log.FromContext(ctx).Info("Reattaching orphaned replicas", "master", master, "replicas", targets)
	pods := append(targets, master)
	return r.createRedisReplicationLink(ctx, inst, pods, pods, master)
}

func (r *Reconciler) orphanRecoveryTargets(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string, obs *redishealer.SentinelObservation) ([]string, bool, error) {
	pod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, master, metav1.GetOptions{})
	if err != nil || !k8sutils.IsRedisPodProbeable(pod) {
		return nil, false, err
	}
	tlsConfig, err := r.sentinelTLSConfig(ctx, inst)
	if err != nil {
		return nil, false, err
	}
	probe := r.recoveryProbe
	if probe == nil {
		probe = redis.ReplicationProbe{}
	}
	proceed, bootstrap, configure, err := r.evaluateSentinelOrphanState(ctx, inst, topology, pod, obs)
	if err != nil || !proceed {
		return nil, bootstrap, err
	}
	targets, err := r.orphanedReplicas(ctx, inst, pod, topology.Slaves, redis.ConnectionInfo{TLSConfig: tlsConfig}, probe)
	return targets, configure && err == nil && len(targets) > 0, err
}

func (r *Reconciler) evaluateSentinelOrphanState(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, pod *corev1.Pod, obs *redishealer.SentinelObservation) (proceed, bootstrap, configure bool, err error) {
	if !inst.EnableSentinel() {
		return true, false, false, nil
	}
	switch sentinelRecoveryStateFor(inst, pod, obs) {
	case sentinelNeedsBootstrap:
		return false, true, false, nil
	case sentinelConfirmed:
		return true, false, false, nil
	}
	retired, err := r.sentinelMonitorsRetiredAddress(ctx, inst, topology, obs)
	if err != nil || !retired {
		return false, false, false, err
	}
	return true, false, true, nil
}

func sentinelRecoveryStateFor(inst *rrvb2.RedisReplication, pod *corev1.Pod, obs *redishealer.SentinelObservation) sentinelRecoveryState {
	if obs == nil || obs.Incomplete {
		return sentinelUnconfirmed
	}
	if obs.Uninitialized+obs.Monitored != int(inst.Spec.Sentinel.Size) {
		return sentinelUnconfirmed
	}
	if obs.Monitored == 0 {
		return sentinelNeedsBootstrap
	}
	for _, fields := range obs.Reports {
		if !sentinelConfirmsMaster(fields, inst, pod) {
			return sentinelUnconfirmed
		}
	}
	if obs.ElectedHost == "" {
		return sentinelUnconfirmed
	}
	return sentinelConfirmed
}

func sentinelConfirmsMaster(fields map[string]string, inst *rrvb2.RedisReplication, pod *corev1.Pod) bool {
	return fields["name"] == inst.SentinelMasterName() && fields["flags"] == "master" && fields["port"] == "6379" &&
		redishealer.SentinelHostMatchesPod(fields["ip"], inst.Namespace, pod)
}

func (r *Reconciler) orphanedReplicas(ctx context.Context, inst *rrvb2.RedisReplication, master *corev1.Pod, replicas []string, conn redis.ConnectionInfo, probe replicationProbe) ([]string, error) {
	var err error
	conn.Port = "6379"
	conn.Password, err = r.masterPassword(ctx, inst)
	if err != nil {
		return nil, err
	}
	conn.Host = replicationProbeHost(inst, master)
	info, err := probe.ReplicationInfo(ctx, conn)
	connected, convErr := strconv.Atoi(info["connected_slaves"])
	if err != nil || info["role"] != "master" || convErr != nil || connected < 0 || connected >= len(replicas) {
		return nil, err
	}
	pods, err := r.replicaPods(ctx, inst.Namespace, replicas)
	if err != nil {
		return nil, err
	}
	return probeReplicaUpstreams(ctx, inst, master, pods, conn, probe)
}

func probeReplicaUpstreams(ctx context.Context, inst *rrvb2.RedisReplication, master *corev1.Pod, pods []*corev1.Pod, conn redis.ConnectionInfo, probe replicationProbe) ([]string, error) {
	addresses := map[netip.Addr]bool{}
	addPodAddresses(addresses, master)
	for _, pod := range pods {
		addPodAddresses(addresses, pod)
	}
	var targets []string
	for _, pod := range pods {
		conn.Host = replicationProbeHost(inst, pod)
		info, err := probe.ReplicationInfo(ctx, conn)
		if err != nil || info["role"] != "slave" {
			return nil, err
		}
		upstream, err := netip.ParseAddr(info["master_host"])
		if err == nil && info["master_link_status"] == "down" && !addresses[upstream.Unmap()] {
			targets = append(targets, pod.Name)
		}
	}
	return targets, nil
}

func (r *Reconciler) replicaPods(ctx context.Context, namespace string, names []string) ([]*corev1.Pod, error) {
	pods := make([]*corev1.Pod, 0, len(names))
	for _, name := range names {
		pod, err := r.K8sClient.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if !k8sutils.IsRedisPodProbeable(pod) {
			return nil, fmt.Errorf("replica %s is no longer ready", name)
		}
		pods = append(pods, pod)
	}
	return pods, nil
}

func addPodAddresses(ips map[netip.Addr]bool, pod *corev1.Pod) {
	if ip, err := netip.ParseAddr(pod.Status.PodIP); err == nil {
		ips[ip.Unmap()] = true
	}
	for _, addr := range pod.Status.PodIPs {
		if ip, err := netip.ParseAddr(addr.IP); err == nil {
			ips[ip.Unmap()] = true
		}
	}
}

func replicationProbeHost(inst *rrvb2.RedisReplication, pod *corev1.Pod) string {
	if inst.Spec.TLS != nil {
		return replicationPodHostname(inst, pod.Name)
	}
	return pod.Status.PodIP
}
