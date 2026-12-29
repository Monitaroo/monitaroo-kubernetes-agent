package cluster

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// Bornes de ce qui part : un cluster hors norme ne doit pas envoyer des rapports sans fin.
const (
	maxPods            = 50
	maxVolumeWorkloads = 5
	maxMessage         = 300
)

// amounts additionne du processeur (cœurs) et de la mémoire (octets).
type amounts struct{ cpu, memory float64 }

func (a amounts) plus(b amounts) amounts { return amounts{a.cpu + b.cpu, a.memory + b.memory} }
func (a amounts) max(b amounts) amounts {
	return amounts{math.Max(a.cpu, b.cpu), math.Max(a.memory, b.memory)}
}

func (a amounts) out() protocol.Amounts {
	return protocol.Amounts{CPU: ptr(cores(a.cpu)), Memory: ptr(uint64(math.Round(math.Max(a.memory, 0))))}
}

// cores arrondit au dixième de millicœur : plus fin n'a pas de sens et ferait bouger l'état pour rien.
func cores(v float64) float64 { return math.Round(math.Max(v, 0)*1e4) / 1e4 }

func quantities(r kube.Resources) amounts {
	cpu, _ := r["cpu"].Value()
	memory, _ := r["memory"].Value()
	return amounts{cpu, memory}
}

// requested calcule ce qu'un pod réserve, comme l'ordonnanceur de Kubernetes : la somme de ses conteneurs et de
// ses sidecars, ou le plus gourmand de ses conteneurs d'initialisation s'il demande davantage.
func requested(p *kube.PodSpec) amounts {
	var sum, sidecars, start amounts
	for i := range p.Containers {
		sum = sum.plus(quantities(p.Containers[i].Resources.Requests))
	}
	for i := range p.InitContainers {
		r := quantities(p.InitContainers[i].Resources.Requests)
		if p.InitContainers[i].RestartPolicy == "Always" {
			sidecars = sidecars.plus(r)
			start = start.max(sidecars)
			continue
		}
		start = start.max(sidecars.plus(r))
	}
	total := sum.plus(sidecars).max(start)
	// Une réservation posée sur le pod entier remplace celle des conteneurs.
	if v, ok := p.Resources.Requests["cpu"].Value(); ok {
		total.cpu = v
	}
	if v, ok := p.Resources.Requests["memory"].Value(); ok {
		total.memory = v
	}
	return total.plus(quantities(p.Overhead))
}

// limits additionne les limites d'un pod. Un seul conteneur sans limite suffit pour que le pod n'en ait pas.
func limits(p *kube.PodSpec) protocol.Amounts {
	one := func(resource string) (float64, bool) {
		if v, ok := p.Resources.Limits[resource].Value(); ok {
			return v, true
		}
		total := 0.0
		for i := range p.Containers {
			v, ok := p.Containers[i].Resources.Limits[resource].Value()
			if !ok {
				return 0, false
			}
			total += v
		}
		return total, len(p.Containers) > 0
	}
	var out protocol.Amounts
	if v, ok := one("cpu"); ok {
		out.CPU = ptr(cores(v))
	}
	if v, ok := one("memory"); ok {
		out.Memory = ptr(uint64(v))
	}
	return out
}

var pressures = []string{"MemoryPressure", "DiskPressure", "PIDPressure"}

// Étiquettes qui nomment le groupe de nœuds, selon l'hébergeur.
var poolLabels = []string{
	"k8s.scaleway.com/pool-name", "nodepool", "eks.amazonaws.com/nodegroup", "cloud.google.com/gke-nodepool",
	"kubernetes.azure.com/agentpool", "doks.digitalocean.com/node-pool",
}

// Nodes construit la section nodes.
func Nodes(s *Snapshot) []protocol.ClusterNode {
	type load struct {
		all, daemons amounts
		pods         int
	}
	loads := map[string]*load{}
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Spec.NodeName == "" || p.Finished() {
			continue
		}
		l := loads[p.Spec.NodeName]
		if l == nil {
			l = &load{}
			loads[p.Spec.NodeName] = l
		}
		r := requested(&p.Spec)
		l.all = l.all.plus(r)
		l.pods++
		if s.owner(p).kind == "DaemonSet" {
			l.daemons = l.daemons.plus(r)
		}
	}

	out := make([]protocol.ClusterNode, 0, len(s.Nodes))
	for i := range s.Nodes {
		n := &s.Nodes[i]
		label := func(names ...string) *string {
			for _, name := range names {
				if v := n.Metadata.Labels[name]; v != "" {
					return &v
				}
			}
			return nil
		}
		l := loads[n.Metadata.Name]
		if l == nil {
			l = &load{}
		}
		pods, _ := n.Status.Allocatable["pods"].Value()
		node := protocol.ClusterNode{
			Name: n.Metadata.Name, Ready: n.Ready(), Pressures: []string{}, Schedulable: !n.Spec.Unschedulable,
			Version: strings.TrimPrefix(n.Status.Info.Kubelet, "v"), OS: n.Status.Info.OS,
			Kernel: n.Status.Info.Kernel, Arch: n.Status.Info.Arch,
			InstanceType: label("node.kubernetes.io/instance-type"), Pool: label(poolLabels...),
			Zone: label("topology.kubernetes.io/zone"), CreatedAt: n.Metadata.Created,
			Allocatable: quantities(n.Status.Allocatable).out(), Requested: l.all.out(), DaemonSets: l.daemons.out(),
			Pods: l.pods, PodsAllocatable: int(pods),
		}
		if c := kube.Find(n.Status.Conditions, "Ready"); c != nil {
			node.ReadySince = c.LastTransition
			if !node.Ready {
				node.Reason = text(c.Reason)
			}
		}
		for _, name := range pressures {
			if c := kube.Find(n.Status.Conditions, name); c != nil && c.Status == "True" {
				node.Pressures = append(node.Pressures, name)
			}
		}
		out = append(out, node)
	}
	slices.SortFunc(out, func(a, b protocol.ClusterNode) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Workloads construit la section workloads.
func Workloads(s *Snapshot) []protocol.ClusterWorkload {
	pods := map[key][]*kube.Pod{}
	for i := range s.Pods {
		k := s.owner(&s.Pods[i])
		pods[k] = append(pods[k], &s.Pods[i])
	}
	lastJob := lastJobs(s)

	out := []protocol.ClusterWorkload{}
	add := func(k key, w protocol.ClusterWorkload) {
		w.Namespace, w.Kind, w.Name = k.namespace, k.kind, k.name
		if w.Pods == nil {
			w.Pods = []protocol.ClusterPod{}
		}
		out = append(out, w)
	}
	for _, wp := range workloadPaths {
		for i := range s.Workloads[wp.kind] {
			w := &s.Workloads[wp.kind][i]
			k := key{w.Metadata.Namespace, wp.kind, w.Metadata.Name}
			mine := pods[k]
			delete(pods, k)
			switch wp.kind {
			case "CronJob":
				add(k, cronJob(w, lastJob[k]))
			case "Job":
				// Les passages d'un CronJob sont résumés par lui. Un Job réussi n'a plus rien à dire.
				if o := w.Metadata.Controller(); o != nil && o.Kind == "CronJob" {
					continue
				}
				if job, ok := singleJob(w, mine); ok {
					add(k, job)
				}
			default:
				add(k, replicated(wp.kind, w, mine))
			}
		}
	}
	// Restent les pods sans workload connu : pods seuls, ou pilotés par un opérateur (base de données, par exemple).
	for k, mine := range pods {
		// Le Job ou le ReplicaSet a disparu entre deux lectures, ses pods suivent.
		if k.kind == "Job" || k.kind == "CronJob" {
			continue
		}
		mine = slices.DeleteFunc(mine, (*kube.Pod).Finished)
		if len(mine) == 0 {
			continue
		}
		w := describe(&mine[0].Spec)
		w.Desired = len(mine)
		w.Pods, w.PodsCount, w.Ready = podList(mine)
		add(k, w)
	}
	slices.SortFunc(out, func(a, b protocol.ClusterWorkload) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
	})
	return out
}

// describe reprend du modèle des pods ce qui les décrit : images, réservation et limite.
func describe(spec *kube.PodSpec) protocol.ClusterWorkload {
	w := protocol.ClusterWorkload{Images: []string{}, PodRequests: requested(spec).out(), PodLimits: limits(spec)}
	for i := range spec.Containers {
		if image := spec.Containers[i].Image; !slices.Contains(w.Images, image) {
			w.Images = append(w.Images, image)
		}
	}
	return w
}

func replicated(kind string, w *kube.Workload, pods []*kube.Pod) protocol.ClusterWorkload {
	out := describe(&w.Spec.Template.Spec)
	updated := 0
	if kind == "DaemonSet" {
		out.Desired, out.Ready, updated = w.Status.DesiredNumber, w.Status.NumberReady, w.Status.UpdatedNumber
	} else {
		out.Desired = 1 // valeur par défaut de Kubernetes
		if w.Spec.Replicas != nil {
			out.Desired = *w.Spec.Replicas
		}
		out.Ready, updated = w.Status.ReadyReplicas, w.Status.UpdatedReplicas
	}
	out.Updating = w.Status.ObservedGeneration < w.Metadata.Generation || updated < out.Desired
	if c := kube.Find(w.Status.Conditions, "Progressing"); kind == "Deployment" && c != nil {
		switch c.Reason {
		case "NewReplicaSetAvailable":
			out.DeployedAt = c.LastUpdate
		case "ProgressDeadlineExceeded":
			out.Stalled = true
		}
	}
	// Un pod arrêté pour de bon (évincé, par exemple) a déjà son remplaçant.
	out.Pods, out.PodsCount, _ = podList(slices.DeleteFunc(pods, (*kube.Pod).Finished))
	return out
}

func cronJob(w *kube.Workload, last *kube.Workload) protocol.ClusterWorkload {
	out := describe(&w.Spec.JobTemplate.Spec.Template.Spec)
	out.Run = &protocol.ClusterRun{
		Schedule: text(w.Spec.Schedule), Suspended: w.Spec.Suspend, Active: int(w.Status.Active),
		LastRunAt: w.Status.LastSchedule, LastSuccessAt: w.Status.LastSuccess,
	}
	if last != nil {
		out.Run.LastResult, out.Run.FailedReason = result(last)
	}
	return out
}

func singleJob(w *kube.Workload, pods []*kube.Pod) (protocol.ClusterWorkload, bool) {
	out := describe(&w.Spec.Template.Spec)
	run := &protocol.ClusterRun{Active: int(w.Status.Active), LastRunAt: ptr(w.Metadata.Created)}
	run.LastResult, run.FailedReason = result(w)
	out.Run = run
	out.Pods, out.PodsCount, _ = podList(pods)
	failed := run.LastResult != nil && *run.LastResult == "failed"
	return out, failed || run.Active > 0
}

// result dit comment un Job s'est terminé, nil s'il est en cours.
func result(w *kube.Workload) (outcome, reason *string) {
	if c := kube.Find(w.Status.Conditions, "Failed"); c != nil && c.Status == "True" {
		return ptr("failed"), text(c.Reason)
	}
	if c := kube.Find(w.Status.Conditions, "Complete"); c != nil && c.Status == "True" {
		return ptr("succeeded"), nil
	}
	return nil, nil
}

// lastJobs renvoie le dernier passage terminé de chaque CronJob.
func lastJobs(s *Snapshot) map[key]*kube.Workload {
	out := map[key]*kube.Workload{}
	for i := range s.Workloads["Job"] {
		w := &s.Workloads["Job"][i]
		o := w.Metadata.Controller()
		if outcome, _ := result(w); outcome == nil || o == nil || o.Kind != "CronJob" {
			continue
		}
		k := key{w.Metadata.Namespace, "CronJob", o.Name}
		if prev := out[k]; prev == nil || w.Metadata.Created.After(prev.Metadata.Created) {
			out[k] = w
		}
	}
	return out
}

// podList décrit les pods, les plus mal en point d'abord, et compte ceux qui sont prêts.
func podList(pods []*kube.Pod) (list []protocol.ClusterPod, count, ready int) {
	list = make([]protocol.ClusterPod, 0, len(pods))
	for _, p := range pods {
		pod := describePod(p)
		if pod.Ready {
			ready++
		}
		list = append(list, pod)
	}
	slices.SortFunc(list, func(a, b protocol.ClusterPod) int {
		if a.Ready != b.Ready {
			if b.Ready {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return list[:min(len(list), maxPods)], len(list), ready
}

// Raisons dont le message vient de Kubernetes seul. Les autres peuvent citer la commande du conteneur ou ce que
// l'application a écrit : leur message reste dans le cluster.
var safeMessages = map[string]bool{
	"ImagePullBackOff": true, "ErrImagePull": true, "InvalidImageName": true, "ErrImageNeverPull": true,
	"CreateContainerConfigError": true, "Unschedulable": true,
}

func describePod(p *kube.Pod) protocol.ClusterPod {
	out := protocol.ClusterPod{
		Name: p.Metadata.Name, Node: text(p.Spec.NodeName), Ready: p.Ready(), CreatedAt: p.Metadata.Created,
		Status: p.Status.Phase,
	}
	say := func(status, container, message string) {
		out.Status, out.Container = status, text(container)
		if safeMessages[status] {
			out.Message = text(shorten(message))
		}
	}
	if c := kube.Find(p.Status.Conditions, "PodScheduled"); c != nil && c.Status == "False" {
		say(cmp.Or(c.Reason, "Unschedulable"), "", c.Message)
	}
	statuses := slices.Concat(p.Status.InitContainers, p.Status.Containers)
	found := false
	for i := range statuses {
		c := &statuses[i]
		out.Restarts += c.Restarts
		var last *time.Time
		if t := c.Last.Terminated; t != nil {
			last = t.Finished
		}
		out.LastRestartAt = latest(out.LastRestartAt, last)
		if found {
			continue
		}
		switch t := c.State.Terminated; {
		case c.State.Waiting != nil && c.State.Waiting.Reason != "":
			// « PodInitializing » et « ContainerCreating » ne disent rien d'un conteneur précis.
			w := c.State.Waiting
			if w.Reason == "PodInitializing" || w.Reason == "ContainerCreating" {
				if out.Status == "Pending" {
					out.Status = w.Reason
				}
				continue
			}
			say(w.Reason, c.Name, w.Message)
			found = true
		case t != nil && looping(p, c, i < len(p.Status.InitContainers)):
			say("CrashLoopBackOff", c.Name, "")
			found = true
		case t != nil && t.ExitCode != 0:
			say(cmp.Or(t.Reason, "Error"), c.Name, "")
			found = true
		}
		if found {
			// L'arrêt précédent explique la boucle en cours, l'arrêt présent s'explique lui-même.
			end := c.State.Terminated
			if end == nil {
				end = c.Last.Terminated
			}
			if end != nil {
				out.LastExit, out.ExitCode = text(end.Reason), ptr(end.ExitCode)
			}
		}
	}
	switch {
	case p.Metadata.Deleted != nil:
		out.Status = "Terminating"
	case p.Status.Reason != "": // Evicted, NodeLost
		out.Status = p.Status.Reason
	case out.Status == "Running" && !out.Ready:
		out.Status = "NotReady"
	}
	return out
}

// looping reconnaît un conteneur arrêté qui a déjà été relancé et va l'être encore. Kubernetes ne le dit en boucle
// (CrashLoopBackOff) que par moments : le reste du temps, il montre le dernier arrêt, parfois plusieurs minutes de
// suite. Sans cela, l'état changerait à chaque lecture et une vraie boucle passerait pour une simple erreur.
func looping(p *kube.Pod, c *kube.ContainerStatus, starting bool) bool {
	if c.Restarts == 0 || p.Finished() {
		return false
	}
	// Un arrêt sans erreur est normal à l'initialisation ou dans une tâche, pas dans un service.
	return c.State.Terminated.ExitCode != 0 || (!starting && p.Spec.RestartPolicy == "Always")
}

func shorten(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxMessage {
		return string(r)
	}
	return string(r[:maxMessage-1]) + "…"
}

// Volumes construit la section volumes.
func Volumes(s *Snapshot) []protocol.ClusterVolume {
	users := map[[2]string][]protocol.WorkloadRef{}
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Finished() {
			continue
		}
		for _, v := range p.Spec.Volumes {
			if v.Claim == nil {
				continue
			}
			o := s.owner(p)
			at, ref := [2]string{p.Metadata.Namespace, v.Claim.Name}, protocol.WorkloadRef{Kind: o.kind, Name: o.name}
			if !slices.Contains(users[at], ref) {
				users[at] = append(users[at], ref)
			}
		}
	}
	out := make([]protocol.ClusterVolume, 0, len(s.Claims))
	for i := range s.Claims {
		c := &s.Claims[i]
		v := protocol.ClusterVolume{
			Namespace: c.Metadata.Namespace, Name: c.Metadata.Name, Phase: c.Status.Phase, Class: c.Spec.Class,
			Workloads: users[[2]string{c.Metadata.Namespace, c.Metadata.Name}],
		}
		slices.SortFunc(v.Workloads, func(a, b protocol.WorkloadRef) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
		})
		v.Workloads = append([]protocol.WorkloadRef{}, v.Workloads[:min(len(v.Workloads), maxVolumeWorkloads)]...)
		size, ok := c.Status.Capacity["storage"].Value()
		if !ok {
			size, ok = c.Spec.Resources.Requests["storage"].Value()
		}
		if ok {
			v.Size = ptr(uint64(size))
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b protocol.ClusterVolume) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// StableWorkloads ne garde que ce qui doit faire repartir la section : une tâche qui tourne chaque minute sans
// incident ne renvoie pas toute la liste à chaque passage.
func StableWorkloads(v any) any {
	list, ok := v.([]protocol.ClusterWorkload)
	if !ok {
		return v
	}
	list = slices.Clone(list)
	for i := range list {
		if list[i].Kind == "CronJob" && list[i].Run != nil {
			run := *list[i].Run
			run.Active, run.LastRunAt, run.LastSuccessAt = 0, nil, nil
			list[i].Run = &run
		}
	}
	return list
}
