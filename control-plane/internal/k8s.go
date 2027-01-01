// SPDX-License-Identifier: MIT

package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
)

// K8sClient implements KubeClient against a real cluster (client-go).
type K8sClient struct {
	cs        kubernetes.Interface
	Namespace string // defaults to "default"
}

// NewK8sClient builds a client from a kubeconfig YAML string (K8S_KUBECONFIG).
func NewK8sClient(kubeconfigYAML string) (*K8sClient, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfigYAML))
	if err != nil {
		return nil, fmt.Errorf("kubeconfig: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("clientset: %w", err)
	}
	return &K8sClient{cs: cs, Namespace: "default"}, nil
}

// NewK8sClientFromInterface lets tests inject a fake clientset.
func NewK8sClientFromInterface(cs kubernetes.Interface) *K8sClient {
	return &K8sClient{cs: cs, Namespace: "default"}
}

// runnerPodOptions is what each workload adds on top of the shared runner pod
// shape. Everything else comes from newRunnerPod and must stay identical
// across workloads.
type runnerPodOptions struct {
	Workload                      string
	Labels                        map[string]string
	Env                           []corev1.EnvVar
	ActiveDeadlineSeconds         int64
	TerminationGracePeriodSeconds *int64
	Volumes                       []corev1.Volume
	VolumeMounts                  []corev1.VolumeMount
}

// newRunnerPod builds the pod shape shared by the CI and MCP workloads. The
// shape (host-network, privileged, two emptyDir volumes, single container,
// ephemeral-storage limit on scaleway-em-rv1 only) is load-bearing. Don't
// tweak without a test.
func newRunnerPod(spec RunnerSpec, o runnerPodOptions) *corev1.Pod {
	limits := corev1.ResourceList{
		"riseproject.com/runner": resource.MustParse("1"),
	}
	if spec.Selector.Board == BoardScalewayEMRV1 {
		limits["ephemeral-storage"] = resource.MustParse("90Gi")
	}

	// Pod labels mirror the selector so AvailableSlots can count actives with
	// the same selector it uses for nodes.
	podLabels := map[string]string{
		"app":         "rise-riscv-runner",
		LabelWorkload: o.Workload,
	}
	for key, v := range o.Labels {
		podLabels[key] = v
	}
	for key, v := range spec.Selector.Labels() {
		podLabels[key] = v
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   spec.Name,
			Labels: podLabels,
		},
		Spec: corev1.PodSpec{
			NodeSelector:                  spec.Selector.Labels(),
			ActiveDeadlineSeconds:         ptr.To(o.ActiveDeadlineSeconds),
			TerminationGracePeriodSeconds: o.TerminationGracePeriodSeconds,
			RestartPolicy:                 corev1.RestartPolicyNever,
			HostNetwork:                   true,
			Containers: []corev1.Container{{
				Name:            "runner",
				Image:           spec.Image,
				ImagePullPolicy: corev1.PullPolicy(spec.PullPolicy),
				// privileged is required so the in-container dockerd can set
				// up iptables rules and the docker0 bridge.
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
				Env:             o.Env,
				Resources:       corev1.ResourceRequirements{Limits: limits},
				VolumeMounts: append([]corev1.VolumeMount{
					{Name: "docker-graph", MountPath: "/var/lib/docker"},
					{Name: "k0s", MountPath: "/var/lib/k0s"},
				}, o.VolumeMounts...),
			}},
			Volumes: append([]corev1.Volume{
				{Name: "docker-graph", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "k0s", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			}, o.Volumes...),
		},
	}
}

// createRunnerPod is the create call both Provision*Runner methods share.
func (k *K8sClient) createRunnerPod(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	created, err := k.cs.CoreV1().Pods(k.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil, ErrPodExists
	}
	return created, err
}

// PullPolicyFor picks IfNotPresent for the image the device plugin
// pre-caches on every runner node, and Always for anything else so new tags
// are picked up.
func PullPolicyFor(image, precached string) PullPolicy {
	if image == precached {
		return PullIfNotPresent
	}
	return PullAlways
}

func (k *K8sClient) ListPods(ctx context.Context) ([]Pod, error) {
	list, err := k.cs.CoreV1().Pods(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=rise-riscv-runner",
	})
	if err != nil {
		return nil, err
	}
	out := make([]Pod, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, convertPod(&list.Items[i]))
	}
	return out, nil
}

// convertPod maps a corev1.Pod to our slimmer internal.Pod.
func convertPod(p *corev1.Pod) Pod {
	out := Pod{
		Name:         p.Name,
		Workload:     p.Labels[LabelWorkload],
		Phase:        string(p.Status.Phase),
		NodeName:     p.Spec.NodeName,
		Message:      p.Status.Message,
		Reason:       p.Status.Reason,
		CreationTime: p.CreationTimestamp.Time,
	}
	for _, cs := range p.Status.ContainerStatuses {
		out.Containers = append(out.Containers, convertContainerStatus(cs))
	}
	for _, cs := range p.Status.InitContainerStatuses {
		out.InitContainers = append(out.InitContainers, convertContainerStatus(cs))
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			t := c.LastTransitionTime.Time
			out.ReadyTransition = &t
			break
		}
	}
	return out
}

func convertContainerStatus(cs corev1.ContainerStatus) ContainerStatus {
	out := ContainerStatus{Name: cs.Name}
	if cs.State.Running != nil {
		out.Running = true
		t := cs.State.Running.StartedAt.Time
		out.RunningStarted = &t
	}
	if cs.State.Terminated != nil {
		out.Terminated = true
		t := cs.State.Terminated.FinishedAt.Time
		out.TerminatedAt = &t
		ec := cs.State.Terminated.ExitCode
		out.ExitCode = &ec
		out.Reason = cs.State.Terminated.Reason
		out.Message = cs.State.Terminated.Message
	}
	if cs.State.Waiting != nil {
		out.Waiting = true
		out.WaitingReason = cs.State.Waiting.Reason
		out.WaitingMessage = cs.State.Waiting.Message
	}
	return out
}

func (k *K8sClient) GetPodEvents(ctx context.Context, podName string) ([]PodEvent, error) {
	evs, err := k.cs.CoreV1().Events(k.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + podName,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PodEvent, 0, len(evs.Items))
	for _, e := range evs.Items {
		out = append(out, convertEvent(e))
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := eventTime(out[i]), eventTime(out[j])
		if ti == nil || tj == nil {
			return ti != nil
		}
		return ti.Before(*tj)
	})
	return out, nil
}

func eventTime(e PodEvent) *time.Time {
	if e.LastSeen != nil {
		return e.LastSeen
	}
	if e.FirstSeen != nil {
		return e.FirstSeen
	}
	return nil
}

func convertEvent(e corev1.Event) PodEvent {
	out := PodEvent{Type: e.Type, Reason: e.Reason, Message: e.Message, Count: e.Count}
	if !e.FirstTimestamp.IsZero() {
		t := e.FirstTimestamp.Time
		out.FirstSeen = &t
	}
	if !e.LastTimestamp.IsZero() {
		t := e.LastTimestamp.Time
		out.LastSeen = &t
	} else if e.EventTime.Time != (time.Time{}) {
		t := e.EventTime.Time
		out.LastSeen = &t
	}
	return out
}

func (k *K8sClient) GetPodLogs(ctx context.Context, podName, container string) (string, error) {
	req := k.cs.CoreV1().Pods(k.Namespace).GetLogs(podName, &corev1.PodLogOptions{Container: container})
	rc, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, err := rc.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			break
		}
	}
	return string(buf), nil
}

// DeletePod treats a 404 as success (pod already gone).
func (k *K8sClient) DeletePod(ctx context.Context, podName string) error {
	err := k.cs.CoreV1().Pods(k.Namespace).Delete(ctx, podName, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Removes the pod API object without waiting for kubelet ack. A graceful
// delete hangs in Terminating when the node is gone.
func (k *K8sClient) ForceDeletePod(ctx context.Context, podName string) error {
	grace := int64(0)
	err := k.cs.CoreV1().Pods(k.Namespace).Delete(ctx, podName, metav1.DeleteOptions{GracePeriodSeconds: &grace})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (k *K8sClient) ListNodes(ctx context.Context) ([]Node, error) {
	list, err := k.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]Node, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, convertNode(&list.Items[i]))
	}
	return out, nil
}

func convertNode(n *corev1.Node) Node {
	out := Node{
		Name:     n.Name,
		Arch:     n.Labels[corev1.LabelArchStable],
		Board:    n.Labels[LabelBoard],
		Provider: n.Labels[LabelProvider],
		Kernel:   n.Status.NodeInfo.KernelVersion,
		Cordoned: n.Spec.Unschedulable,
	}
	if q, ok := n.Status.Allocatable["riseproject.com/runner"]; ok {
		out.Slots = int(q.Value())
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			out.Ready = c.Status == corev1.ConditionTrue
			if t := c.LastTransitionTime.Time; !t.IsZero() {
				out.ReadySince = &t
			}
		}
	}
	if len(n.Spec.Taints) > 0 {
		out.Taints = make([]NodeTaint, 0, len(n.Spec.Taints))
		for _, t := range n.Spec.Taints {
			out.Taints = append(out.Taints, NodeTaint{Key: t.Key, Value: t.Value, Effect: string(t.Effect)})
		}
	}
	return out
}

// KillPod patches activeDeadlineSeconds=1 so the kubelet marks the pod Failed
// (DeadlineExceeded) without removing it from the cluster — logs and events
// stay inspectable until Phase 5 deletes the pod. 404 is treated as success.
func (k *K8sClient) KillPod(ctx context.Context, podName string) error {
	patch := []byte(`{"spec":{"activeDeadlineSeconds":1}}`)
	_, err := k.cs.CoreV1().Pods(k.Namespace).Patch(ctx, podName, "application/strategic-merge-patch+json", patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// AvailableSlots returns total allocatable runner capacity on the selected
// nodes and the count of currently active runner pods.
//
// Actives are counted by the node a pod occupies rather than by the pod's own
// labels, since a pod consumes its node's slot whatever it is labelled with.
// Empty and Unknown phases count until Kubernetes confirms the pod is terminal.
// Unscheduled legacy pods without a provider count conservatively against each
// matching board pool until Kubernetes schedules them.
func (k *K8sClient) AvailableSlots(ctx context.Context, sel NodeSelector) (Capacity, error) {
	if !sel.Valid() {
		return Capacity{}, ErrEmptySelector
	}
	nodes, err := k.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: sel.Key(),
	})
	if err != nil {
		return Capacity{}, err
	}
	var total int
	inPool := make(map[string]bool, len(nodes.Items))
	for _, n := range nodes.Items {
		inPool[n.Name] = true
		if q, ok := n.Status.Allocatable["riseproject.com/runner"]; ok {
			total += int(q.Value())
		}
	}
	pods, err := k.cs.CoreV1().Pods(k.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=rise-riscv-runner",
	})
	if err != nil {
		return Capacity{}, err
	}
	active := 0
	activeByEntity := make(map[int64]int)
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		counts := false
		if p.Spec.NodeName == "" {
			counts = p.Labels[LabelBoard] == sel.Board &&
				(sel.Provider == "" || p.Labels[LabelProvider] == sel.Provider || p.Labels[LabelProvider] == "")
		} else {
			counts = inPool[p.Spec.NodeName]
		}
		if !counts {
			continue
		}
		active++
		entityID, err := strconv.ParseInt(p.Labels["riseproject.dev/entity_id"], 10, 64)
		if err != nil {
			continue
		}
		activeByEntity[entityID]++
	}
	return Capacity{
		Total: total, Active: active, Available: total - active,
		ActiveByEntity: activeByEntity,
	}, nil
}

var _ KubeClient = (*K8sClient)(nil)

// FailureInfo is the sealed interface implemented by FailureInfoV1 and
// FailureInfoV2. Two on-disk schemas coexist for workers.failure_info /
// jobs.failure_info, and which one is correct depends on the failure
// mode:
//
//   - FailureInfoV1 (non-pod failures): {"version":1,"message":"..."} --
//     a free-form human message with no structured fields. Used by the
//     scheduler when the failure isn't a k8s pod outcome (installation
//     404, job missing on GitHub, run completed with a queued job, ...).
//   - FailureInfoV2 (pod failures): {"version":2, "reason":<enum>,
//     "pod_reason":..., "pod_message":..., "containers":..., "events":...}
//     populated from CollectPodFailureInfo. Reason is a typed enum value
//     (ReasonPodFailed, ReasonPodStuckPending, ...).
//
// DB.Mark{Job,Worker}Failed accept the interface so a caller can pass
// either variant; the on-disk shape is determined by the concrete type.
// Renderers must look at "version" in the parsed JSON first and pick
// the right branch.
type FailureInfo interface {
	isFailureInfo()
}

// FailureInfoV1 is the non-pod failure shape: a free-form message and
// nothing else. Marshals as {"version":1, "message":"..."}.
type FailureInfoV1 struct {
	Message string
}

// FailureInfoV2 is the structured pod-failure shape produced by
// CollectPodFailureInfo. Marshals as {"version":2, "reason":..., ...}.
type FailureInfoV2 struct {
	Reason       FailureReason
	PodReason    string
	PodMessage   string
	Containers   map[string]ContainerInfo
	Events       []EventInfo
	CollectError string
}

func (FailureInfoV1) isFailureInfo() {}

func (FailureInfoV2) isFailureInfo() {}

func (f FailureInfoV1) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version int    `json:"version"`
		Message string `json:"message,omitempty"`
	}{1, f.Message})
}

func (f FailureInfoV2) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version      int                      `json:"version"`
		Reason       FailureReason            `json:"reason"`
		PodReason    string                   `json:"pod_reason,omitempty"`
		PodMessage   string                   `json:"pod_message,omitempty"`
		Containers   map[string]ContainerInfo `json:"containers,omitempty"`
		Events       []EventInfo              `json:"events,omitempty"`
		CollectError string                   `json:"collect_error,omitempty"`
	}{2, f.Reason, f.PodReason, f.PodMessage, f.Containers, f.Events, f.CollectError})
}

// ContainerInfo holds termination details + optional logs for one container.
type ContainerInfo struct {
	ExitCode *int32 `json:"exit_code"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	Logs     string `json:"logs,omitempty"`
}

// EventInfo captures one Kubernetes pod event.
type EventInfo struct {
	Type      string `json:"type"`
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Count     int32  `json:"count"`
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
}

// CollectPodFailureInfo builds the FailureInfoV2 shape: container exit
// codes/messages/logs plus pod events. Best-effort: never returns an error.
func (k *K8sClient) CollectPodFailureInfo(ctx context.Context, p Pod, reason FailureReason) FailureInfoV2 {
	info := FailureInfoV2{
		Reason:     reason,
		Containers: map[string]ContainerInfo{},
		Events:     nil,
		PodMessage: p.Message,
		PodReason:  p.Reason,
	}
	collect := func(list []ContainerStatus) {
		for _, cs := range list {
			ci := ContainerInfo{
				ExitCode: cs.ExitCode,
				Reason:   cs.Reason,
				Message:  cs.Message,
			}
			if cs.Waiting && ci.Reason == "" && ci.Message == "" {
				ci.Reason = cs.WaitingReason
				ci.Message = cs.WaitingMessage
			}
			logs, _ := k.GetPodLogs(ctx, p.Name, cs.Name)
			ci.Logs = logs
			info.Containers[cs.Name] = ci
		}
	}
	collect(p.Containers)
	collect(p.InitContainers)
	evs, _ := k.GetPodEvents(ctx, p.Name) // best-effort; an empty Events slice is OK
	for _, ev := range evs {
		info.Events = append(info.Events, EventInfo{
			Type:      ev.Type,
			Reason:    ev.Reason,
			Message:   ev.Message,
			Count:     ev.Count,
			FirstSeen: optTime(ev.FirstSeen),
			LastSeen:  optTime(ev.LastSeen),
		})
	}
	return info
}

func optTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
