package redisreplication

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// promotedMasterRecheckInterval is how soon a pod promoted over an empty
// master is probed again before the other pods are attached to it.
const promotedMasterRecheckInterval = 5 * time.Second

var errMasterPromoted = errors.New("promoted a data-holding pod, it is verified before the other pods are attached")

type masterPromoter interface {
	PromoteToMaster(context.Context, redis.ConnectionInfo) error
}

type surveyedPod struct {
	pod   *corev1.Pod
	keys  int64
	state redis.ReplicationState
}

type replicationSurvey []surveyedPod

// needsDetachedDataRecovery reports whether the repair left data-holding pods
// detached: it refused an empty master, or it could not tell several masters
// apart.
func needsDetachedDataRecovery(topology k8sutils.RedisReplicationTopology, master string, err error) bool {
	var refusal *emptyMasterError
	if errors.As(err, &refusal) {
		return true
	}
	return err == nil && master == "" && len(topology.Masters) > 1
}

// recoverDetachedData makes a data-holding pod the master when the masters the
// operator would otherwise replicate from restarted empty and Sentinel cannot
// fail over. One pass takes one step: it promotes a pod, or it attaches every
// pod to the only master that holds data once that master is verified. It
// returns "" and no error when it leaves the replication as it is.
func (r *Reconciler) recoverDetachedData(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, round *replicationRound) (string, error) {
	logger := log.FromContext(ctx)
	survey, err := r.surveyReplication(ctx, inst, topology)
	if err != nil {
		logger.Info("Not recovering data-holding pods: the replication could not be surveyed", "reason", err.Error())
		return "", nil
	}
	promote, master, err := survey.recoveryStep()
	if err != nil {
		logger.Info("Not recovering data-holding pods", "reason", err.Error())
		return "", nil
	}
	obs, err := round.reobserve()
	if err != nil || !sentinelsCannotAct(obs, inst.Namespace, survey.emptyMasters()) {
		logger.Info("Not recovering data-holding pods: Sentinel may still fail over or could not be observed", "error", err)
		return "", nil
	}
	if promote != nil {
		return "", r.promoteDataHoldingPod(ctx, inst, promote)
	}
	logger.Info("Attaching every pod to the only master that holds data", "master", master.Name)
	pods := survey.names()
	return master.Name, r.createRedisReplicationLink(ctx, inst, pods, pods, master.Name)
}

func (round *replicationRound) reobserve() (*redishealer.SentinelObservation, error) {
	if round.recheck == nil {
		return round.observation, nil
	}
	return round.recheck(false)
}

func (r *Reconciler) surveyReplication(ctx context.Context, inst *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology) (replicationSurvey, error) {
	if !topology.Complete() || r.Checker == nil {
		return nil, errors.New("not every pod could be probed")
	}
	names := append(slices.Clone(topology.Masters), topology.Slaves...)
	keyCounts, err := r.Checker.GetReplicationKeyCounts(ctx, inst, names)
	if err != nil {
		return nil, err
	}
	pods, err := r.replicaPods(ctx, inst.Namespace, names)
	if err != nil {
		return nil, err
	}
	conn, err := r.replicationConnection(ctx, inst)
	if err != nil {
		return nil, err
	}
	survey := make(replicationSurvey, 0, len(pods))
	for _, pod := range pods {
		keys, ok := keyCounts[pod.Name]
		if !ok {
			return nil, fmt.Errorf("key count of %s could not be read", pod.Name)
		}
		conn.Host = replicationProbeHost(inst, pod)
		fields, err := r.replicationProbe().ReplicationInfo(ctx, conn)
		if err != nil {
			return nil, fmt.Errorf("read replication state of %s: %w", pod.Name, err)
		}
		state, err := redis.ParseReplicationState(fields)
		if err != nil {
			return nil, fmt.Errorf("read replication state of %s: %w", pod.Name, err)
		}
		survey = append(survey, surveyedPod{pod: pod, keys: keys, state: state})
	}
	return survey, nil
}

func (r *Reconciler) replicationProbe() replicationProbe {
	if r.recoveryProbe != nil {
		return r.recoveryProbe
	}
	return redis.ReplicationProbe{}
}

func (r *Reconciler) replicationConnection(ctx context.Context, inst *rrvb2.RedisReplication) (redis.ConnectionInfo, error) {
	tlsConfig, err := r.sentinelTLSConfig(ctx, inst)
	if err != nil {
		return redis.ConnectionInfo{}, err
	}
	password, err := r.masterPassword(ctx, inst)
	if err != nil {
		return redis.ConnectionInfo{}, err
	}
	return redis.ConnectionInfo{Port: "6379", Password: password, TLSConfig: tlsConfig}, nil
}

func (s replicationSurvey) names() []string {
	names := make([]string, 0, len(s))
	for _, p := range s {
		names = append(names, p.pod.Name)
	}
	return names
}

func (s replicationSurvey) emptyMasters() []*corev1.Pod {
	var pods []*corev1.Pod
	for _, p := range s {
		if p.keys == 0 && p.state.IsMaster() {
			pods = append(pods, p.pod)
		}
	}
	return pods
}

func (s replicationSurvey) emptyMasterThatReplicated() *corev1.Pod {
	for _, p := range s {
		if p.keys == 0 && p.state.IsMaster() && !p.state.NeverReplicated() {
			return p.pod
		}
	}
	return nil
}

func (s replicationSurvey) dataHolders() replicationSurvey {
	return slices.DeleteFunc(slices.Clone(s), func(p surveyedPod) bool { return p.keys == 0 })
}

// recoveryStep returns the pod to promote, or the master that holds data and
// that every pod can be attached to without losing anything. An empty master
// only gives way when it never replicated since it started: one that did may
// have been flushed on purpose, and its empty dataset is then the newer one.
func (s replicationSurvey) recoveryStep() (promote, master *corev1.Pod, err error) {
	if replicated := s.emptyMasterThatReplicated(); replicated != nil {
		return nil, nil, fmt.Errorf("empty master %s has replicated since it started, its dataset may be the newer one", replicated.Name)
	}
	if len(s.emptyMasters()) == 0 {
		return nil, nil, errors.New("no empty master stands in for pods that hold data")
	}
	holders := s.dataHolders()
	masters := slices.DeleteFunc(slices.Clone(holders), func(p surveyedPod) bool { return !p.state.IsMaster() })
	switch len(masters) {
	case 0:
		source, ok := holders.commonSource()
		if !ok {
			return nil, nil, errors.New("the pods that hold data do not share one replication stream")
		}
		return source.pod, nil, nil
	case 1:
		if !holders.canContinueFrom(masters[0]) {
			return nil, nil, fmt.Errorf("a pod holds data that master %s lacks", masters[0].pod.Name)
		}
		return nil, masters[0].pod, nil
	}
	return nil, nil, errors.New("several masters hold data")
}

func (s replicationSurvey) canContinueFrom(source surveyedPod) bool {
	for _, p := range s {
		if !p.state.CanContinueFrom(source.state) {
			return false
		}
	}
	return true
}

// commonSource returns the first pod every other pod can continue from.
func (s replicationSurvey) commonSource() (surveyedPod, bool) {
	for _, p := range s {
		if s.canContinueFrom(p) {
			return p, true
		}
	}
	return surveyedPod{}, false
}

// sentinelsCannotAct reports whether the linked Sentinels provably leave the
// data-holding pods alone: there are none, none monitors the group, or all of
// them watch an empty master that is up and know no replica to promote or to
// turn back into one. A Sentinel that could not be asked is never proof.
func sentinelsCannotAct(obs *redishealer.SentinelObservation, namespace string, emptyMasters []*corev1.Pod) bool {
	if obs == nil {
		return true
	}
	if obs.Incomplete || obs.FailoverInProgress {
		return false
	}
	if obs.Monitored == 0 {
		return true
	}
	if obs.ElectedHost == "" || obs.ElectionDisputed() {
		return false
	}
	return !slices.ContainsFunc(obs.Reports, func(fields map[string]string) bool {
		return !sentinelWatchesLoneMaster(fields, namespace, emptyMasters)
	})
}

func sentinelWatchesLoneMaster(fields map[string]string, namespace string, masters []*corev1.Pod) bool {
	if fields["flags"] != "master" || fields["num-slaves"] != "0" {
		return false
	}
	return slices.ContainsFunc(masters, func(pod *corev1.Pod) bool {
		return redishealer.SentinelHostMatchesPod(fields["ip"], namespace, pod)
	})
}

// promoteDataHoldingPod records the promoted pod right away, so the status
// stops naming the empty master, and leaves attaching the other pods to the
// next pass, which probes the promoted pod again first.
func (r *Reconciler) promoteDataHoldingPod(ctx context.Context, inst *rrvb2.RedisReplication, pod *corev1.Pod) error {
	logger := log.FromContext(ctx)
	logger.Info("The master holds no keys, never replicated and Sentinel cannot fail over: promoting a pod that holds data", "pod", pod.Name)
	conn, err := r.replicationConnection(ctx, inst)
	if err != nil {
		return err
	}
	conn.Host = replicationProbeHost(inst, pod)
	promoter := r.promoter
	if promoter == nil {
		promoter = redis.ReplicationAdmin{}
	}
	if err := promoter.PromoteToMaster(ctx, conn); err != nil {
		return fmt.Errorf("promote %s: %w", pod.Name, err)
	}
	if err := r.UpdateRedisReplicationMaster(ctx, inst, pod.Name, false); err != nil {
		logger.Error(err, "Failed to record the promoted pod as master", "pod", pod.Name)
	}
	return errMasterPromoted
}
