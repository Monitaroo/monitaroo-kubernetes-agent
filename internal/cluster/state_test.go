package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

func snapshot(t *testing.T, f *fake) *Snapshot {
	t.Helper()
	s, err := Read(context.Background(), f.kube)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func workload(t *testing.T, s *Snapshot, kind, name string) protocol.ClusterWorkload {
	t.Helper()
	for _, w := range Workloads(s) {
		if w.Kind == kind && w.Name == name {
			return w
		}
	}
	t.Fatalf("%s %s absent de %s", kind, name, asJSON(t, Workloads(s)))
	return protocol.ClusterWorkload{}
}

const oomLoop = `"phase":"Running","conditions":[{"type":"Ready","status":"False"}],"containerStatuses":[{"name":"app","ready":false,"restartCount":3,
 "state":{"waiting":{"reason":"CrashLoopBackOff","message":"back-off restarting failed container ` + secret + `"}},
 "lastState":{"terminated":{"reason":"OOMKilled","exitCode":137,"finishedAt":"2026-12-29T09:55:00Z","message":"` + secret + `"}}}]`

func TestWorkloads(t *testing.T) {
	f := newFake(t)
	f.set("/api/v1/nodes", f.node("n1", true, kapsule))
	f.set("/apis/apps/v1/deployments", deployment("boutique-api", "3.2.5", 2, 2), deployment("paiements-worker", "2.8.1", 2, 0))
	f.set("/apis/apps/v1/statefulsets", `{"metadata":{"name":"mysql","namespace":"boutique"},"spec":{"template":{"spec":{"containers":[{"image":"mysql:8.4.6"},{"image":"mysql:8.4.6"}]}}},"status":{"readyReplicas":1,"updatedReplicas":1}}`)
	f.set("/apis/apps/v1/daemonsets", `{"metadata":{"name":"cilium","namespace":"kube-system","generation":2},"spec":{"template":{"spec":{"containers":[{"image":"cilium:1.20"}]}}},"status":{"observedGeneration":1,"desiredNumberScheduled":3,"numberReady":3,"updatedNumberScheduled":3}}`)
	f.set("/api/v1/pods",
		pod("boutique-api-7f9c-a", "ReplicaSet/boutique-api-7f9c", "n1", ""),
		pod("boutique-api-7f9c-b", "ReplicaSet/boutique-api-7f9c", "n1", `"phase":"Running","conditions":[{"type":"Ready","status":"False"}],"containerStatuses":[{"name":"app","state":{"running":{}}}]`),
		pod("boutique-api-7f9c-z", "ReplicaSet/boutique-api-7f9c", "n1", `"phase":"Failed","reason":"Evicted"`),
		pod("paiements-worker-5d8-a", "ReplicaSet/paiements-worker-5d8", "n1", oomLoop),
		pod("orphelin-9-a", "ReplicaSet/orphelin-9", "n1", ""),
		pod("pg-1", "Cluster/pg", "n1", ""), pod("pg-2", "Cluster/pg", "n1", ""),
		pod("essai", "", "n1", ""),
	)
	s := snapshot(t, f)

	api := workload(t, s, "Deployment", "boutique-api")
	if api.Desired != 2 || api.Ready != 2 || api.Updating || api.Stalled || api.Images[0] != "registry/boutique-api:3.2.5" || api.DeployedAt == nil {
		t.Errorf("boutique-api : %s", asJSON(t, api))
	}
	if *api.PodRequests.CPU != 0.5 || *api.PodRequests.Memory != 1<<30 || api.PodLimits.CPU != nil || *api.PodLimits.Memory != 2<<30 {
		t.Errorf("réservations : %s", asJSON(t, api))
	}
	// Le pod évincé a déjà son remplaçant. Celui qui n'est pas prêt passe devant.
	if api.PodsCount != 2 || api.Pods[0].Name != "boutique-api-7f9c-b" || api.Pods[0].Status != "NotReady" || api.Pods[1].Status != "Running" {
		t.Errorf("pods : %s", asJSON(t, api.Pods))
	}

	broken := workload(t, s, "Deployment", "paiements-worker").Pods[0]
	if broken.Status != "CrashLoopBackOff" || *broken.LastExit != "OOMKilled" || *broken.ExitCode != 137 || broken.Restarts != 3 ||
		*broken.Container != "app" || broken.LastRestartAt == nil || broken.Message != nil {
		t.Errorf("pod en boucle : %s", asJSON(t, broken))
	}
	if w := workload(t, s, "StatefulSet", "mysql"); w.Desired != 1 || w.Ready != 1 || len(w.Images) != 1 {
		t.Errorf("mysql : %s", asJSON(t, w))
	}
	if w := workload(t, s, "DaemonSet", "cilium"); w.Desired != 3 || !w.Updating {
		t.Errorf("cilium, dont la nouvelle version n'est pas encore prise en compte : %s", asJSON(t, w))
	}
	if w := workload(t, s, "Cluster", "pg"); w.Desired != 2 || w.Ready != 2 {
		t.Errorf("pods d'un opérateur : %s", asJSON(t, w))
	}
	workload(t, s, "ReplicaSet", "orphelin-9")
	workload(t, s, "Pod", "essai")

	if out := asJSON(t, []any{Nodes(s), Workloads(s), Volumes(s)}); strings.Contains(out, secret) {
		t.Fatalf("le secret est sorti du cluster : %s", out)
	}
}

func TestPodStatus(t *testing.T) {
	for _, tc := range []struct{ name, status, want, container, message string }{
		{"image introuvable", `"phase":"Pending","containerStatuses":[{"name":"app","state":{"waiting":{"reason":"ImagePullBackOff","message":"Back-off pulling image x:9"}}}]`, "ImagePullBackOff", "app", "Back-off pulling image x:9"},
		{"commande refusée", `"phase":"Running","containerStatuses":[{"name":"app","state":{"waiting":{"reason":"RunContainerError","message":"exec ` + secret + `"}}}]`, "RunContainerError", "app", ""},
		{"pas de place", `"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/3 nodes are available: 3 Insufficient cpu."}]`, "Unschedulable", "", "0/3 nodes are available: 3 Insufficient cpu."},
		{"démarrage", `"phase":"Pending","initContainerStatuses":[{"name":"init","state":{"running":{}}}],"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"PodInitializing"}}}]`, "PodInitializing", "", ""},
		{"initialisation en échec", `"phase":"Pending","initContainerStatuses":[{"name":"migrations","state":{"terminated":{"reason":"Error","exitCode":1,"message":"` + secret + `"}}}],"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"PodInitializing"}}}]`, "Error", "migrations", ""},
		{"boucle entre deux attentes", `"phase":"Running","containerStatuses":[{"name":"app","restartCount":5,"state":{"terminated":{"reason":"Error","exitCode":3,"message":"` + secret + `"}}}]`, "CrashLoopBackOff", "app", ""},
		{"service qui s'arrête sans erreur", `"phase":"Running","containerStatuses":[{"name":"app","restartCount":2,"state":{"terminated":{"reason":"Completed","exitCode":0}}}]`, "CrashLoopBackOff", "app", ""},
		{"premier arrêt", `"phase":"Running","containerStatuses":[{"name":"app","state":{"terminated":{"reason":"Error","exitCode":3}}}]`, "Error", "app", ""},
		{"initialisation réussie après une relance", `"phase":"Pending","initContainerStatuses":[{"name":"init","restartCount":1,"state":{"terminated":{"reason":"Completed","exitCode":0}}}],"containerStatuses":[{"name":"app","state":{"waiting":{"reason":"PodInitializing"}}}]`, "PodInitializing", "", ""},
		{"évincé", `"phase":"Failed","reason":"Evicted"`, "Evicted", "", ""},
		{"message trop long", `"phase":"Pending","containerStatuses":[{"name":"app","state":{"waiting":{"reason":"ErrImagePull","message":"` + strings.Repeat("é", 400) + `"}}}]`, "ErrImagePull", "app", strings.Repeat("é", 299) + "…"},
	} {
		var p kube.Pod
		if err := json.Unmarshal([]byte(pod("p", "", "n1", tc.status)), &p); err != nil {
			t.Fatal(tc.name, err)
		}
		got := describePod(&p)
		value := func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		}
		if got.Status != tc.want || value(got.Container) != tc.container || value(got.Message) != tc.message {
			t.Errorf("%s : %s", tc.name, asJSON(t, got))
		}
	}
}

func job(name, owner, created, condition string) string {
	owners := ""
	if owner != "" {
		owners = fmt.Sprintf(`,"ownerReferences":[{"kind":"CronJob","name":%q,"controller":true}]`, owner)
	}
	conditions := ""
	if condition != "" {
		kind, reason, _ := strings.Cut(condition, "/")
		conditions = fmt.Sprintf(`{"type":%q,"status":"True","reason":%q,"message":%q}`, kind, reason, secret)
	}
	active := 0
	if condition == "" {
		active = 1
	}
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"boutique","creationTimestamp":%q%s},"spec":{"template":{"spec":{"containers":[{"image":"app:1"}]}}},"status":{"active":%d,"conditions":[%s]}}`,
		name, created, owners, active, conditions)
}

func TestJobs(t *testing.T) {
	f := newFake(t)
	cron := func(last string) string {
		return fmt.Sprintf(`{"metadata":{"name":"sitemap","namespace":"boutique"},"spec":{"schedule":"* * * * *","jobTemplate":{"spec":{"template":{"spec":{"containers":[{"image":"app:3"}]}}}}},"status":{"active":[{}],"lastScheduleTime":%q}}`, last)
	}
	f.set("/apis/batch/v1/cronjobs", cron("2026-12-29T10:00:00Z"))
	f.set("/apis/batch/v1/jobs",
		job("sitemap-1", "sitemap", "2026-12-29T09:58:00Z", "Complete/"),
		job("sitemap-2", "sitemap", "2026-12-29T09:59:00Z", "Failed/BackoffLimitExceeded"),
		job("sitemap-3", "sitemap", "2026-12-29T10:00:00Z", ""),
		job("migration", "", "2026-12-29T08:00:00Z", "Complete/"),
		job("import", "", "2026-12-29T09:00:00Z", ""),
		job("reprise", "", "2026-12-29T09:00:00Z", "Failed/DeadlineExceeded"),
	)
	f.set("/api/v1/pods", pod("sitemap-3-x", "Job/sitemap-3", "n1", ""), pod("import-x", "Job/import", "n1", ""))
	s := snapshot(t, f)
	all := Workloads(s)
	if len(all) != 3 {
		t.Fatalf("attendu la tâche planifiée, le Job en cours et celui en échec : %s", asJSON(t, all))
	}
	run := workload(t, s, "CronJob", "sitemap").Run
	if *run.LastResult != "failed" || *run.FailedReason != "BackoffLimitExceeded" || run.Active != 1 || *run.Schedule != "* * * * *" {
		t.Errorf("tâche planifiée : %s", asJSON(t, run))
	}
	if w := workload(t, s, "Job", "import"); w.Run.LastResult != nil || w.PodsCount != 1 {
		t.Errorf("Job en cours : %s", asJSON(t, w))
	}
	if w := workload(t, s, "Job", "reprise"); *w.Run.FailedReason != "DeadlineExceeded" {
		t.Errorf("Job en échec : %s", asJSON(t, w))
	}

	// Une tâche qui repasse sans rien changer ne fait pas repartir la liste, un échec oui.
	before := asJSON(t, StableWorkloads(all))
	f.set("/apis/batch/v1/cronjobs", cron("2026-12-29T10:01:00Z"))
	if after := asJSON(t, StableWorkloads(Workloads(snapshot(t, f)))); after != before {
		t.Errorf("la liste repart à chaque passage :\n%s\n%s", before, after)
	}
	if all[0].Run == nil && all[1].Run == nil {
		t.Error("l'empreinte ne doit pas modifier ce qui part")
	}
	f.set("/apis/batch/v1/jobs", job("sitemap-2", "sitemap", "2026-12-29T09:59:00Z", "Complete/"))
	if after := asJSON(t, StableWorkloads(Workloads(snapshot(t, f)))); after == before {
		t.Error("un changement de résultat doit repartir")
	}
}

func TestNodesAndVolumes(t *testing.T) {
	f := newFake(t)
	f.set("/api/v1/nodes", f.node("n2", false, kapsule), f.node("n1", true, kapsule))
	f.set("/apis/apps/v1/statefulsets", `{"metadata":{"name":"mysql","namespace":"boutique"},"spec":{},"status":{}}`)
	f.set("/api/v1/pods",
		pod("mysql-0", "StatefulSet/mysql", "n1", ""), pod("cilium-a", "DaemonSet/cilium", "n1", ""),
		pod("fini", "Job/x", "n1", `"phase":"Succeeded"`), pod("en-attente", "", "", `"phase":"Pending"`))
	claim := `{"metadata":{"name":%q,"namespace":"boutique"},"spec":{"storageClassName":"scw-bssd","resources":{"requests":{"storage":"20Gi"}}},"status":{"phase":%q%s}}`
	f.set("/api/v1/persistentvolumeclaims",
		fmt.Sprintf(claim, "data-mysql-0", "Bound", `,"capacity":{"storage":"25Gi"}`), fmt.Sprintf(claim, "attend", "Pending", ""))
	s := snapshot(t, f)
	if s.Facts.UID != "uid-du-cluster" || s.Facts.Version != "1.36.8" || *s.Facts.Distribution != "kapsule" {
		t.Errorf("cluster : %s", asJSON(t, s.Facts))
	}
	nodes := Nodes(s)
	n1, n2 := nodes[0], nodes[1]
	if n1.Name != "n1" || !n1.Ready || *n1.Pool != "default" || *n1.InstanceType != "PRO2-XS" || n1.Version != "1.36.8" || n1.PodsAllocatable != 110 || n1.Reason != nil {
		t.Errorf("n1 : %s", asJSON(t, n1))
	}
	if *n1.Requested.CPU != 1 || *n1.DaemonSets.CPU != 0.5 || n1.Pods != 2 || *n1.Allocatable.Memory != 16<<30 {
		t.Errorf("réservations de n1 : %s", asJSON(t, n1))
	}
	if n2.Ready || *n2.Reason != "NodeStatusUnknown" || n2.ReadySince == nil || n2.Pods != 0 || *n2.Requested.CPU != 0 {
		t.Errorf("n2 : %s", asJSON(t, n2))
	}
	volumes := Volumes(s)
	if v := volumes[1]; v.Name != "data-mysql-0" || *v.Size != 25<<30 || len(v.Workloads) != 1 || v.Workloads[0].Name != "mysql" {
		t.Errorf("volume monté : %s", asJSON(t, volumes))
	}
	if v := volumes[0]; v.Phase != "Pending" || *v.Size != 20<<30 || v.Workloads == nil {
		t.Errorf("volume en attente : %s", asJSON(t, volumes))
	}
}

func TestRequested(t *testing.T) {
	one := func(cpu string) string {
		return fmt.Sprintf(`"resources":{"requests":{"cpu":%q},"limits":{"cpu":%q}}`, cpu, cpu)
	}
	for _, tc := range []struct {
		name, spec string
		cpu        float64
	}{
		{"somme des conteneurs", `{"containers":[{` + one("1") + `},{` + one("500m") + `}]}`, 1.5},
		{"initialisation plus gourmande", `{"containers":[{` + one("1") + `}],"initContainers":[{` + one("3") + `},{` + one("2") + `}]}`, 3},
		{"sidecar compté avec les conteneurs", `{"containers":[{` + one("1") + `}],"initContainers":[{"restartPolicy":"Always",` + one("500m") + `}]}`, 1.5},
		{"initialisation après un sidecar", `{"containers":[{` + one("1") + `}],"initContainers":[{"restartPolicy":"Always",` + one("500m") + `},{` + one("2") + `}]}`, 2.5},
		{"réservation du pod entier", `{"containers":[{` + one("1") + `}],` + one("4") + `}`, 4},
		{"surcoût du moteur", `{"containers":[{` + one("1") + `}],"overhead":{"cpu":"250m"}}`, 1.25},
		{"rien de réservé", `{"containers":[{}]}`, 0},
	} {
		var spec kube.PodSpec
		if err := json.Unmarshal([]byte(tc.spec), &spec); err != nil {
			t.Fatal(tc.name, err)
		}
		if got := requested(&spec); got.cpu != tc.cpu {
			t.Errorf("%s : %v, attendu %v", tc.name, got.cpu, tc.cpu)
		}
	}
	var spec kube.PodSpec
	_ = json.Unmarshal([]byte(`{"containers":[{`+one("1")+`},{}]}`), &spec)
	if limits(&spec).CPU != nil {
		t.Error("un conteneur sans limite : le pod n'en a pas")
	}
}

func TestDistribution(t *testing.T) {
	label := func(l string) []kube.Node {
		var n kube.Node
		n.Metadata.Labels = map[string]string{"kubernetes.io/os": "linux", l: "x"}
		return []kube.Node{n}
	}
	for _, tc := range []struct {
		version string
		nodes   []kube.Node
		want    string
	}{
		{"1.36.1+k3s1", nil, "k3s"}, {"1.36.1+rke2r1", nil, "rke2"}, {"1.36.8-eks-ab12", nil, "eks"}, {"1.36.8-gke.100", nil, "gke"},
		{"1.36.8", label("node.k8s.ovh/type"), "ovh"}, {"1.36.8", label("kubernetes.azure.com/cluster"), "aks"}, {"1.36.8", label("autre"), ""},
	} {
		got := ""
		if d := distribution(tc.version, tc.nodes); d != nil {
			got = *d
		}
		if got != tc.want {
			t.Errorf("%s : %q, attendu %q", tc.version, got, tc.want)
		}
	}
}

func TestStalledRollout(t *testing.T) {
	f := newFake(t)
	f.set("/apis/apps/v1/deployments", strings.Replace(deployment("api", "9", 2, 2), "NewReplicaSetAvailable", "ProgressDeadlineExceeded", 1))
	if w := workload(t, snapshot(t, f), "Deployment", "api"); !w.Stalled || w.DeployedAt != nil {
		t.Errorf("déploiement bloqué : %s", asJSON(t, w))
	}
}
