# Monitaroo Kubernetes Agent

[![CI](https://github.com/Monitaroo/monitaroo-kubernetes-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/Monitaroo/monitaroo-kubernetes-agent/actions/workflows/ci.yml)

Official [Monitaroo](https://monitaroo.com) agent for Kubernetes clusters. One read-only pod watches the whole cluster: nodes, workloads, scheduled jobs and volumes.

> **Pre-release.** Kubernetes clusters are not available in Monitaroo yet, so the agent cannot register for now. You can already run its `collect` command to see what it reads.

## What it reports

- **What is broken and why**: pods restarting in a loop with the reason of their last exit, images that cannot be pulled, pods that cannot be scheduled, failed jobs, stuck deployments, nodes that stopped responding.
- **How full the cluster is**: CPU and memory reserved and actually used, for the cluster, each node and each workload, plus the disk usage of nodes and volumes.

The agent reads the state of the cluster every minute and only sends it when something changed, or once an hour. It measures usage every 5 minutes.

## Security

- **It takes no orders.** The agent pushes its data and acts on nothing but the HTTP status of the answers. It listens on no port.
- **It only reads.** Its permissions are listed in [chart/templates/rbac.yaml](chart/templates/rbac.yaml). It has no access to Secrets, ConfigMaps or logs. It cannot run a command in a container, nor change anything in the cluster.
- **It runs without privileges**: non-root user, read-only file system, no Linux capability. It fits in a namespace that enforces the `restricted` Pod Security Standard.
- **It is small.** The image holds one static binary and the public certificate authorities. The Go code has no third-party dependency.

What leaves the cluster: the names and state of nodes, workloads, pods and volumes, the names of container images, resource requests, limits and usage, and the characteristics of nodes (versions, machine type, zone). For image and scheduling problems, the message from Kubernetes is sent too.

What never leaves it: Secrets, ConfigMaps, logs, environment variables, commands and annotations. Kubernetes includes the last three in the description of pods. The agent drops them as it reads.

Every field is described in [docs/protocol.md](docs/protocol.md).

## Installation

You need Kubernetes 1.25 or later and the token of your Monitaroo team, which starts with `mtt_`.

```bash
git clone https://github.com/Monitaroo/monitaroo-kubernetes-agent.git
cd monitaroo-kubernetes-agent
```

### With Helm

```bash
helm install monitaroo-agent ./chart \
  --namespace monitaroo --create-namespace \
  --set token=mtt_your_team_token
```

### With kubectl

The token goes into a Secret that you create yourself. `make dist` writes the manifest and needs Helm on your machine.

```bash
make dist
kubectl create namespace monitaroo
kubectl -n monitaroo create secret generic monitaroo-agent --from-literal=token=mtt_your_team_token
kubectl apply -f dist/monitaroo-agent-<version>.yaml
```

### See what the agent sends

This prints a full report and sends nothing:

```bash
kubectl -n monitaroo exec deploy/monitaroo-agent -- /monitaroo-kubernetes-agent collect
```

The pod has to be running. During the pre-release, set `apiUrl` to an address that answers nothing, such as `http://127.0.0.1:9`: the agent keeps retrying and its pod stays up.

### Uninstall

```bash
helm -n monitaroo uninstall monitaroo-agent                 # installed with Helm
kubectl delete -f dist/monitaroo-agent-<version>.yaml       # installed with kubectl
kubectl delete namespace monitaroo
```

Then delete the cluster in Monitaroo.

## Configuration

| Helm value | Default | Purpose |
|---|---|---|
| `token` | | Team token. It is only used to register the cluster. |
| `existingSecret` | | Name of a Secret to use instead of `token`, `name`, `project` and `environment`. It holds the same keys, only `token` is required. |
| `name` | | Name of the cluster in Monitaroo. |
| `project` | | Number of the Monitaroo project the cluster goes into. |
| `environment` | | `local`, `dev`, `staging`, `preproduction` or `production`. |
| `apiUrl` | `https://api.monitaroo.com` | Address of the Monitaroo API. |
| `kubelet.insecureTLS` | `false` | Accept nodes whose kubelet certificate is not signed by the cluster. |
| `resources` | 10m CPU and 48Mi requested, 128Mi limit | Resources of the pod. |

`name`, `project` and `environment` only apply when the cluster is created in Monitaroo. The other values are in [chart/values.yaml](chart/values.yaml).

## Troubleshooting

Start with the logs of the agent:

```bash
kubectl -n monitaroo logs deploy/monitaroo-agent
```

- **A kubelet certificate is refused.** Some clusters do not sign the certificates of their kubelets. Set `kubelet.insecureTLS` to `true` to accept them. Usage is missing for these nodes until then, the rest still works.
- **The team token is rejected.** Copy the current token from Monitaroo and run the installation again. Monitaroo recognizes the cluster and does not create a second one.

## Resource usage

Measured on a single-node k3s cluster running 109 pods: 14 MB of memory and 132 ms of CPU time every 5 minutes.

Outgoing traffic is about 0.5 MB per day for 3 nodes, 42 workloads and 8 volumes. This figure is calculated, not measured.

## Development

Go is not required. Without it, the Makefile uses the official `golang` Docker image.

```bash
make test      # go vet and unit tests
make coverage  # figure of the next section
make e2e       # the agent in a real, disposable Kubernetes (k3s), needs Docker and Helm
make dist      # Helm chart and kubectl manifest in dist/
```

The end-to-end test installs the chart in a `restricted` namespace, facing a fake API. It checks granted and denied permissions, the reported state, the usage figures and that no secret is ever sent. Its traces are in `test/e2e/out/`. Set `KEEP=1` to keep the containers and look around.

Messages of the agent are in English. Code comments are in French.

| Folder | Purpose |
|---|---|
| `cmd/monitaroo-kubernetes-agent` | `run`, `collect` and `version` commands |
| `internal/kube` | reads the Kubernetes API and the kubelet of each node |
| `internal/cluster` | state of the cluster, 5-minute measurements, main loop |
| `internal/sections` | decides when each part of the state is due |
| `internal/client` | sends reports to Monitaroo |
| `internal/protocol` | messages of the protocol |
| `chart` | Helm chart |
| `test` | fake API and end-to-end test |

### Test coverage

Measured on December 29, 2026 over the statements of `cmd/` and `internal/` (`make coverage`, 34 tests passing).

| Tests | Coverage |
|---|---|
| Unit (`go test`) | 94.5% |
| End-to-end (`make e2e`, 45 checks passing) | not measured |
| **Total** | **94.5%** |

### Releasing

The agent, its image and its chart share one version, set in `chart/Chart.yaml` (`version` and `appVersion`).

1. Change the version: minor for a new feature, patch for a fix. A pre-release ends with `-rc.1`, `-rc.2` and so on.
2. In [CHANGELOG.md](CHANGELOG.md), rename `[Unreleased]` to `[x.y.z] - date` and open a new empty section. A pre-release has no entry.
3. Commit, then push the `v<version>` git tag. The CI builds the image for amd64 and arm64 and publishes it to `ghcr.io`.

A published version never changes: the CI refuses to overwrite an existing image. GitHub creates the image as private the first time. Make it public once, in the settings of the package.

## License

Apache License 2.0, see [LICENSE](LICENSE).
