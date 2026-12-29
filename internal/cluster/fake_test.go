package cluster

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// secret ne doit jamais apparaître dans un rapport : le faux cluster en met partout où une application peut en laisser.
const secret = "mot-de-passe-tres-secret"

var start = time.Date(2026, 12, 29, 10, 0, 20, 0, time.UTC)

// fake est un faux cluster : l'API de Kubernetes et le kubelet de ses nœuds répondent à la même adresse.
type fake struct {
	mu      sync.Mutex
	lists   map[string][]string
	status  map[string]int // code forcé, par chemin
	summary string
	reads   map[string]int
	srv     *httptest.Server
	kube    *kube.Client
}

func newFake(t *testing.T) *fake {
	t.Helper()
	f := &fake{lists: map[string][]string{}, status: map[string]int{}, reads: map[string]int{}, summary: `{"node":{},"pods":[]}`}
	f.srv = httptest.NewTLSServer(f)
	t.Cleanup(f.srv.Close)
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	dir := t.TempDir()
	token, ca := filepath.Join(dir, "token"), filepath.Join(dir, "ca")
	if err := os.WriteFile(token, []byte("jeton"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := kube.New(kube.Options{Server: f.srv.URL, TokenFile: token, CAFile: ca})
	if err != nil {
		t.Fatal(err)
	}
	f.kube = c
	return f
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[r.URL.Path]++
	if r.Method != http.MethodGet {
		panic("l'agent ne doit faire que des GET, pas " + r.Method)
	}
	if code := f.status[r.URL.Path]; code != 0 {
		w.WriteHeader(code)
		return
	}
	switch r.URL.Path {
	case "/api/v1/namespaces/kube-system":
		fmt.Fprint(w, `{"metadata":{"name":"kube-system","uid":"uid-du-cluster"}}`)
	case "/version":
		fmt.Fprint(w, `{"gitVersion":"v1.36.8"}`)
	case "/stats/summary":
		fmt.Fprint(w, f.summary)
	default:
		fmt.Fprintf(w, `{"kind":"List","metadata":{},"items":[%s]}`, strings.Join(f.lists[r.URL.Path], ","))
	}
}

func (f *fake) set(path string, items ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists[path] = items
}

func (f *fake) fail(path string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[path] = code
}

func (f *fake) usage(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summary = s
}

// node décrit un nœud de 4 cœurs et 16 Go, joignable à l'adresse du faux cluster.
func (f *fake) node(name string, ready bool, labels string) string {
	host, port, _ := strings.Cut(f.srv.Listener.Addr().String(), ":")
	state, reason := "True", "KubeletReady"
	if !ready {
		state, reason = "Unknown", "NodeStatusUnknown"
	}
	return fmt.Sprintf(`{"metadata":{"name":%q,"labels":{%s},"creationTimestamp":"2026-12-01T00:00:00Z"},
	 "spec":{"providerID":"scaleway://instance/fr-par-2/abc"},
	 "status":{"allocatable":{"cpu":"4","memory":"16Gi","pods":"110"},
	  "conditions":[{"type":"DiskPressure","status":"False"},{"type":"Ready","status":%q,"reason":%q,"lastTransitionTime":"2026-12-29T09:46:00Z"}],
	  "addresses":[{"type":"InternalIP","address":%q}],"daemonEndpoints":{"kubeletEndpoint":{"Port":%s}},
	  "nodeInfo":{"kubeletVersion":"v1.36.8","osImage":"Ubuntu 26.04 LTS","kernelVersion":"7.0.0-48","architecture":"amd64"}}}`,
		name, labels, state, reason, host, port)
}

const kapsule = `"k8s.scaleway.com/pool-name":"default","node.kubernetes.io/instance-type":"PRO2-XS","topology.kubernetes.io/zone":"fr-par-2"`

// pod décrit un pod en marche. extra remplace son état.
func pod(name, owner, node, status string) string {
	kind, ownerName, _ := strings.Cut(owner, "/")
	owners, labels := "", ""
	if kind != "" {
		owners = fmt.Sprintf(`,"ownerReferences":[{"kind":%q,"name":%q,"controller":true}]`, kind, ownerName)
	}
	if kind == "ReplicaSet" {
		labels = fmt.Sprintf(`"pod-template-hash":%q`, ownerName[strings.LastIndex(ownerName, "-")+1:])
	}
	if status == "" {
		status = `"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"app","ready":true,"restartCount":0,"state":{"running":{}}}]`
	}
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"boutique","uid":"uid-%s","creationTimestamp":"2026-12-29T09:00:00Z","labels":{%s}%s,
	 "annotations":{"note":%q}},
	 "spec":{"nodeName":%q,"restartPolicy":"Always","containers":[{"name":"app","image":"registry/app:3.2.5","command":["run",%q],"env":[{"name":"DB_PASSWORD","value":%q}],
	  "resources":{"requests":{"cpu":"500m","memory":"1Gi"},"limits":{"memory":"2Gi"}}}],
	  "volumes":[{"persistentVolumeClaim":{"claimName":"data-%s"}}]},
	 "status":{%s}}`, name, name, labels, owners, secret, node, secret, secret, name, status)
}

func deployment(name, tag string, desired, ready int) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":"boutique","generation":3},
	 "spec":{"replicas":%d,"template":{"spec":{"containers":[{"name":"app","image":"registry/%s:%s","env":[{"name":"K","value":%q}],
	  "resources":{"requests":{"cpu":"500m","memory":"1Gi"},"limits":{"memory":"2Gi"}}}]}}},
	 "status":{"observedGeneration":3,"replicas":%d,"updatedReplicas":%d,"readyReplicas":%d,
	  "conditions":[{"type":"Progressing","status":"True","reason":"NewReplicaSetAvailable","lastUpdateTime":"2026-12-28T17:40:00Z"}]}}`,
		name, desired, name, tag, secret, desired, desired, ready)
}

// monitaroo est une fausse API qui retient ce qu'elle reçoit.
type monitaroo struct {
	register, report int
	err              error
	enrolled         []protocol.ClusterRegister
	reports          []protocol.ClusterReport
	tokens           []string
}

func (m *monitaroo) ClusterRegister(_ context.Context, team string, r protocol.ClusterRegister) (int, *protocol.ClusterRegisterResponse, error) {
	m.enrolled = append(m.enrolled, r)
	if m.err != nil {
		return 0, nil, m.err
	}
	if m.register != http.StatusCreated {
		return m.register, nil, nil
	}
	resp := &protocol.ClusterRegisterResponse{}
	resp.Cluster.Name, resp.Team.Name = "Boutique", "Acme"
	return m.register, resp, nil
}

func (m *monitaroo) ClusterReport(_ context.Context, token string, r protocol.ClusterReport) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	m.tokens = append(m.tokens, token)
	m.reports = append(m.reports, r)
	return m.report, nil
}

func (m *monitaroo) last(t *testing.T) protocol.ClusterReport {
	t.Helper()
	if len(m.reports) == 0 {
		t.Fatal("aucun rapport reçu")
	}
	return m.reports[len(m.reports)-1]
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
