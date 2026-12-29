package main

import (
	"bytes"
	"compress/gzip"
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
	"testing"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
)

// execute lance une commande avec ces variables d'environnement.
func execute(ctx context.Context, env map[string]string, args ...string) (code int, stdout, stderr string) {
	var out, err bytes.Buffer
	code = run(ctx, args, &out, &err, func(name string) string { return env[name] })
	return code, out.String(), err.String()
}

// emptyCluster est un cluster sans nœud ni workload, avec les options qui y mènent.
func emptyCluster(t *testing.T) []string {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/kube-system":
			fmt.Fprint(w, `{"metadata":{"uid":"uid-1"}}`)
		case "/version":
			fmt.Fprint(w, `{"gitVersion":"v1.36.8"}`)
		default:
			fmt.Fprint(w, `{"items":[]}`)
		}
	}))
	t.Cleanup(srv.Close)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	dir := t.TempDir()
	token, ca := filepath.Join(dir, "token"), filepath.Join(dir, "ca")
	for path, data := range map[string][]byte{
		token: []byte("jeton"), ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"-server", srv.URL, "-token-file", token, "-ca-file", ca}
}

func TestSimpleCommands(t *testing.T) {
	ctx := context.Background()
	if code, out, _ := execute(ctx, nil, "version"); code != 0 || out != version+"\n" {
		t.Errorf("version : %d %q", code, out)
	}
	if code, out, _ := execute(ctx, nil, "help"); code != 0 || !strings.Contains(out, "MONITAROO_TEAM_TOKEN") {
		t.Errorf("aide : %d %q", code, out)
	}
	if code, _, err := execute(ctx, nil, "delete"); code != 1 || !strings.Contains(err, "unknown command: delete") {
		t.Errorf("commande inconnue : %d %q", code, err)
	}
	if code, _, err := execute(ctx, nil, "run", "-nope"); code != 1 || !strings.Contains(err, "-nope") {
		t.Errorf("option inconnue : %d %q", code, err)
	}
	if code, _, err := execute(ctx, nil); code != 1 || err == "" {
		t.Errorf("hors d'un cluster : %d %q", code, err)
	}
}

func TestCollect(t *testing.T) {
	cluster := emptyCluster(t)
	code, out, stderr := execute(context.Background(), nil, append([]string{"collect", "-duration", "0"}, cluster...)...)
	var r protocol.ClusterReport
	if err := json.Unmarshal([]byte(out), &r); code != 0 || err != nil || len(r.State) != 5 || len(r.Samples) != 1 {
		t.Errorf("collect : %d %v\n%s\n%s", code, err, out, stderr)
	}
	gone := []string{"collect", "-server", "https://127.0.0.1:1", cluster[2], cluster[3], cluster[4], cluster[5]}
	if code, out, stderr = execute(context.Background(), nil, gone...); code != 1 || out != "" || !strings.Contains(stderr, "cannot read the Kubernetes API") {
		t.Errorf("cluster injoignable : %d %q %q", code, out, stderr)
	}
}

func TestRunRefusesBadSettings(t *testing.T) {
	cluster := append([]string{"run"}, emptyCluster(t)...)
	for _, tc := range []struct {
		name, want string
		env        map[string]string
	}{
		{"sans jeton", "MONITAROO_TEAM_TOKEN", nil},
		{"adresse", "MONITAROO_API_URL", map[string]string{"MONITAROO_API_URL": "api.monitaroo.com", "MONITAROO_TEAM_TOKEN": "mtt_x"}},
		{"projet", "MONITAROO_PROJECT", map[string]string{"MONITAROO_PROJECT": "boutique", "MONITAROO_TEAM_TOKEN": "mtt_x"}},
	} {
		if code, _, err := execute(context.Background(), tc.env, cluster...); code != 1 || !strings.Contains(err, tc.want) {
			t.Errorf("%s : %d %q", tc.name, code, err)
		}
	}
}

func TestRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status := http.StatusCreated
	var register protocol.ClusterRegister
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/report") {
			w.WriteHeader(http.StatusAccepted)
			cancel() // un rapport suffit
			return
		}
		if err := json.NewDecoder(z).Decode(&register); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"cluster":{"name":"Boutique"},"team":{"name":"Équipe"}}`)
	}))
	defer api.Close()

	args := append([]string{"run"}, emptyCluster(t)...)
	env := map[string]string{
		"MONITAROO_API_URL": api.URL, "MONITAROO_TEAM_TOKEN": " mtt_x\n", "MONITAROO_NAME": "Boutique",
		"MONITAROO_PROJECT": "12", "MONITAROO_ENVIRONMENT": "production",
	}
	code, _, logs := execute(ctx, env, args...)
	if code != 0 || !strings.Contains(logs, `cluster "Boutique" registered in Team "Équipe"`) || !strings.Contains(logs, "agent stopped") {
		t.Errorf("marche normale : %d\n%s", code, logs)
	}
	if register.Name != "Boutique" || register.ProjectID != 12 || register.Environment != "production" || register.Facts.UID != "uid-1" {
		t.Errorf("inscription : %+v", register)
	}
	if strings.Contains(logs, "mtt_x") || strings.Contains(logs, register.AgentToken) {
		t.Errorf("un jeton est dans le journal :\n%s", logs)
	}

	// Un refus que seul l'administrateur peut régler arrête l'agent : le pod en échec se voit dans le cluster.
	status = http.StatusUnprocessableEntity
	if code, _, logs := execute(context.Background(), env, args...); code != 2 || !strings.Contains(logs, "check name, project and environment") {
		t.Errorf("refus : %d\n%s", code, logs)
	}
}
