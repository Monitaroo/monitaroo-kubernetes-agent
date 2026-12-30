package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// usageAt donne la réponse du kubelet : compteurs de processeur en secondes, au nœud et au pod.
func usageAt(at time.Time, node, pod float64) string {
	stamp := at.Format(time.RFC3339)
	return fmt.Sprintf(`{"node":{"cpu":{"time":%q,"usageNanoCores":900000000,"usageCoreNanoSeconds":%.0f},"memory":{"workingSetBytes":4000},
	  "fs":{"capacityBytes":1000,"availableBytes":300,"usedBytes":600}},
	 "pods":[{"podRef":{"name":"api-7f9c-a","namespace":"boutique","uid":"uid-api-7f9c-a"},"startTime":"2026-12-29T09:00:00Z",
	  "cpu":{"time":%q,"usageNanoCores":200000000,"usageCoreNanoSeconds":%.0f},"memory":{"workingSetBytes":500},
	  "volume":[{"name":"data","capacityBytes":2000,"availableBytes":180,"usedBytes":1800,"pvcRef":{"name":"data-api","namespace":"boutique"}},{"name":"cache","capacityBytes":9}]}]}`,
		stamp, node*1e9, stamp, pod*1e9)
}

type world struct {
	*fake
	api   *monitaroo
	agent *Agent
	now   time.Time
	logs  bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{fake: newFake(t), api: &monitaroo{register: 201, report: 202}, now: start}
	w.set("/api/v1/nodes", w.node("n1", true, kapsule))
	w.set("/apis/apps/v1/deployments", deployment("api", "1.0", 1, 1))
	w.set("/api/v1/pods", pod("api-7f9c-a", "ReplicaSet/api-7f9c", "n1", ""))
	w.usage(usageAt(start, 1000, 100))
	w.agent = &Agent{
		Kube: w.kube, API: w.api, TeamToken: "mtt_test", Version: "9.9.9", Name: "Boutique", ProjectID: 12, Environment: "production",
		Log: log.New(&w.logs, "", 0), Now: func() time.Time { return w.now },
		Wait: func(context.Context, time.Duration) bool { return false },
	}
	return w
}

// step avance l'horloge, change la consommation et fait un tour.
func (w *world) step(d time.Duration, node, pod float64) {
	w.now = w.now.Add(d)
	w.usage(usageAt(w.now, node, pod))
	w.agent.Cycle(context.Background())
}

func TestToken(t *testing.T) {
	a := Token("mtt_equipe", "uid-1")
	if !regexp.MustCompile(`^mta_[A-Za-z0-9_-]{43}$`).MatchString(a) || a != Token("mtt_equipe", "uid-1") {
		t.Errorf("jeton : %s", a)
	}
	if a == Token("mtt_equipe", "uid-2") || a == Token("mtt_autre", "uid-1") {
		t.Error("deux clusters ou deux équipes ne doivent pas partager un jeton")
	}
}

func TestFirstReport(t *testing.T) {
	w := newWorld(t)
	if err := w.agent.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := w.api.enrolled[0]
	if e.Facts.UID != "uid-du-cluster" || e.Name != "Boutique" || e.ProjectID != 12 || e.AgentToken != Token("mtt_test", "uid-du-cluster") {
		t.Errorf("inscription : %s", asJSON(t, e))
	}
	r := w.api.last(t)
	if w.api.tokens[0] != e.AgentToken || len(r.State) != 5 || len(r.Samples) != 1 {
		t.Fatalf("premier rapport : %s", asJSON(t, r))
	}
	s := r.Samples[0]
	// Première mesure : le débit du moment, faute de lecture précédente.
	if !s.Time.Equal(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)) || *s.Nodes[0].CPU != 0.9 || *s.Nodes[0].DiskUsed != 700 || *s.Nodes[0].DiskTotal != 1000 {
		t.Errorf("mesure : %s", asJSON(t, s))
	}
	if u := s.Workloads[0]; u.Kind != "Deployment" || *u.CPU != 0.2 || *u.Memory != 500 {
		t.Errorf("workload : %s", asJSON(t, u))
	}
	if v := s.Volumes; len(v) != 1 || v[0].Used != 1820 || v[0].Size != 2000 {
		t.Errorf("volumes : %s", asJSON(t, v))
	}
	if *s.Requested.CPU != 0.5 || *s.Allocatable.CPU != 4 || s.Pods != 1 || s.PodsReady != 1 {
		t.Errorf("cluster : %s", asJSON(t, s))
	}
	if out := asJSON(t, w.api.reports); strings.Contains(out, secret) || strings.Contains(out, "mtt_test") {
		t.Fatalf("un secret est parti : %s", out)
	}
}

func TestRhythm(t *testing.T) {
	w := newWorld(t)
	w.agent.token = "mta_x"
	w.step(0, 1000, 100)
	// Rien ne change : aucun envoi pendant 4 minutes, et les nœuds ne sont pas relus.
	for range 4 {
		w.step(time.Minute, 1010, 101)
	}
	if len(w.api.reports) != 1 || w.reads["/stats/summary"] != 1 || w.reads["/api/v1/pods"] != 5 {
		t.Fatalf("%d rapports, lectures : %v", len(w.api.reports), w.reads)
	}
	// Cinq minutes plus tard, la moyenne exacte : 600 s de processeur en 300 s font 2 cœurs.
	w.step(time.Minute, 1600, 130)
	r := w.api.last(t)
	if len(w.api.reports) != 2 || len(r.Samples) != 1 || *r.Samples[0].Nodes[0].CPU != 2 || *r.Samples[0].Workloads[0].CPU != 0.1 {
		t.Fatalf("deuxième mesure : %s", asJSON(t, r))
	}
	if len(r.State) != 1 || r.State["agent"] == nil {
		t.Errorf("seule la section agent doit accompagner la mesure : %s", asJSON(t, r.State))
	}
	// Une panne part à la minute suivante, sans attendre la prochaine mesure.
	w.set("/apis/apps/v1/deployments", deployment("api", "1.0", 1, 0))
	w.step(time.Minute, 1700, 140)
	r = w.api.last(t)
	if len(w.api.reports) != 3 || len(r.Samples) != 0 || r.State["workloads"] == nil || r.State["nodes"] != nil {
		t.Errorf("panne : %s", asJSON(t, r))
	}
	// Tout repart au bout d'une heure.
	w.step(time.Hour, 9000, 200)
	if r = w.api.last(t); len(r.State) != 5 {
		t.Errorf("renvoi horaire : %s", asJSON(t, r.State))
	}
}

func TestRestartsAndNewPods(t *testing.T) {
	w := newWorld(t)
	restarted := func(n int) string {
		return pod("api-7f9c-a", "ReplicaSet/api-7f9c", "n1", fmt.Sprintf(`"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"containerStatuses":[{"name":"app","restartCount":%d,"state":{"running":{}}}]`, n))
	}
	w.set("/api/v1/pods", restarted(40))
	w.step(0, 1000, 100)
	if got := w.api.last(t).Samples[0].Workloads[0].Restarts; got != 0 {
		t.Errorf("les redémarrages d'avant l'agent ne comptent pas : %d", got)
	}
	w.set("/api/v1/pods", restarted(43))
	// Le compteur repart de zéro avec le conteneur : débit du moment, jamais une valeur négative.
	w.step(Step, 1300, 5)
	if u := w.api.last(t).Samples[0].Workloads[0]; u.Restarts != 3 || *u.CPU != 0.2 {
		t.Errorf("après redémarrage : %s", asJSON(t, u))
	}
	// Un pod démarré depuis la mesure précédente : tout son compteur, rapporté aux 5 minutes.
	w.set("/api/v1/pods", strings.ReplaceAll(restarted(1), "api-7f9c-a", "api-7f9c-b"))
	w.now = w.now.Add(Step)
	fresh := strings.ReplaceAll(usageAt(w.now, 1600, 30), "api-7f9c-a", "api-7f9c-b")
	w.usage(strings.ReplaceAll(fresh, "2026-12-29T09:00:00Z", w.now.Add(-time.Minute).Format(time.RFC3339)))
	w.agent.Cycle(context.Background())
	if u := w.api.last(t).Samples[0].Workloads[0]; *u.CPU != 0.1 || u.Restarts != 1 {
		t.Errorf("pod neuf : %s", asJSON(t, u))
	}
}

func TestUnreadableKubelet(t *testing.T) {
	w := newWorld(t)
	w.set("/api/v1/nodes", w.node("n1", true, ""), w.node("n2", false, ""))
	w.set("/api/v1/pods", pod("api-7f9c-a", "ReplicaSet/api-7f9c", "n1", ""), pod("api-7f9c-b", "ReplicaSet/api-7f9c", "n2", ""))
	w.fail("/stats/summary", http.StatusForbidden)
	w.step(0, 0, 0)
	r := w.api.last(t)
	if got := asJSON(t, r.State["agent"]); got != `{"api":"ok","kubelets_read":0,"kubelets_failed":[{"node":"n1","reason":"forbidden"}]}` {
		t.Errorf("section agent : %s", got)
	}
	s := r.Samples[0]
	if s.Nodes[0].CPU != nil || s.Nodes[1].Memory != nil || s.Workloads[0].CPU != nil || *s.Requested.CPU != 0.5 {
		t.Errorf("une valeur inconnue doit valoir null : %s", asJSON(t, s))
	}
	if *s.Allocatable.CPU != 4 || s.Pods != 2 {
		t.Errorf("la place et les réservations sont celles des nœuds prêts : %s", asJSON(t, s))
	}
	if !strings.Contains(w.logs.String(), "nodes/stats permission is missing") {
		t.Errorf("journal : %s", w.logs.String())
	}
}

func TestUnreadableAPI(t *testing.T) {
	w := newWorld(t)
	w.step(0, 1000, 100)
	// Une seule liste refusée : rien ne doit laisser croire que les workloads ont disparu.
	w.fail("/apis/apps/v1/statefulsets", http.StatusForbidden)
	w.step(time.Minute, 1000, 100)
	r := w.api.last(t)
	if len(r.Samples) != 0 || len(r.State) != 1 || !strings.Contains(asJSON(t, r.State["agent"]), `"api":"forbidden"`) {
		t.Fatalf("rapport : %s", asJSON(t, r))
	}
	// Le cluster continue de donner signe de vie, à chaque mesure manquée.
	sent := len(w.api.reports)
	for range 10 {
		w.step(time.Minute, 1000, 100)
	}
	if got := len(w.api.reports) - sent; got != 2 {
		t.Errorf("%d signes de vie en 10 minutes, attendu 2", got)
	}
	w.fail("/apis/apps/v1/statefulsets", 0)
	w.step(time.Minute, 1000, 100)
	if r = w.api.last(t); !strings.Contains(asJSON(t, r.State["agent"]), `"api":"ok","kubelets_read":1`) || len(r.Samples) != 1 {
		t.Errorf("retour : %s", asJSON(t, r))
	}
	if n := strings.Count(w.logs.String(), "a permission is missing"); n != 1 || !strings.Contains(w.logs.String(), "readable again") {
		t.Errorf("journal : %s", w.logs.String())
	}
}

func TestMonitarooAnswers(t *testing.T) {
	w := newWorld(t)
	w.api.err = errors.New("connexion refusée")
	w.step(0, 1000, 100)
	for i := range 30 {
		w.step(Step, 1000+float64(i), 100)
	}
	w.api.err = nil
	w.step(Step, 2000, 100)
	r := w.api.last(t)
	if len(r.Samples) != MaxBuffer || len(r.State) != 5 {
		t.Fatalf("%d mesures gardées, attendu %d, et %d sections", len(r.Samples), MaxBuffer, len(r.State))
	}
	w.step(Step, 2100, 100)
	if r = w.api.last(t); len(r.Samples) != 1 {
		t.Errorf("les mesures acceptées ne repartent pas : %d", len(r.Samples))
	}

	for _, tc := range []struct {
		status int
		pause  time.Duration
		kept   int
	}{
		{http.StatusInternalServerError, 0, 2},
		{http.StatusUnprocessableEntity, 0, 1},
		{http.StatusUnauthorized, 15 * time.Minute, 2},
		{http.StatusUpgradeRequired, time.Hour, 2},
	} {
		w := newWorld(t)
		w.api.report = tc.status
		w.step(0, 1000, 100)
		w.api.report = 202
		sent := len(w.api.reports)
		if tc.pause > 0 {
			w.step(tc.pause-time.Minute, 1000, 100)
			if len(w.api.reports) != sent {
				t.Errorf("HTTP %d : l'agent n'a pas attendu", tc.status)
			}
			w.agent.buffer = w.agent.buffer[:1]
		}
		w.step(Step, 1000, 100)
		if got := len(w.api.last(t).Samples); got != tc.kept {
			t.Errorf("HTTP %d : %d mesures ensuite, attendu %d", tc.status, got, tc.kept)
		}
	}
}

func TestEnroll(t *testing.T) {
	for _, tc := range []struct {
		name             string
		register, report int
		fatal, reported  bool
	}{
		{"jeton refusé", 401, 401, true, true},
		{"jeton d'équipe renouvelé, cluster déjà inscrit", 401, 202, false, true},
		{"projet inconnu", 422, 202, true, false},
		{"cluster d'une autre équipe", 409, 202, true, false},
	} {
		w := newWorld(t)
		w.api.register, w.api.report = tc.register, tc.report
		err := w.agent.Run(context.Background())
		var fatal *FatalError
		if errors.As(err, &fatal) != tc.fatal || (len(w.api.reports) > 0) != tc.reported {
			t.Errorf("%s : %v, %d rapports", tc.name, err, len(w.api.reports))
		}
	}

	// Un échec passager : l'agent réessaie, de moins en moins souvent.
	w := newWorld(t)
	w.api.register = 503
	w.fail("/version", 500)
	var waits []time.Duration
	w.agent.Wait = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		switch len(waits) {
		case 1:
			w.fail("/version", 0)
		case 3:
			w.api.register = 201
		}
		return len(waits) < 4
	}
	if err := w.agent.Run(context.Background()); err != nil || len(w.api.enrolled) != 3 || len(w.api.reports) != 1 {
		t.Fatalf("%v, %d inscriptions, %d rapports, journal : %s", err, len(w.api.enrolled), len(w.api.reports), w.logs.String())
	}
	if waits[0] != 5*time.Second || waits[1] != 10*time.Second || waits[2] != 20*time.Second {
		t.Errorf("attentes : %v", waits)
	}
}

func TestCollect(t *testing.T) {
	w := newWorld(t)
	w.agent.Wait = func(_ context.Context, d time.Duration) bool {
		w.now = w.now.Add(d)
		w.usage(usageAt(w.now, 1010, 101))
		return true
	}
	r, err := w.agent.Collect(context.Background(), 10*time.Second)
	if err != nil || len(r.State) != 5 || len(r.Samples) != 1 || *r.Samples[0].Nodes[0].CPU != 1 {
		t.Fatalf("%v %s", err, asJSON(t, r))
	}
	if len(w.api.reports) != 0 {
		t.Error("collect ne doit rien envoyer")
	}
	w.fail("/api/v1/pods", 403)
	if _, err := w.agent.Collect(context.Background(), 0); err == nil {
		t.Error("collect doit échouer si le cluster est illisible")
	}
}

func TestSendSchedule(t *testing.T) {
	seen := map[time.Duration]bool{}
	for _, token := range []string{"mta_a", "mta_b", "mta_c", "mta_d", "mta_e", "mta_f"} {
		o := sendOffset(token)
		if o < 5*time.Second || o > 50*time.Second || o != sendOffset(token) {
			t.Fatalf("décalage de %s : %v", token, o)
		}
		seen[o] = true
	}
	if len(seen) < 3 {
		t.Error("les décalages doivent se répartir")
	}
	now := time.Date(2026, 12, 29, 12, 0, 20, 0, time.UTC)
	if got := untilNextSend(now, 30*time.Second); got != 10*time.Second {
		t.Errorf("prochain envoi : %v", got)
	}
	if got := untilNextSend(now, 10*time.Second); got != 50*time.Second {
		t.Errorf("décalage déjà passé dans la minute : %v", got)
	}
}
