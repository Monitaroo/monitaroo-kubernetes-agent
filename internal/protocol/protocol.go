// Package protocol décrit les messages échangés avec Monitaroo (docs/protocol.md). Le processeur est en cœurs,
// la mémoire et les disques en octets.
package protocol

import "time"

// Version du protocole, envoyée dans X-Agent-Protocol.
const Version = 1

// ClusterRegister est le corps de POST /cluster/register. Un champ vide n'est pas envoyé.
type ClusterRegister struct {
	AgentToken   string       `json:"agent_token"`
	AgentVersion string       `json:"agent_version"`
	Facts        ClusterFacts `json:"facts"`
	Name         string       `json:"name,omitempty"`
	ProjectID    int64        `json:"project_id,omitempty"`
	Environment  string       `json:"environment,omitempty"`
}

// ClusterRegisterResponse dit où le cluster a été rangé. L'agent l'écrit dans son journal, rien de plus.
type ClusterRegisterResponse struct {
	Cluster struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Project     string `json:"project"`
		Environment string `json:"environment"`
	} `json:"cluster"`
	Team struct {
		Name string `json:"name"`
	} `json:"team"`
}

// ClusterReport est le corps de POST /cluster/report.
type ClusterReport struct {
	AgentVersion string          `json:"agent_version"`
	Samples      []ClusterSample `json:"samples"`
	State        map[string]any  `json:"state,omitempty"`
}

// ClusterFacts identifie le cluster (section facts).
type ClusterFacts struct {
	// UID est celui du namespace kube-system : il ne change jamais, même si l'agent est réinstallé.
	UID     string `json:"uid"`
	Version string `json:"version"`
	// Distribution reconnaît l'offre : kapsule, ovh, eks, gke, aks, digitalocean, k3s, rke2, openshift. null sinon.
	Distribution *string `json:"distribution"`
}

// ClusterAccess dit ce que l'agent a pu lire (section agent), pour qu'une valeur absente ait une explication.
type ClusterAccess struct {
	// API vaut ok, forbidden, certificate ou unreachable.
	API string `json:"api"`
	// KubeletsRead compte les nœuds dont la consommation a été lue, KubeletsFailed dit lesquels manquent.
	KubeletsRead   int              `json:"kubelets_read"`
	KubeletsFailed []KubeletFailure `json:"kubelets_failed"`
}

// KubeletFailure est un nœud dont la consommation n'a pas pu être lue.
type KubeletFailure struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

// Amounts est une quantité de processeur et de mémoire. null : aucune valeur fixée.
type Amounts struct {
	CPU    *float64 `json:"cpu"`
	Memory *uint64  `json:"memory"`
}

// ClusterNode est un nœud (section nodes).
type ClusterNode struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	// ReadySince date le dernier changement de Ready, Reason l'explique quand le nœud n'est pas prêt.
	ReadySince *time.Time `json:"ready_since"`
	Reason     *string    `json:"reason"`
	// Pressures liste les manques signalés par le nœud : MemoryPressure, DiskPressure, PIDPressure.
	Pressures    []string  `json:"pressures"`
	Schedulable  bool      `json:"schedulable"`
	Version      string    `json:"version"`
	OS           string    `json:"os"`
	Kernel       string    `json:"kernel"`
	Arch         string    `json:"arch"`
	InstanceType *string   `json:"instance_type"`
	Pool         *string   `json:"pool"`
	Zone         *string   `json:"zone"`
	CreatedAt    time.Time `json:"created_at"`
	// Allocatable est ce que le nœud offre aux pods, Requested ce qu'ils y ont réservé.
	Allocatable Amounts `json:"allocatable"`
	Requested   Amounts `json:"requested"`
	// DaemonSets est la part de Requested qui disparaît avec le nœud : elle n'est pas à reloger s'il tombe.
	DaemonSets      Amounts `json:"daemonsets"`
	Pods            int     `json:"pods"`
	PodsAllocatable int     `json:"pods_allocatable"`
}

// ClusterWorkload est un workload et ses pods (section workloads).
type ClusterWorkload struct {
	Namespace string `json:"namespace"`
	// Kind vaut Deployment, StatefulSet, DaemonSet, CronJob, Job, Pod (sans pilote) ou le genre de l'objet qui le pilote.
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Desired int    `json:"desired"`
	Ready   int    `json:"ready"`
	// Updating : un déploiement est en cours. Stalled : il n'avance plus, Kubernetes a renoncé à l'attendre.
	Updating bool     `json:"updating"`
	Stalled  bool     `json:"stalled"`
	Images   []string `json:"images"`
	// DeployedAt date la fin du dernier déploiement, null si Kubernetes ne la donne pas (tout sauf Deployment).
	DeployedAt *time.Time `json:"deployed_at"`
	// PodRequests et PodLimits valent pour un pod.
	PodRequests Amounts `json:"pod_requests"`
	PodLimits   Amounts `json:"pod_limits"`
	// Run n'existe que pour un CronJob ou un Job.
	Run *ClusterRun `json:"run,omitempty"`
	// Pods donne d'abord ceux qui ne sont pas prêts, 50 au plus. PodsCount est leur nombre exact.
	Pods      []ClusterPod `json:"pods"`
	PodsCount int          `json:"pods_count"`
}

// ClusterRun décrit les passages d'une tâche.
type ClusterRun struct {
	Schedule  *string    `json:"schedule"`
	Suspended bool       `json:"suspended"`
	Active    int        `json:"active"`
	LastRunAt *time.Time `json:"last_run_at"`
	// LastResult vaut succeeded ou failed pour le dernier passage terminé, null s'il n'est plus connu.
	LastResult    *string    `json:"last_result"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	// FailedReason est la raison de Kubernetes : BackoffLimitExceeded, DeadlineExceeded…
	FailedReason *string `json:"failed_reason"`
}

// ClusterPod est un pod.
type ClusterPod struct {
	Name  string  `json:"name"`
	Node  *string `json:"node"`
	Ready bool    `json:"ready"`
	// Status est la raison que montre kubectl : Running, NotReady, CrashLoopBackOff, ImagePullBackOff, Unschedulable…
	// Un conteneur relancé en boucle est toujours en CrashLoopBackOff, même quand kubectl montre son dernier arrêt.
	Status string `json:"status"`
	// Container est celui qui pose problème, Message ce qu'en dit Kubernetes (jamais ce qu'écrit l'application).
	Container *string `json:"container"`
	Message   *string `json:"message"`
	// LastExit explique le dernier arrêt : OOMKilled, Error…, ExitCode son code.
	LastExit      *string    `json:"last_exit"`
	ExitCode      *int       `json:"exit_code"`
	Restarts      int        `json:"restarts"`
	LastRestartAt *time.Time `json:"last_restart_at"`
	CreatedAt     time.Time  `json:"created_at"`
}

// ClusterVolume est une demande de volume (section volumes).
type ClusterVolume struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Phase vaut Bound, Pending ou Lost.
	Phase string  `json:"phase"`
	Class *string `json:"class"`
	Size  *uint64 `json:"size"`
	// Workloads nomme ceux qui montent le volume, 5 au plus.
	Workloads []WorkloadRef `json:"workloads"`
}

// WorkloadRef désigne un workload du même namespace.
type WorkloadRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ClusterSample est une mesure de 5 minutes.
type ClusterSample struct {
	// Time est l'instant de la lecture, ramené à un multiple de 5 minutes. Les moyennes couvrent le temps écoulé
	// depuis la mesure précédente.
	Time time.Time `json:"time"`
	// Allocatable, Requested et Pods valent pour tout le cluster, nœuds prêts seulement pour Allocatable.
	Allocatable Amounts         `json:"allocatable"`
	Requested   Amounts         `json:"requested"`
	Pods        int             `json:"pods"`
	PodsReady   int             `json:"pods_ready"`
	Nodes       []NodeUsage     `json:"nodes"`
	Workloads   []WorkloadUsage `json:"workloads"`
	Volumes     []VolumeUsage   `json:"volumes"`
}

// NodeUsage est la consommation d'un nœud, null quand son kubelet n'a pas répondu.
type NodeUsage struct {
	Name      string   `json:"name"`
	CPU       *float64 `json:"cpu"`
	Memory    *uint64  `json:"memory"`
	DiskTotal *uint64  `json:"disk_total"`
	DiskUsed  *uint64  `json:"disk_used"`
}

// WorkloadUsage est la consommation de tous les pods d'un workload, null si un de leurs nœuds n'a pas répondu.
type WorkloadUsage struct {
	Namespace string   `json:"namespace"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	CPU       *float64 `json:"cpu"`
	Memory    *uint64  `json:"memory"`
	// Restarts compte les redémarrages de conteneurs depuis la mesure précédente.
	Restarts int `json:"restarts"`
}

// VolumeUsage est l'occupation d'un volume monté.
type VolumeUsage struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Size      uint64 `json:"size"`
	Used      uint64 `json:"used"`
}
