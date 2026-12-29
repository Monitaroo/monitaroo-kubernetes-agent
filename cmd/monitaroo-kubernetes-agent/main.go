// Commande monitaroo-kubernetes-agent : l'agent Monitaroo d'un cluster Kubernetes, un seul pod pour tout le cluster.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/client"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/cluster"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
)

// version est injectée à la construction (-ldflags "-X main.version=…").
var version = "dev"

// Les messages affichés (aide, erreurs, journal) sont en anglais, comme ceux de l'agent des serveurs.
const usage = `Monitaroo agent for Kubernetes clusters

Usage: monitaroo-kubernetes-agent <command>

  run      watches the cluster and reports to Monitaroo (started by Kubernetes)
  collect  shows what the agent sends, without sending anything
  version  prints the version

Settings, from the environment:

  MONITAROO_TEAM_TOKEN            Team token, required by run
  MONITAROO_NAME                  cluster name in Monitaroo
  MONITAROO_PROJECT               number of the Monitaroo project the cluster goes into
  MONITAROO_ENVIRONMENT           local, dev, staging, preproduction or production
  MONITAROO_API_URL               default: ` + client.DefaultBaseURL + `
  MONITAROO_KUBELET_INSECURE_TLS  true: accept kubelets whose certificate is not signed by the cluster
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "run", "collect":
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n\n%s", cmd, usage)
		return 1
	}

	// L'emplacement du cluster est donné par Kubernetes : ces options servent aux essais.
	o := kube.Options{Getenv: getenv, InsecureKubelet: getenv("MONITAROO_KUBELET_INSECURE_TLS") == "true"}
	fl := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fl.SetOutput(stderr)
	fl.StringVar(&o.Server, "server", "", "address of the Kubernetes API (default: the cluster the agent runs in)")
	fl.StringVar(&o.TokenFile, "token-file", "", "service account token")
	fl.StringVar(&o.CAFile, "ca-file", "", "certificate of the cluster")
	duration := fl.Duration("duration", 15*time.Second, "time between the two measurements of collect")
	if err := fl.Parse(args); err != nil {
		return 1
	}
	k, err := kube.New(o)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	a := &cluster.Agent{Kube: k, Version: version, Log: log.New(stderr, "", log.LstdFlags|log.LUTC)}
	if cmd == "collect" {
		return collect(ctx, a, *duration, stdout, stderr)
	}

	apiURL := strings.TrimSpace(getenv("MONITAROO_API_URL"))
	if apiURL == "" {
		apiURL = client.DefaultBaseURL
	}
	if err := client.CheckURL(apiURL); err != nil {
		fmt.Fprintf(stderr, "MONITAROO_API_URL: %v\n", err)
		return 1
	}
	a.TeamToken = strings.TrimSpace(getenv("MONITAROO_TEAM_TOKEN"))
	if a.TeamToken == "" {
		fmt.Fprintln(stderr, "Team token missing: set the MONITAROO_TEAM_TOKEN variable")
		return 1
	}
	a.Name = strings.TrimSpace(getenv("MONITAROO_NAME"))
	a.Environment = strings.TrimSpace(getenv("MONITAROO_ENVIRONMENT"))
	if p := strings.TrimSpace(getenv("MONITAROO_PROJECT")); p != "" {
		if a.ProjectID, err = strconv.ParseInt(p, 10, 64); err != nil || a.ProjectID <= 0 {
			fmt.Fprintf(stderr, "MONITAROO_PROJECT: invalid project number %q\n", p)
			return 1
		}
	}
	a.API = client.New(apiURL, version)

	a.Log.Printf("cluster agent %s started, reporting to %s", version, apiURL)
	if err := a.Run(ctx); err != nil {
		a.Log.Print(err)
		var fatal *cluster.FatalError
		if errors.As(err, &fatal) {
			return 2
		}
		return 1
	}
	a.Log.Print("agent stopped")
	return 0
}

func collect(ctx context.Context, a *cluster.Agent, d time.Duration, stdout, stderr io.Writer) int {
	report, err := a.Collect(ctx, d)
	if err != nil {
		return 1 // déjà écrit par le journal de l'agent
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(report); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
