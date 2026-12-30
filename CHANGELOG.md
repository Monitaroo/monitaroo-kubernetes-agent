# Changelog

Every published version of the Monitaroo Kubernetes agent has its entry here.

A new feature raises the minor version (0.1.0, then 0.2.0), a fix raises the last number (0.2.1). Pre-releases end with `-rc.1`, `-rc.2` and so on. They have no entry.

## [Unreleased]

## [0.1.0] - 2026-12-30

Your whole Kubernetes cluster in Monitaroo, with a single pod.

### Added

- **The whole cluster at once**: one agent to install, whatever the number of nodes. It watches nodes, workloads, scheduled jobs and volumes.
- **What is broken and why**: pods restarting in a loop with the reason of their last exit, images that cannot be pulled, pods that cannot be scheduled, failed jobs, stuck deployments, nodes that stopped responding.
- **Is the cluster full?** What is reserved and what is really used, for the cluster, each node and each workload. Disk usage is there too, for nodes and volumes.
- **Light**: one measurement every 5 minutes, and the state of the cluster only when it changes or once an hour.
- **Read-only**: the agent cannot change the cluster, read Secrets, ConfigMaps or logs, or open a session in a container. It listens on no port and runs without any privilege.
- **Three ways to install it**: Helm, Terraform or kubectl. Monitaroo writes the command for you.
