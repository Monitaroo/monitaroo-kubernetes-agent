package cluster

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/kube"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/protocol"
	"github.com/monitaroo/monitaroo-kubernetes-agent/internal/sections"
)

// Réglages du protocole (docs/protocol.md).
const (
	// MaxBuffer garde deux heures de mesures quand Monitaroo ne répond pas.
	MaxBuffer = 24
	// Une section inchangée repart quand même à ce rythme : l'API rattrape ainsi ce qu'elle aurait manqué.
	resend          = time.Hour
	failureLogEvery = 15 * time.Minute
	// Attente avant un nouvel essai quand Monitaroo refuse le jeton, ou l'agent devenu trop ancien.
	unauthorizedBackoff = 15 * time.Minute
	outdatedBackoff     = time.Hour
)

// API est ce que l'agent attend de Monitaroo.
type API interface {
	ClusterRegister(ctx context.Context, teamToken string, r protocol.ClusterRegister) (int, *protocol.ClusterRegisterResponse, error)
	ClusterReport(ctx context.Context, token string, r protocol.ClusterReport) (int, error)
}

// Agent lit le cluster et pousse ce qu'il a lu. Il ne reçoit aucun ordre et n'écrit rien dans le cluster.
type Agent struct {
	Kube      *kube.Client
	API       API
	TeamToken string
	Version   string
	// Name, ProjectID et Environment rangent le cluster à sa création.
	Name        string
	ProjectID   int64
	Environment string
	Log         *log.Logger
	Now         func() time.Time
	// Wait attend d, ou renvoie false si ctx est annulé (remplacé dans les tests).
	Wait func(ctx context.Context, d time.Duration) bool

	token       string
	snapshot    *Snapshot
	access      protocol.ClusterAccess
	meter       Meter
	slot        time.Time
	buffer      []protocol.ClusterSample
	sections    *sections.Scheduler
	nextAttempt time.Time
	problems    map[string]time.Time
}

// Token calcule le jeton de l'agent à partir de celui de l'équipe et de l'identifiant du cluster. L'agent n'a donc
// rien à enregistrer, ni aucun droit d'écriture dans le cluster, et une réinstallation retrouve le même jeton.
// Le jeton de l'équipe ne peut pas en être déduit.
func Token(teamToken, uid string) string {
	mac := hmac.New(sha256.New, []byte(teamToken))
	mac.Write([]byte("monitaroo-kubernetes-agent\n" + uid))
	return "mta_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// FatalError est un refus que seul l'administrateur peut régler : l'agent s'arrête, ce qui se voit dans le cluster.
type FatalError struct{ Message string }

func (e *FatalError) Error() string { return e.Message }

func (a *Agent) init() {
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.Wait == nil {
		a.Wait = func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}
	}
	if a.sections != nil {
		return
	}
	a.problems = map[string]time.Time{}
	a.access.KubeletsFailed = []protocol.KubeletFailure{}
	from := func(build func(*Snapshot) any) func(context.Context) any {
		return func(context.Context) any {
			if a.snapshot == nil {
				return sections.Skip
			}
			return build(a.snapshot)
		}
	}
	a.sections = sections.New([]sections.Section{
		// Part à chaque mesure, même si rien ne peut être lu : le cluster ne passe pas pour muet.
		{Name: "agent", Every: Step - 30*time.Second, Collect: func(context.Context) any { return a.access }},
		{Name: "facts", Every: resend, Collect: from(func(s *Snapshot) any { return s.Facts })},
		{Name: "nodes", Every: resend, Collect: from(func(s *Snapshot) any { return Nodes(s) })},
		{Name: "workloads", Every: resend, Fingerprint: StableWorkloads, Collect: from(func(s *Snapshot) any { return Workloads(s) })},
		{Name: "volumes", Every: resend, Collect: from(func(s *Snapshot) any { return Volumes(s) })},
	})
}

// Run inscrit le cluster puis tourne jusqu'à l'annulation de ctx.
func (a *Agent) Run(ctx context.Context) error {
	a.init()
	if err := a.enroll(ctx); err != nil {
		return err
	}
	offset := sendOffset(a.token)
	for ctx.Err() == nil {
		a.Cycle(ctx)
		if !a.Wait(ctx, untilNextSend(a.Now(), offset)) {
			break
		}
	}
	return nil
}

// enroll inscrit le cluster, en réessayant tant que l'échec peut être passager.
func (a *Agent) enroll(ctx context.Context) error {
	delay := 5 * time.Second
	for {
		done, err := a.tryEnroll(ctx)
		if done || err != nil {
			return err
		}
		if !a.Wait(ctx, delay) {
			return nil
		}
		delay = min(delay*2, 5*time.Minute)
	}
}

func (a *Agent) tryEnroll(ctx context.Context) (done bool, err error) {
	facts, err := Facts(ctx, a.Kube)
	if err != nil {
		a.report("kubernetes", "cannot read the Kubernetes API: "+explain(err))
		return false, nil
	}
	a.token = Token(a.TeamToken, facts.UID)
	status, resp, err := a.API.ClusterRegister(ctx, a.TeamToken, protocol.ClusterRegister{
		AgentToken: a.token, AgentVersion: a.Version, Facts: facts,
		Name: a.Name, ProjectID: a.ProjectID, Environment: a.Environment,
	})
	switch {
	case err != nil:
		a.report("monitaroo", fmt.Sprintf("cannot reach Monitaroo: %v", err))
		return false, nil
	case resp != nil:
		a.Log.Printf("cluster \"%s\" registered in Team \"%s\"", resp.Cluster.Name, resp.Team.Name)
		return true, nil
	case status == http.StatusUnauthorized:
		// Le jeton de l'équipe a pu être renouvelé depuis : un cluster déjà inscrit garde le sien.
		known, err := a.API.ClusterReport(ctx, a.token, protocol.ClusterReport{AgentVersion: a.Version, Samples: []protocol.ClusterSample{}})
		if err == nil && known >= 200 && known < 300 {
			a.Log.Print("Team token no longer valid, but this cluster is already registered: carrying on")
			return true, nil
		}
		return false, &FatalError{"Team token rejected by Monitaroo: copy the current install command from Monitaroo and run it again"}
	case status == http.StatusUnprocessableEntity:
		return false, &FatalError{"registration refused by Monitaroo: check name, project and environment"}
	case status == http.StatusConflict:
		return false, &FatalError{"registration refused by Monitaroo: this cluster already belongs to another Team"}
	default:
		a.report("monitaroo", fmt.Sprintf("registration: unexpected API response (HTTP %d)", status))
		return false, nil
	}
}

// Cycle lit l'état du cluster, mesure sa consommation si 5 minutes ont passé, puis envoie ce qui est dû.
func (a *Agent) Cycle(ctx context.Context) {
	a.init()
	now := a.Now()
	_ = a.look(ctx, now) // déjà journalisé, et la section agent le dit à Monitaroo
	if now.Before(a.nextAttempt) {
		return
	}
	pending := a.sections.Due(ctx, now)
	if len(a.buffer) == 0 && len(pending.Values) == 0 {
		return
	}
	samples := append([]protocol.ClusterSample{}, a.buffer...)
	status, err := a.API.ClusterReport(ctx, a.token, protocol.ClusterReport{
		AgentVersion: a.Version, Samples: samples, State: pending.Values,
	})
	switch {
	case err != nil:
		a.report("monitaroo", fmt.Sprintf("cannot reach Monitaroo: %v. %d measurements kept in memory, retrying next minute", err, len(samples)))
	case status >= 200 && status < 300:
		a.buffer = nil
		a.sections.Accept(pending, now)
		a.solved("monitaroo", "Monitaroo connection restored")
	case status == http.StatusUnauthorized:
		a.nextAttempt = now.Add(unauthorizedBackoff)
		a.report("monitaroo", "agent token rejected: this cluster may have been deleted in Monitaroo. Uninstall the agent, or restart it to register the cluster again")
	case status == http.StatusUnprocessableEntity || status == http.StatusRequestEntityTooLarge:
		a.buffer = nil
		a.sections.Accept(pending, now)
		a.report("monitaroo", fmt.Sprintf("report rejected by Monitaroo (HTTP %d), dropped", status))
	case status == http.StatusUpgradeRequired:
		a.nextAttempt = now.Add(outdatedBackoff)
		a.report("monitaroo", "agent too old: run the install command again")
	default:
		a.report("monitaroo", fmt.Sprintf("unexpected API response (HTTP %d). %d measurements kept in memory, retrying next minute", status, len(samples)))
	}
}

// look relit le cluster.
func (a *Agent) look(ctx context.Context, now time.Time) error {
	s, err := Read(ctx, a.Kube)
	a.snapshot = s
	if err != nil {
		a.access.API = kube.Reason(err)
		a.report("kubernetes", "cannot read the Kubernetes API: "+explain(err))
		return err
	}
	a.solved("kubernetes", "Kubernetes API readable again")
	a.access.API = "ok"

	slot := now.UTC().Truncate(Step)
	if a.slot.Equal(slot) {
		return nil
	}
	a.slot = slot
	read, failed := Summaries(ctx, a.Kube, s.Nodes)
	a.access.KubeletsRead, a.access.KubeletsFailed = len(read), failed
	for _, f := range a.access.KubeletsFailed {
		a.report("kubelet "+f.Node, fmt.Sprintf("cannot read the usage of node %s: %s", f.Node, kubeletHelp[f.Reason]))
	}
	a.buffer = append(a.buffer, a.meter.Sample(slot, now, s, read))
	if over := len(a.buffer) - MaxBuffer; over > 0 {
		a.buffer = append([]protocol.ClusterSample(nil), a.buffer[over:]...)
	}
	return nil
}

var kubeletHelp = map[string]string{
	kube.ReasonForbidden:   "access denied, the nodes/stats permission is missing",
	kube.ReasonCertificate: "its certificate is not signed by the cluster. If you accept that, set kubelet.insecureTLS=true",
	kube.ReasonUnreachable: "no answer on its kubelet port (10250)",
}

func explain(err error) string {
	var status *kube.StatusError
	if errors.As(err, &status) && status.Status == http.StatusForbidden {
		return err.Error() + ", a permission is missing: install the chart again"
	}
	return err.Error()
}

// Collect lit tout une fois, pour montrer ce que l'agent enverrait. La consommation vient de deux lectures
// espacées de d.
func (a *Agent) Collect(ctx context.Context, d time.Duration) (protocol.ClusterReport, error) {
	a.init()
	if err := a.look(ctx, a.Now()); err != nil {
		return protocol.ClusterReport{}, err
	}
	if d > 0 {
		a.Wait(ctx, d)
		a.slot, a.buffer = time.Time{}, nil
		if err := a.look(ctx, a.Now()); err != nil {
			return protocol.ClusterReport{}, err
		}
	}
	return protocol.ClusterReport{AgentVersion: a.Version, Samples: a.buffer, State: a.sections.CollectAll(ctx)}, nil
}

// report journalise un problème, au plus une fois toutes les 15 minutes par sujet.
func (a *Agent) report(subject, message string) {
	now := a.Now()
	if last, known := a.problems[subject]; known && now.Sub(last) < failureLogEvery {
		return
	}
	a.problems[subject] = now
	a.Log.Print(message)
}

func (a *Agent) solved(subject, message string) {
	if _, known := a.problems[subject]; known {
		delete(a.problems, subject)
		a.Log.Print(message)
	}
}

// sendOffset dérive du jeton un décalage fixe dans la minute, entre 5 et 50 secondes, pour étaler les envois.
func sendOffset(token string) time.Duration {
	sum := sha256.Sum256([]byte(token))
	return time.Duration(5+int(sum[0])%46) * time.Second
}

// untilNextSend renvoie l'attente jusqu'au prochain envoi, à offset après une minute ronde.
func untilNextSend(now time.Time, offset time.Duration) time.Duration {
	next := now.Truncate(time.Minute).Add(offset)
	if !next.After(now) {
		next = next.Add(time.Minute)
	}
	return next.Sub(now)
}
