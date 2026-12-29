package kube

import "time"

// Les types ne reprennent que les champs utiles des objets de Kubernetes. Ce qui n'y figure pas n'est jamais
// décodé : variables d'environnement, commandes, annotations et messages de fin des conteneurs restent dehors.

// Resources associe une ressource (cpu, memory, pods, storage) à sa quantité.
type Resources map[string]Quantity

// Owner est l'objet dont dépend un autre objet.
type Owner struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Controller bool   `json:"controller"`
}

// Meta est l'en-tête d'un objet.
type Meta struct {
	Name       string     `json:"name"`
	Namespace  string     `json:"namespace"`
	UID        string     `json:"uid"`
	Generation int64      `json:"generation"`
	Created    time.Time  `json:"creationTimestamp"`
	Deleted    *time.Time `json:"deletionTimestamp"`
	Owners     []Owner    `json:"ownerReferences"`
}

// Controller renvoie l'objet qui pilote celui-ci, nil s'il n'y en a pas.
func (m Meta) Controller() *Owner {
	for i := range m.Owners {
		if m.Owners[i].Controller {
			return &m.Owners[i]
		}
	}
	return nil
}

// Condition est un état daté (Ready, DiskPressure, Progressing…).
type Condition struct {
	Type           string     `json:"type"`
	Status         string     `json:"status"`
	Reason         string     `json:"reason"`
	Message        string     `json:"message"`
	LastTransition *time.Time `json:"lastTransitionTime"`
	LastUpdate     *time.Time `json:"lastUpdateTime"`
}

// Find renvoie la condition de ce type, nil si elle est absente.
func Find(conditions []Condition, kind string) *Condition {
	for i := range conditions {
		if conditions[i].Type == kind {
			return &conditions[i]
		}
	}
	return nil
}

// Node est un nœud du cluster.
type Node struct {
	Metadata struct {
		Meta
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ProviderID    string `json:"providerID"`
		Unschedulable bool   `json:"unschedulable"`
	} `json:"spec"`
	Status struct {
		Allocatable Resources   `json:"allocatable"`
		Conditions  []Condition `json:"conditions"`
		Addresses   []struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		} `json:"addresses"`
		DaemonEndpoints struct {
			Kubelet struct {
				Port int `json:"Port"`
			} `json:"kubeletEndpoint"`
		} `json:"daemonEndpoints"`
		Info struct {
			Kubelet string `json:"kubeletVersion"`
			OS      string `json:"osImage"`
			Kernel  string `json:"kernelVersion"`
			Arch    string `json:"architecture"`
		} `json:"nodeInfo"`
	} `json:"status"`
}

// Ready dit si le nœud accepte et fait tourner des pods.
func (n *Node) Ready() bool {
	c := Find(n.Status.Conditions, "Ready")
	return c != nil && c.Status == "True"
}

// Container est un conteneur décrit par un pod ou par le modèle d'un workload.
type Container struct {
	Name      string `json:"name"`
	Image     string `json:"image"`
	Resources struct {
		Requests Resources `json:"requests"`
		Limits   Resources `json:"limits"`
	} `json:"resources"`
	// RestartPolicy vaut Always pour un conteneur d'initialisation qui reste en marche (sidecar).
	RestartPolicy string `json:"restartPolicy"`
}

// PodSpec est la description d'un pod.
type PodSpec struct {
	NodeName       string      `json:"nodeName"`
	RestartPolicy  string      `json:"restartPolicy"`
	Containers     []Container `json:"containers"`
	InitContainers []Container `json:"initContainers"`
	Overhead       Resources   `json:"overhead"`
	// Resources vaut pour le pod entier, quand il est réglé ainsi.
	Resources struct {
		Requests Resources `json:"requests"`
		Limits   Resources `json:"limits"`
	} `json:"resources"`
	Volumes []struct {
		Claim *struct {
			Name string `json:"claimName"`
		} `json:"persistentVolumeClaim"`
	} `json:"volumes"`
}

// Terminated décrit la fin d'un conteneur. Son message n'est pas lu : une application peut y écrire ses journaux.
type Terminated struct {
	Reason   string     `json:"reason"`
	ExitCode int        `json:"exitCode"`
	Finished *time.Time `json:"finishedAt"`
}

// ContainerState est l'état d'un conteneur : en attente, en marche ou terminé.
type ContainerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Terminated *Terminated `json:"terminated"`
}

// ContainerStatus est l'état d'un conteneur et de son passage précédent.
type ContainerStatus struct {
	Name     string         `json:"name"`
	Ready    bool           `json:"ready"`
	Restarts int            `json:"restartCount"`
	State    ContainerState `json:"state"`
	Last     ContainerState `json:"lastState"`
}

// Pod est un pod.
type Pod struct {
	Metadata struct {
		Meta
		Labels struct {
			// TemplateHash termine le nom du ReplicaSet d'un Deployment : le retirer donne le Deployment.
			TemplateHash string `json:"pod-template-hash"`
		} `json:"labels"`
	} `json:"metadata"`
	Spec   PodSpec `json:"spec"`
	Status struct {
		Phase          string            `json:"phase"`
		Reason         string            `json:"reason"`
		Conditions     []Condition       `json:"conditions"`
		Containers     []ContainerStatus `json:"containerStatuses"`
		InitContainers []ContainerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

// Finished dit si le pod a terminé son travail ou a été arrêté pour de bon : il ne réserve plus rien.
func (p *Pod) Finished() bool {
	return p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed"
}

// Ready dit si le pod reçoit du trafic.
func (p *Pod) Ready() bool {
	c := Find(p.Status.Conditions, "Ready")
	return c != nil && c.Status == "True" && p.Metadata.Deleted == nil
}

// Template est le modèle des pods d'un workload.
type Template struct {
	Spec PodSpec `json:"spec"`
}

// Workload couvre Deployment, StatefulSet, DaemonSet, CronJob et Job : chacun n'en remplit qu'une partie.
type Workload struct {
	Metadata Meta `json:"metadata"`
	Spec     struct {
		Replicas    *int     `json:"replicas"`
		Schedule    string   `json:"schedule"`
		Suspend     bool     `json:"suspend"`
		Template    Template `json:"template"`
		JobTemplate struct {
			Spec struct {
				Template Template `json:"template"`
			} `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
	Status WorkloadStatus `json:"status"`
}

// WorkloadStatus réunit les états des cinq genres.
type WorkloadStatus struct {
	ObservedGeneration int64       `json:"observedGeneration"`
	Replicas           int         `json:"replicas"`
	ReadyReplicas      int         `json:"readyReplicas"`
	UpdatedReplicas    int         `json:"updatedReplicas"`
	Conditions         []Condition `json:"conditions"`

	// DaemonSet.
	DesiredNumber int `json:"desiredNumberScheduled"`
	NumberReady   int `json:"numberReady"`
	UpdatedNumber int `json:"updatedNumberScheduled"`

	// CronJob. Pour un Job, active est un nombre : RunningJobs lit les deux.
	Active       RunningJobs `json:"active"`
	LastSchedule *time.Time  `json:"lastScheduleTime"`
	LastSuccess  *time.Time  `json:"lastSuccessfulTime"`

	// Job.
	Completed *time.Time `json:"completionTime"`
}

// Claim est une demande de volume (PersistentVolumeClaim).
type Claim struct {
	Metadata Meta `json:"metadata"`
	Spec     struct {
		Class     *string `json:"storageClassName"`
		Resources struct {
			Requests Resources `json:"requests"`
		} `json:"resources"`
	} `json:"spec"`
	Status struct {
		Phase    string    `json:"phase"`
		Capacity Resources `json:"capacity"`
	} `json:"status"`
}

// Summary est la réponse de /stats/summary du kubelet.
type Summary struct {
	Node struct {
		CPU    CPUStats    `json:"cpu"`
		Memory MemoryStats `json:"memory"`
		FS     FSStats     `json:"fs"`
	} `json:"node"`
	Pods []PodStats `json:"pods"`
}

// CPUStats donne le processeur consommé : le débit du moment et le compteur depuis le démarrage.
type CPUStats struct {
	Time       time.Time `json:"time"`
	NanoCores  *uint64   `json:"usageNanoCores"`
	Cumulative *uint64   `json:"usageCoreNanoSeconds"`
}

// MemoryStats donne la mémoire que le noyau ne peut pas reprendre (working set), celle que Kubernetes surveille.
type MemoryStats struct {
	WorkingSet *uint64 `json:"workingSetBytes"`
}

// FSStats donne l'occupation d'un système de fichiers.
type FSStats struct {
	Available *uint64 `json:"availableBytes"`
	Capacity  *uint64 `json:"capacityBytes"`
	Used      *uint64 `json:"usedBytes"`
}

// PodStats donne la consommation d'un pod.
type PodStats struct {
	Ref struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`
	} `json:"podRef"`
	Started time.Time   `json:"startTime"`
	CPU     CPUStats    `json:"cpu"`
	Memory  MemoryStats `json:"memory"`
	Volumes []struct {
		FSStats
		Claim *struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"pvcRef"`
	} `json:"volume"`
}
