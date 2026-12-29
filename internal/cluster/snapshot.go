// Package cluster suit un cluster Kubernetes : son état chaque minute, sa consommation toutes les 5 minutes.
package cluster

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// Snapshot est une lecture complète de l'API de Kubernetes.
type Snapshot struct {
	Facts     protocol.ClusterFacts
	Nodes     []kube.Node
	Pods      []kube.Pod
	Workloads map[string][]kube.Workload // par genre
	Claims    []kube.Claim

	index map[key]*kube.Workload
}

// key désigne un workload.
type key struct{ namespace, kind, name string }

// Genres de workloads et leur adresse dans l'API.
var workloadPaths = []struct{ kind, path string }{
	{"Deployment", "/apis/apps/v1/deployments"},
	{"StatefulSet", "/apis/apps/v1/statefulsets"},
	{"DaemonSet", "/apis/apps/v1/daemonsets"},
	{"CronJob", "/apis/batch/v1/cronjobs"},
	{"Job", "/apis/batch/v1/jobs"},
}

// Facts identifie le cluster. L'agent en a besoin pour s'inscrire.
func Facts(ctx context.Context, c *kube.Client) (protocol.ClusterFacts, error) {
	var ns struct {
		Metadata kube.Meta `json:"metadata"`
	}
	if err := c.Get(ctx, "/api/v1/namespaces/kube-system", &ns); err != nil {
		return protocol.ClusterFacts{}, err
	}
	var version struct {
		Git string `json:"gitVersion"`
	}
	if err := c.Get(ctx, "/version", &version); err != nil {
		return protocol.ClusterFacts{}, err
	}
	return protocol.ClusterFacts{UID: ns.Metadata.UID, Version: strings.TrimPrefix(version.Git, "v")}, nil
}

// Read lit tout l'état. Une seule lecture en échec fait échouer l'ensemble : une liste manquante ne doit
// jamais passer pour une liste vide, donc pour des workloads disparus.
func Read(ctx context.Context, c *kube.Client) (*Snapshot, error) {
	facts, err := Facts(ctx, c)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{Facts: facts, Workloads: map[string][]kube.Workload{}}
	if s.Nodes, err = kube.List[kube.Node](ctx, c, "/api/v1/nodes"); err != nil {
		return nil, err
	}
	if s.Pods, err = kube.List[kube.Pod](ctx, c, "/api/v1/pods"); err != nil {
		return nil, err
	}
	for _, w := range workloadPaths {
		if s.Workloads[w.kind], err = kube.List[kube.Workload](ctx, c, w.path); err != nil {
			return nil, err
		}
	}
	if s.Claims, err = kube.List[kube.Claim](ctx, c, "/api/v1/persistentvolumeclaims"); err != nil {
		return nil, err
	}
	s.Facts.Distribution = distribution(facts.Version, s.Nodes)
	return s, nil
}

func (s *Snapshot) find(k key) *kube.Workload {
	if s.index == nil {
		s.index = map[key]*kube.Workload{}
		for kind, list := range s.Workloads {
			for i := range list {
				s.index[key{list[i].Metadata.Namespace, kind, list[i].Metadata.Name}] = &list[i]
			}
		}
	}
	return s.index[k]
}

// owner renvoie le workload auquel un pod appartient, en remontant du ReplicaSet au Deployment et du Job au CronJob.
func (s *Snapshot) owner(p *kube.Pod) key {
	ns, o := p.Metadata.Namespace, p.Metadata.Controller()
	if o == nil || o.Kind == "Node" { // pod seul, ou pod statique du nœud
		return key{ns, "Pod", p.Metadata.Name}
	}
	switch o.Kind {
	case "ReplicaSet":
		// Le nom du ReplicaSet est celui du Deployment suivi de l'empreinte du modèle : pas besoin de les lister.
		if name, ok := strings.CutSuffix(o.Name, "-"+p.Metadata.Labels.TemplateHash); ok {
			if k := (key{ns, "Deployment", name}); s.find(k) != nil {
				return k
			}
		}
	case "Job":
		if job := s.find(key{ns, "Job", o.Name}); job != nil {
			if parent := job.Metadata.Controller(); parent != nil && parent.Kind == "CronJob" {
				return key{ns, "CronJob", parent.Name}
			}
		}
	}
	return key{ns, o.Kind, o.Name}
}

// distribution reconnaît l'offre Kubernetes à ses étiquettes, puis à sa version ou à l'identifiant des machines.
func distribution(version string, nodes []kube.Node) *string {
	found := ""
	switch {
	case strings.Contains(version, "+k3s"):
		found = "k3s"
	case strings.Contains(version, "+rke2"):
		found = "rke2"
	case strings.Contains(version, "-eks-"):
		found = "eks"
	case strings.Contains(version, "-gke."):
		found = "gke"
	}
	for i := 0; found == "" && i < len(nodes); i++ {
		for label := range nodes[i].Metadata.Labels {
			for prefix, name := range map[string]string{
				"k8s.scaleway.com/": "kapsule", "node.k8s.ovh/": "ovh", "kubernetes.azure.com/": "aks",
				"doks.digitalocean.com/": "digitalocean", "node.openshift.io/": "openshift",
			} {
				if strings.HasPrefix(label, prefix) {
					found = name
				}
			}
		}
	}
	if found == "" {
		return nil
	}
	return &found
}

// Summaries lit la consommation des nœuds prêts, quelques-uns à la fois. Un nœud muet n'empêche pas les autres.
func Summaries(ctx context.Context, c *kube.Client, nodes []kube.Node) (map[string]*kube.Summary, []protocol.KubeletFailure) {
	const together = 4
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		slots  = make(chan struct{}, together)
		read   = map[string]*kube.Summary{}
		failed = []protocol.KubeletFailure{}
	)
	for i := range nodes {
		if !nodes[i].Ready() {
			continue
		}
		wg.Add(1)
		go func(n *kube.Node) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			s, err := c.Summary(ctx, n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, protocol.KubeletFailure{Node: n.Metadata.Name, Reason: kube.Reason(err)})
				return
			}
			read[n.Metadata.Name] = s
		}(&nodes[i])
	}
	wg.Wait()
	// Un ordre stable : la section agent ne repart pas parce que les nœuds ont répondu dans un autre ordre.
	slices.SortFunc(failed, func(a, b protocol.KubeletFailure) int { return cmp.Compare(a.Node, b.Node) })
	return read, failed
}

func ptr[T any](v T) *T { return &v }

// text renvoie nil pour une chaîne vide : une valeur inconnue vaut null, jamais "".
func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func latest(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.After(*a)) {
		return b
	}
	return a
}
