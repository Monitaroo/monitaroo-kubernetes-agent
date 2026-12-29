package client

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

func TestRequests(t *testing.T) {
	type call struct {
		header http.Header
		body   map[string]any
	}
	calls := map[string]call{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("%s : corps non compressé (%v)", r.URL.Path, err)
			return
		}
		c := call{header: r.Header}
		if err := json.NewDecoder(z).Decode(&c.body); err != nil {
			t.Errorf("%s : %v", r.URL.Path, err)
		}
		calls[r.URL.Path] = c
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"cluster":{"id":4,"name":"Boutique","project":null},"team":{"name":"Équipe"}}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "0.1.0")
	status, resp, err := c.ClusterRegister(context.Background(), "mtt_ok", protocol.ClusterRegister{AgentToken: "mta_x", Facts: protocol.ClusterFacts{UID: "u"}})
	if err != nil || status != http.StatusCreated || resp.Cluster.ID != 4 || resp.Cluster.Name != "Boutique" || resp.Team.Name != "Équipe" {
		t.Fatalf("status=%d resp=%+v err=%v", status, resp, err)
	}
	if status, err := c.ClusterReport(context.Background(), "mta_x", protocol.ClusterReport{Samples: []protocol.ClusterSample{}}); err != nil || status != http.StatusCreated {
		t.Fatalf("status=%d err=%v", status, err)
	}
	register, report := calls["/api/agent/v1/cluster/register"], calls["/api/agent/v1/cluster/report"]
	if _, present := register.body["name"]; present || register.body["agent_token"] != "mta_x" {
		t.Errorf("inscription : %v", register.body)
	}
	for k, v := range map[string]string{
		"Authorization": "Bearer mta_x", "Content-Encoding": "gzip", "Content-Type": "application/json",
		"User-Agent": "monitaroo-kubernetes-agent/0.1.0", "X-Agent-Protocol": "1",
	} {
		if report.header.Get(k) != v {
			t.Errorf("en-tête %s = %q", k, report.header.Get(k))
		}
	}
}

func TestRefusalsAndBrokenAnswers(t *testing.T) {
	status, body := http.StatusUnauthorized, `{"message":"non"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	c := New(srv.URL+"/", "dev")
	if got, resp, err := c.ClusterRegister(context.Background(), "mtt_ko", protocol.ClusterRegister{}); err != nil || got != status || resp != nil {
		t.Errorf("refus : %d %+v %v", got, resp, err)
	}
	status, body = http.StatusCreated, "<html>"
	if _, _, err := c.ClusterRegister(context.Background(), "mtt_ok", protocol.ClusterRegister{}); err == nil {
		t.Error("une réponse illisible est une erreur")
	}
	srv.Close()
	if _, err := c.ClusterReport(context.Background(), "mta_x", protocol.ClusterReport{}); err == nil {
		t.Error("une API injoignable est une erreur")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	status, err := New(srv.URL, "dev").ClusterReport(context.Background(), "mta_x", protocol.ClusterReport{})
	if err != nil || status != http.StatusTemporaryRedirect || leaked {
		t.Fatalf("status=%d err=%v suivi=%v", status, err, leaked)
	}
}

func TestCheckURL(t *testing.T) {
	for url, ok := range map[string]bool{
		DefaultBaseURL: true, "http://10.0.0.4:8080": true, "": false, "api.monitaroo.com": false, "ftp://api": false, "https://": false,
	} {
		if err := CheckURL(url); (err == nil) != ok {
			t.Errorf("%q : %v", url, err)
		}
	}
}
