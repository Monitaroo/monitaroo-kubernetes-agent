# Agent to API protocol (version 1)

Shared reference of `monitaroo-kubernetes-agent` and the Monitaroo API. Any incompatible change raises the protocol number.

## Rules

- **One pod per cluster.** It reads the Kubernetes API and the kubelet of each node, then pushes a summary. It takes no orders, listens on no port and writes nothing in the cluster.
- **It only makes `GET` requests**, with these permissions and no other (`chart/templates/rbac.yaml`):
  - list nodes, pods, persistent volume claims, Deployments, StatefulSets, DaemonSets, CronJobs and Jobs
  - read the `kube-system` namespace, whose identifier is used to recognize the cluster
  - read `nodes/stats`, the usage given by the kubelet. Never `nodes/proxy`, which allows running commands in containers.
- **What never leaves the cluster:** Secrets, ConfigMaps, logs, environment variables, commands, annotations and what a container wrote when it stopped. The permissions forbid the first three. The others are part of the pod descriptions given by Kubernetes: the agent receives them and drops them as it reads. A message from Kubernetes is only sent when its reason is on a safe list (see `pods[].message`).
- **The agent stores nothing.** Its token is computed, its measurements are in memory.

## Tokens

- Team token `mtt_`: the one used for servers. It is in a Secret of the cluster and only serves to register.
- Agent token: `mta_` + unpadded base64url of `HMAC-SHA256(key = team token, message = "monitaroo-kubernetes-agent\n" + uid)`, where `uid` is the identifier of the `kube-system` namespace. Installing the agent again therefore gives the same token. The team token cannot be deduced from it. The API only keeps its SHA-256 hash.

## Transport

- Base: `{api_url}/api/agent/v1`, where `api_url` is `https://api.monitaroo.com` by default.
- Always JSON, with these headers:
  - `Authorization: Bearer <token>`
  - `Accept: application/json`, `Content-Type: application/json`
  - `Content-Encoding: gzip`
  - `User-Agent: monitaroo-kubernetes-agent/<version>`. This version is independent from the one of the server agent.
  - `X-Agent-Protocol: 1`
- **Every body is compressed.** The API decompresses it itself, with a limit on the resulting size, since a small body can hide a huge one. Beyond the limit, it answers `413`.
- CPU in cores (`0.25`), memory and disks in bytes, dates in UTC. An unknown value is `null`, never `0`.

## `POST /cluster/register`

Team token. Sent each time the pod starts.

```json
{
  "agent_token": "mta_…",
  "agent_version": "0.1.0",
  "facts": { "uid": "0f3c…", "version": "1.36.8", "distribution": null },
  "name": "Shop",
  "project_id": 12,
  "environment": "production"
}
```

- `name`, `project_id` and `environment` are optional and left out when empty. They only apply at creation: registering again neither renames nor moves the cluster.
- `facts.distribution` is always `null` here. The `facts` section gives it afterwards.
- A cluster is recognized by `facts.uid`. When the team already has it, the API replaces the token hash, because the agent token changes when the team renews its own.
- `201` cluster created, `200` cluster already known: `{"cluster": {"id": 4, "name": "Shop", "project": "Shop", "environment": "production"}, "team": {"name": "Acme"}}`
- `401` unknown team token. The agent then tries an empty report with its own token. If it is accepted, the agent carries on: the team token was renewed and the cluster is still registered. Otherwise it stops.
- `409` cluster already registered in another team, `422` invalid body: the agent stops with a message. The failing pod is visible in the cluster.
- Any other answer: the agent tries again, waiting from 5 seconds to 5 minutes.

## `POST /cluster/report`

Agent token.

```json
{
  "agent_version": "0.1.0",
  "samples": [ { "…": "one measurement every 5 minutes, see samples" } ],
  "state": { "…": "sections that are due, see state" }
}
```

The agent reads the state of the cluster every minute, at an offset of its own. **It sends nothing when nothing is due.** The normal pace is therefore one report every 5 minutes, with the measurement and the `agent` section. A change of state is sent within the minute it is seen. An agent that has sent nothing for more than 10 minutes is silent.

- `samples`: 0 to 24 entries, two hours kept in memory while Monitaroo does not answer. Accepted window: `[now − 3 h, now + 5 min]`.
- **Duplicates:** a restarted pod takes the current measurement again. The API ignores a measurement it already has (same cluster, same `time`) and keeps the first one. The one taken after a restart is worth less, since the agent has lost its previous reading.
- Answers:
  - `202` `{"accepted": 1}`
  - `401` unknown token, the cluster was deleted in Monitaroo: the agent writes it in its logs and only tries again every 15 minutes. **It registers again the next time it restarts**, as long as it is installed.
  - `413`, `422` body refused: the agent drops the batch, so as not to loop, and writes it in its logs.
  - `426` protocol too old: the agent only tries again every hour.
  - `429`, `5xx`, network error: the agent keeps its measurements and tries again the next minute.

## samples

| Field | Type | Meaning |
|---|---|---|
| `time` | date | moment of the reading, rounded down to a multiple of 5 minutes. Averages cover the time since the previous measurement |
| `allocatable` | quantity | what ready nodes offer to pods |
| `requested` | quantity | what scheduled pods have reserved on them |
| `pods`, `pods_ready` | integer | pods that are not finished, and those among them that are ready |
| `nodes` | list | `{"name", "cpu", "memory", "disk_total", "disk_used"}`, one item per node |
| `workloads` | list | `{"namespace", "kind", "name", "cpu", "memory", "restarts"}`, the sum of its pods |
| `volumes` | list | `{"namespace", "name", "size", "used"}`, mounted volumes only |

A quantity is written `{"cpu": 0.5, "memory": 1073741824}`.

- `cpu` is an exact average, taken from the cumulative counter of the kubelet. In the first measurement, it is the current rate.
- `memory` is the memory the kernel cannot reclaim (`workingSetBytes`), the one Kubernetes compares to limits.
- `disk_used` and `used` count what is no longer available. This is what Kubernetes looks at before it evicts pods.
- `restarts` counts container restarts since the previous measurement. Restarts older than the agent are not included.
- A node whose kubelet did not answer has `null` values. So does a workload as soon as one of its pods is on that node: a partial sum would look like a drop.
- Some storage classes (`local-path`) give the size of the node disk instead of the size of the volume.

The API keeps the cluster and its nodes at a 5-minute step. It reduces workloads and volumes to one row per hour: average, maximum and sum of restarts. Nothing is kept per pod.

## state

| Section | Sent again | Content |
|---|---|---|
| `agent` | with each measurement | what the agent was able to read |
| `facts` | 1 h or change | identity of the cluster |
| `nodes` | 1 h or change | nodes |
| `workloads` | 1 h or change | workloads and their pods |
| `volumes` | 1 h or change | persistent volume claims |

Each section is complete: what is no longer in it has left the cluster. A single unreadable list holds back every section except `agent`. A missing list is therefore never mistaken for deleted workloads.

### agent

`{"api": "ok", "kubelets_read": 3, "kubelets_failed": [{"node": "n2", "reason": "certificate"}]}`

- `api`: `ok`, `forbidden` (missing permission), `certificate` or `unreachable`. When it is not `ok`, the known state dates from the last successful reading.
- `reason` takes the same values. `certificate` is solved by the `kubelet.insecureTLS` option of the chart, if the user accepts it. A node that is not ready is not queried and does not appear here.

### facts

`{"uid": "0f3c…", "version": "1.36.8", "distribution": "kapsule"}`

`distribution`: `kapsule`, `ovh`, `eks`, `gke`, `aks`, `digitalocean`, `k3s`, `rke2`, `openshift` or `null`.

### nodes

```json
{
  "name": "scw-prod-1", "ready": false, "ready_since": "2026-12-29T09:46:00Z", "reason": "NodeStatusUnknown",
  "pressures": ["DiskPressure"], "schedulable": true,
  "version": "1.36.8", "os": "Ubuntu 26.04 LTS", "kernel": "7.0.0-48", "arch": "amd64",
  "instance_type": "PRO2-XS", "pool": "default", "zone": "fr-par-2", "created_at": "2026-12-01T00:00:00Z",
  "allocatable": { "cpu": 3.8, "memory": 14000000000 },
  "requested": { "cpu": 2.1, "memory": 9000000000 },
  "daemonsets": { "cpu": 0.3, "memory": 500000000 },
  "pods": 24, "pods_allocatable": 110
}
```

- `ready_since` is the date `ready` last changed. `reason` is only given for a node that is not ready.
- `pressures`: `MemoryPressure`, `DiskPressure`, `PIDPressure`.
- `daemonsets` is the part of `requested` that goes away with the node. To know whether the cluster holds without it, only `requested − daemonsets` has to fit elsewhere.

### workloads

```json
{
  "namespace": "shop", "kind": "Deployment", "name": "payments-worker",
  "desired": 2, "ready": 0, "updating": false, "stalled": false,
  "images": ["registry/payments:2.8.1"], "deployed_at": "2026-12-29T09:31:00Z",
  "pod_requests": { "cpu": 0.1, "memory": 134217728 },
  "pod_limits": { "cpu": null, "memory": 268435456 },
  "pods": [ { "…": "see below" } ], "pods_count": 2
}
```

- `kind`: `Deployment`, `StatefulSet`, `DaemonSet`, `CronJob`, `Job`, `Pod` (without a controller), or the kind of the object that controls it (`Cluster` for CloudNativePG, for example).
- `updating`: a rollout is in progress. `stalled`: Kubernetes gave up waiting for it (`ProgressDeadlineExceeded`).
- `deployed_at` is the end of the last rollout. Kubernetes only gives it for a Deployment. The date is right even when the agent was installed later.
- `pod_requests` and `pod_limits` are for one pod. A `null` limit means there is none.
- `run` only exists for a CronJob or a Job: `{"schedule", "suspended", "active", "last_run_at", "last_result", "last_success_at", "failed_reason"}`. `last_result` is `succeeded`, `failed` or `null`. A Job that finished without error is not sent. The Jobs of a CronJob are summed up by it.
- A run that changes nothing does not send the section again: `active`, `last_run_at` and `last_success_at` can be up to one hour late. A failure is sent the next minute.
- `pods`: 50 at most, those that are not ready first. `pods_count` is their exact number.

```json
{
  "name": "payments-worker-5d8-7xk2p", "node": "scw-prod-1", "ready": false,
  "status": "CrashLoopBackOff", "container": "app", "message": null,
  "last_exit": "OOMKilled", "exit_code": 137,
  "restarts": 12, "last_restart_at": "2026-12-29T09:55:00Z", "created_at": "2026-12-29T09:31:00Z"
}
```

- `status` is the reason shown by `kubectl`: `Running`, `NotReady`, `CrashLoopBackOff`, `ImagePullBackOff`, `Unschedulable`, `Evicted`…
- **A container restarting in a loop is always `CrashLoopBackOff`.** Kubernetes only says so from time to time. Otherwise it shows the last exit (`Error`, `OOMKilled`), sometimes for several minutes in a row.
- `last_exit` and `exit_code` explain the exit. `container` names the container at fault.
- `message`: 300 characters at most, and only for `ImagePullBackOff`, `ErrImagePull`, `InvalidImageName`, `ErrImageNeverPull`, `CreateContainerConfigError` and `Unschedulable`. Other messages can quote a command or what the application wrote.

### volumes

`{"namespace": "shop", "name": "data-mysql-0", "phase": "Bound", "class": "scw-bssd", "size": 21474836480, "workloads": [{"kind": "StatefulSet", "name": "mysql"}]}`

`phase`: `Bound`, `Pending` or `Lost`. `workloads` names those that mount the volume, 5 at most.
