package redisreplication

import (
	"context"
	"fmt"
	"net/netip"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type replicationProbe interface {
	SentinelMaster(context.Context, redis.ConnectionInfo, string) (map[string]string, error)
	ReplicationInfo(context.Context, redis.ConnectionInfo) (map[string]string, error)
}

type sentinelRecoveryState int

const (
	sentinelUnconfirmed sentinelRecoveryState = iota
	sentinelNeedsBootstrap
	sentinelConfirmed
)

func (r *Reconciler) recoverOrphanedReplicas(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string) (bool, error) {
	targets, bootstrap, err := r.orphanRecoveryTargets(ctx, inst, topology.Slaves, master)
	if err != nil {
		log.FromContext(ctx).Error(err, "Could not verify orphaned replicas", "master", master)
		return false, nil
	}
	if len(targets) == 0 {
		return bootstrap, nil
	}
	log.FromContext(ctx).Info("Reattaching orphaned replicas", "master", master, "replicas", targets)
	return false, r.createRedisReplicationLink(ctx, inst, append(targets, master), master)
}

func (r *Reconciler) orphanRecoveryTargets(ctx context.Context, inst *rrvb2.RedisReplication, replicas []string, master string) ([]string, bool, error) {
	pod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, master, metav1.GetOptions{})
	if err != nil {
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
	conn := redis.ConnectionInfo{TLSConfig: tlsConfig}
	state, err := r.sentinelRecoveryState(ctx, inst, pod, conn, probe)
	if err != nil || state != sentinelConfirmed {
		return nil, state == sentinelNeedsBootstrap, err
	}
	targets, err := r.orphanedReplicas(ctx, inst, pod, replicas, conn, probe)
	return targets, false, err
}

func (r *Reconciler) sentinelRecoveryState(ctx context.Context, inst *rrvb2.RedisReplication, master *corev1.Pod, conn redis.ConnectionInfo, probe replicationProbe) (sentinelRecoveryState, error) {
	peers, err := r.getSentinelPods(ctx, inst)
	if err != nil {
		return sentinelUnconfirmed, err
	}
	if !k8sutils.IsRedisPodProbeable(master) || len(peers.Items) != int(inst.Spec.Sentinel.Size) {
		return sentinelUnconfirmed, nil
	}
	conn.Port = "26379"
	conn.Password, err = r.sentinelPassword(ctx, inst)
	if err != nil {
		return sentinelUnconfirmed, err
	}
	return inspectSentinelMasters(ctx, peers.Items, conn, probe, master.Status.PodIP, replicationPodHostname(inst, master.Name))
}

func inspectSentinelMasters(ctx context.Context, peers []corev1.Pod, conn redis.ConnectionInfo, probe replicationProbe, ip, hostname string) (sentinelRecoveryState, error) {
	votes := 0
	for _, peer := range peers {
		if !k8sutils.IsRedisPodProbeable(&peer) {
			return sentinelUnconfirmed, nil
		}
		conn.Host = peer.Status.PodIP
		state, err := probe.SentinelMaster(ctx, conn, masterGroupName)
		if err != nil {
			return sentinelUnconfirmed, fmt.Errorf("read monitored master from sentinel %s: %w", peer.Name, err)
		}
		if state == nil {
			continue
		}
		if !sentinelConfirmsMaster(state, ip, hostname) {
			log.FromContext(ctx).V(1).Info("Waiting for Sentinel to confirm a stable master", "sentinel", peer.Name, "address", state["ip"], "flags", state["flags"])
			return sentinelUnconfirmed, nil
		}
		votes++
	}
	if votes == 0 && len(peers) > 0 {
		return sentinelNeedsBootstrap, nil
	}
	if votes > len(peers)/2 {
		return sentinelConfirmed, nil
	}
	return sentinelUnconfirmed, nil
}

func sentinelConfirmsMaster(fields map[string]string, ip, hostname string) bool {
	return fields["name"] == masterGroupName && fields["flags"] == "master" && fields["port"] == "6379" &&
		(fields["ip"] == ip || fields["ip"] == hostname)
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
	if err != nil || info["role"] != "master" || info["connected_slaves"] != "0" {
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
