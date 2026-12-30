package cluster

import (
	"cmp"
	"slices"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// Step est l'intervalle entre deux mesures.
const Step = 5 * time.Minute

type counter struct {
	at    time.Time
	value uint64
}

// Meter retient les compteurs de la mesure précédente. Le kubelet compte le processeur depuis le démarrage :
// l'écart entre deux lectures donne la moyenne exacte des 5 minutes, sans rien relever entre les deux.
type Meter struct {
	nodes    map[string]counter
	pods     map[string]counter // par UID
	restarts map[string]int     // par UID
	at       time.Time
}

// Sample calcule la mesure datée de slot : la consommation depuis la mesure précédente, le reste à l'instant.
func (m *Meter) Sample(slot, now time.Time, s *Snapshot, read map[string]*kube.Summary) protocol.ClusterSample {
	out := protocol.ClusterSample{Time: slot, Volumes: []protocol.VolumeUsage{}}
	next := Meter{nodes: map[string]counter{}, pods: map[string]counter{}, restarts: map[string]int{}, at: now}

	var allocatable, total amounts
	ready := map[string]bool{}
	stats := map[string]*kube.PodStats{}
	volumes := map[[2]string]protocol.VolumeUsage{}
	for i := range s.Nodes {
		n := &s.Nodes[i]
		usage := protocol.NodeUsage{Name: n.Metadata.Name}
		if n.Ready() {
			allocatable = allocatable.plus(quantities(n.Status.Allocatable))
			ready[n.Metadata.Name] = true
		}
		if sum := read[n.Metadata.Name]; sum != nil {
			usage.CPU = rate(m.nodes, next.nodes, n.Metadata.Name, sum.Node.CPU, time.Time{}, m.at)
			usage.Memory = sum.Node.Memory.WorkingSet
			if fs := sum.Node.FS; fs.Capacity != nil && fs.Available != nil && *fs.Capacity >= *fs.Available {
				// Ce qui n'est plus disponible est pris : c'est ce que regarde Kubernetes pour évincer des pods.
				usage.DiskTotal, usage.DiskUsed = fs.Capacity, ptr(*fs.Capacity-*fs.Available)
			}
			for j := range sum.Pods {
				p := &sum.Pods[j]
				stats[p.Ref.UID] = p
				for _, v := range p.Volumes {
					if v.Claim == nil || v.Capacity == nil || v.Available == nil || *v.Capacity < *v.Available || *v.Capacity == 0 {
						continue
					}
					volumes[[2]string{v.Claim.Namespace, v.Claim.Name}] = protocol.VolumeUsage{
						Namespace: v.Claim.Namespace, Name: v.Claim.Name, Size: *v.Capacity, Used: *v.Capacity - *v.Available,
					}
				}
			}
		}
		out.Nodes = append(out.Nodes, usage)
	}

	type sum struct {
		cpu, memory           float64
		noCPU, noMemory       bool
		cpuKnown, memoryKnown bool
		restarts              int
	}
	sums := map[key]*sum{}
	for i := range s.Pods {
		p := &s.Pods[i]
		if p.Finished() {
			continue
		}
		out.Pods++
		if p.Ready() {
			out.PodsReady++
		}
		// Les pods d'un nœud tombé y restent inscrits : leur réservation ne prend rien sur les nœuds prêts.
		if ready[p.Spec.NodeName] {
			total = total.plus(requested(&p.Spec))
		}
		k := s.owner(p)
		u := sums[k]
		if u == nil {
			u = &sum{}
			sums[k] = u
		}
		uid, restarts := p.Metadata.UID, 0
		for _, c := range slices.Concat(p.Status.InitContainers, p.Status.Containers) {
			restarts += c.Restarts
		}
		next.restarts[uid] = restarts
		// Au tout premier passage, les redémarrages déjà comptés sont anciens. Ensuite, un pod inconnu est un pod neuf.
		if before, known := m.restarts[uid]; (known || !m.at.IsZero()) && restarts > before {
			u.restarts += restarts - before
		}
		if p.Spec.NodeName == "" || p.Status.Phase != "Running" {
			continue
		}
		if read[p.Spec.NodeName] == nil {
			u.noCPU, u.noMemory = true, true // une somme partielle ferait croire à une baisse
			continue
		}
		st := stats[uid]
		if st == nil { // démarré à l'instant, le kubelet ne l'a pas encore mesuré
			continue
		}
		if cpu := rate(m.pods, next.pods, uid, st.CPU, st.Started, m.at); cpu != nil {
			u.cpu, u.cpuKnown = u.cpu+*cpu, true
		}
		if st.Memory.WorkingSet != nil {
			u.memory, u.memoryKnown = u.memory+float64(*st.Memory.WorkingSet), true
		}
	}
	for k, u := range sums {
		w := protocol.WorkloadUsage{Namespace: k.namespace, Kind: k.kind, Name: k.name, Restarts: u.restarts}
		if u.cpuKnown && !u.noCPU {
			w.CPU = ptr(cores(u.cpu))
		}
		if u.memoryKnown && !u.noMemory {
			w.Memory = ptr(uint64(u.memory))
		}
		out.Workloads = append(out.Workloads, w)
	}
	for _, v := range volumes {
		out.Volumes = append(out.Volumes, v)
	}
	out.Allocatable, out.Requested = allocatable.out(), total.out()

	slices.SortFunc(out.Nodes, func(a, b protocol.NodeUsage) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(out.Workloads, func(a, b protocol.WorkloadUsage) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Kind, b.Kind))
	})
	slices.SortFunc(out.Volumes, func(a, b protocol.VolumeUsage) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	*m = next
	return out
}

// rate renvoie les cœurs consommés en moyenne depuis la mesure précédente, et retient le compteur pour la suivante.
//
//   - Compteur connu : l'écart entre les deux lectures.
//   - Démarré depuis la mesure précédente (started) : tout son compteur, rapporté à l'intervalle entier.
//   - Première mesure de l'agent, ou compteur reparti de zéro : le débit du moment donné par le kubelet.
func rate(before, next map[string]counter, id string, c kube.CPUStats, started, previous time.Time) *float64 {
	if c.Cumulative != nil {
		next[id] = counter{c.Time, *c.Cumulative}
		if b, ok := before[id]; ok && *c.Cumulative >= b.value {
			if elapsed := c.Time.Sub(b.at); elapsed > 0 {
				return ptr(cores(float64(*c.Cumulative-b.value) / float64(elapsed.Nanoseconds())))
			}
		} else if !ok && !previous.IsZero() && started.After(previous) && c.Time.After(previous) {
			return ptr(cores(float64(*c.Cumulative) / float64(c.Time.Sub(previous).Nanoseconds())))
		}
	}
	if c.NanoCores != nil {
		return ptr(cores(float64(*c.NanoCores) / 1e9))
	}
	return nil
}
