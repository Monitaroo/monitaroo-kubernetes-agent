package kube

import (
	"context"
	"encoding/pem"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestQuantity(t *testing.T) {
	for in, want := range map[string]float64{
		"250m": 0.25, "2": 2, "1.5": 1.5, "512Mi": 512 << 20, "20Gi": 20 << 30, "128M": 128e6, "1k": 1000,
		"1e3": 1000, "2E3": 2000, "1E": 1e18, "100n": 1e-7, "7u": 7e-6, "0": 0,
	} {
		got, ok := Quantity(in).Value()
		if !ok || math.Abs(got-want) > want*1e-9 {
			t.Errorf("%s = %v (%v), attendu %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "Mi", "12Zi", "abc"} {
		if v, ok := Quantity(in).Value(); ok {
			t.Errorf("%q accepté : %v", in, v)
		}
	}
}

func TestDecodeItems(t *testing.T) {
	type thing struct {
		Name string `json:"name"`
	}
	got, err := decodeItems[thing](strings.NewReader(`{"kind":"List","metadata":{"a":[1,{"b":2}]},"items":[{"name":"x"},{"name":"y","ignoré":{}}]}`))
	if err != nil || len(got) != 2 || got[1].Name != "y" {
		t.Fatalf("%v %v", got, err)
	}
	for _, empty := range []string{`{"items":[]}`, `{"items":null}`} {
		if got, err := decodeItems[thing](strings.NewReader(empty)); err != nil || got == nil || len(got) != 0 {
			t.Errorf("%s : %v %v", empty, got, err)
		}
	}
	// Une réponse coupée ou d'une autre forme n'est jamais une liste vide.
	for _, bad := range []string{``, `[]`, `{"kind":"Status"}`, `{"items":[{"name":"x"}`, `{"items":[{"name":"x"}]`, `{"items":{}}`} {
		if got, err := decodeItems[thing](strings.NewReader(bad)); err == nil {
			t.Errorf("%q accepté : %v", bad, got)
		}
	}
}

func files(t *testing.T, srv *httptest.Server) (token, ca string) {
	t.Helper()
	dir := t.TempDir()
	token, ca = filepath.Join(dir, "token"), filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(token, []byte("jeton-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	return token, ca
}

func node(t *testing.T, srv *httptest.Server) *Node {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{}
	n.Status.Addresses = append(n.Status.Addresses,
		struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		}{"Hostname", "noeud"},
		struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		}{"InternalIP", host})
	n.Status.DaemonEndpoints.Kubelet.Port, _ = strconv.Atoi(port)
	return n
}

func TestClient(t *testing.T) {
	var seen []string
	status := http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization"))
		if status != http.StatusOK {
			http.Redirect(w, r, "/ailleurs", status)
			return
		}
		if r.URL.Path == "/stats/summary" {
			_, _ = w.Write([]byte(`{"node":{"cpu":{"time":"2026-12-29T10:00:00Z","usageCoreNanoSeconds":42}},"pods":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"a"}}]}`))
	}))
	defer srv.Close()
	token, ca := files(t, srv)
	c, err := New(Options{Server: srv.URL + "/", TokenFile: token, CAFile: ca})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pods, err := List[Pod](ctx, c, "/api/v1/pods")
	if err != nil || len(pods) != 1 {
		t.Fatalf("%v %v", pods, err)
	}
	// Kubernetes renouvelle le jeton : le suivant doit servir sans redémarrage.
	if err := os.WriteFile(token, []byte("jeton-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := c.Summary(ctx, node(t, srv))
	if err != nil || *s.Node.CPU.Cumulative != 42 {
		t.Fatalf("%+v %v", s, err)
	}
	want := []string{"GET /api/v1/pods?resourceVersion=0 Bearer jeton-1", "GET /stats/summary Bearer jeton-2"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatalf("requêtes : %v", seen)
	}

	// Une redirection n'est pas suivie : le jeton ne part pas ailleurs.
	seen, status = nil, http.StatusFound
	if _, err := List[Pod](ctx, c, "/api/v1/pods"); err == nil || len(seen) != 1 {
		t.Fatalf("redirection suivie : %v %v", seen, err)
	}
}

func TestReasons(t *testing.T) {
	status := http.StatusForbidden
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	// L'autorité du cluster ne connaît pas ce kubelet : c'est le cas des certificats que les kubelets se signent.
	token, ca := files(t, srv)
	strange := strings.Replace(ca, "ca.crt", "autre.crt", 1)
	if err := os.WriteFile(strange, []byte(otherCA), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name, ca, want string
		status         int
		insecure       bool
	}{
		{name: "droit manquant", ca: ca, status: 403, want: ReasonForbidden},
		{name: "jeton refusé", ca: ca, status: 401, want: ReasonForbidden},
		{name: "erreur du nœud", ca: ca, status: 500, want: ReasonUnreachable},
		{name: "certificat inconnu", ca: strange, status: 200, want: ReasonCertificate},
		{name: "certificat inconnu accepté", ca: strange, status: 403, insecure: true, want: ReasonForbidden},
	} {
		status = tc.status
		c, err := New(Options{Server: srv.URL, TokenFile: token, CAFile: tc.ca, InsecureKubelet: tc.insecure})
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if _, err = c.Summary(ctx, node(t, srv)); err == nil || Reason(err) != tc.want {
			t.Errorf("%s : %v, attendu %s", tc.name, err, tc.want)
		}
		// L'option ne vaut que pour les kubelets, jamais pour l'API.
		if tc.insecure {
			if err := c.Get(ctx, "/version", &struct{}{}); Reason(err) != ReasonCertificate {
				t.Errorf("API acceptée sans certificat valable : %v", err)
			}
		}
	}
	if Reason(errors.New("connexion refusée")) != ReasonUnreachable {
		t.Error("une erreur réseau doit donner unreachable")
	}
	c, _ := New(Options{Server: srv.URL, TokenFile: token, CAFile: ca})
	if _, err := c.Summary(ctx, &Node{}); err == nil {
		t.Error("un nœud sans adresse interne ne peut pas être lu")
	}
}

func TestNewOutsideCluster(t *testing.T) {
	none := func(string) string { return "" }
	if _, err := New(Options{Getenv: none}); err == nil {
		t.Error("hors d'un cluster, l'agent doit le dire")
	}
	inside := func(k string) string {
		return map[string]string{"KUBERNETES_SERVICE_HOST": "10.32.0.1", "KUBERNETES_SERVICE_PORT": "443"}[k]
	}
	if _, err := New(Options{Getenv: inside, CAFile: "/absent"}); err == nil {
		t.Error("sans certificat du cluster, rien ne doit être lu")
	}
	bad := filepath.Join(t.TempDir(), "ca")
	_ = os.WriteFile(bad, []byte("pas un certificat"), 0o600)
	if _, err := New(Options{Getenv: inside, CAFile: bad}); err == nil {
		t.Error("certificat illisible accepté")
	}
}

func TestDecodedFields(t *testing.T) {
	pods, err := decodeItems[Pod](strings.NewReader(`{"items":[{"metadata":{"name":"api-7f9c-x","labels":{"pod-template-hash":"7f9c"},
	  "ownerReferences":[{"kind":"Autre","name":"n"},{"kind":"ReplicaSet","name":"api-7f9c","controller":true}],"creationTimestamp":"2026-12-29T09:00:00Z"},
	  "status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := pods[0]
	if o := p.Metadata.Controller(); o == nil || o.Name != "api-7f9c" || p.Metadata.Labels.TemplateHash != "7f9c" || !p.Ready() || p.Finished() {
		t.Fatalf("%+v", p)
	}
	now := time.Now()
	if p.Metadata.Deleted = &now; p.Ready() {
		t.Error("un pod qui s'arrête n'est plus prêt")
	}
	jobs, err := decodeItems[Workload](strings.NewReader(`{"items":[{"status":{"active":[{"name":"a"},{"name":"b"}]}},{"status":{"active":3}},{"status":{}}]}`))
	if err != nil || jobs[0].Status.Active != 2 || jobs[1].Status.Active != 3 || jobs[2].Status.Active != 0 {
		t.Fatalf("%+v %v", jobs, err)
	}
	if _, err := decodeItems[Workload](strings.NewReader(`{"items":[{"status":{"active":"x"}}]}`)); err == nil {
		t.Error("valeur illisible acceptée")
	}
}

// otherCA est une autorité sans rapport avec le serveur des tests.
const otherCA = `-----BEGIN CERTIFICATE-----
MIIBijCCAS+gAwIBAgIUCU/2Wg8/OR7/9MZOGpYXIpO+V0EwCgYIKoZIzj0EAwIw
GTEXMBUGA1UEAwwOYXV0cmUtYXV0b3JpdGUwIBcNMjYxMjI5MDkyODU5WhgPMjEy
NjEyMDUwOTI4NTlaMBkxFzAVBgNVBAMMDmF1dHJlLWF1dG9yaXRlMFkwEwYHKoZI
zj0CAQYIKoZIzj0DAQcDQgAEYCpxrGIVzdyxFNaiJiZ4oDOcXa7tTWxHAwusEQWe
cvDdETSi8pwH08aDp3mbO6SbWWCN1U5w8pA2sZjeZm1hZ6NTMFEwHQYDVR0OBBYE
FG0d+tK31z1SVvujM6HG0UHG5k13MB8GA1UdIwQYMBaAFG0d+tK31z1SVvujM6HG
0UHG5k13MA8GA1UdEwEB/wQFMAMBAf8wCgYIKoZIzj0EAwIDSQAwRgIhAMfuGJeQ
DreHBa0hxbgSbhvEag6sFf+kLD01DF0mKWXuAiEA924r6wmvKk6OQ4t6w0mB8zmR
ntCfE5gTzJ2UCxZsWTw=
-----END CERTIFICATE-----
`
