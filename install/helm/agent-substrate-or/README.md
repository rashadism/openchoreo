# Agent Substrate on OpenChoreo

Runs stateful, per-session workloads such as agents on [Agent Substrate](https://ate.dev), managed through OpenChoreo.

The Helm chart will live in this folder. Today it has the local setup only.

## Local setup

The local setup is one k3d cluster running Agent Substrate and OpenChoreo side by side.

### Prerequisites

- Docker 20.10+. Tested with 6 CPUs and 14 GB of memory given to Docker.
- k3d 5.8+
- kubectl 1.37+
- Helm 3.12+
- curl, jq and openssl

### Install

From the root of an OpenChoreo checkout:

```bash
install/helm/agent-substrate-or/local/install.sh --version latest-dev --with-build
```

The script creates the cluster, installs Agent Substrate, then runs [`install/k3d/k3d-install.sh`](../../k3d/k3d-install.sh) to install OpenChoreo. Options are passed on to that script, so `--with-observability`, `--without-portal` and `--cluster-name` work as they do there. `--version latest-dev` installs the OpenChoreo charts built from `main`, and `--with-build` adds the registry that locally built agent images are pushed to.

You can run it again. It skips the steps that are already done.

### Check

```bash
kubectl --context k3d-openchoreo get pods -n ate-system
```

Every pod should be `Running`, apart from the completed `rustfs-bucket-init` job.

The script downloads `kubectl-ate`, Agent Substrate's CLI, and prints its path when it finishes. To list worker pools and sessions:

```bash
kubectl-ate --context k3d-openchoreo get workers
kubectl-ate --context k3d-openchoreo get actors -a <atespace>
```

### Agent images

Agent Substrate pulls agent images itself and accepts only images pinned by digest. Push an image to the cluster's registry from your machine:

```bash
docker push localhost:10082/my-agent:dev
```

Then refer to it as `localhost:10082/my-agent@sha256:<digest>`. Agent Substrate fetches it from the same registry.

### Remove

```bash
k3d cluster delete openchoreo
```

## Agent Substrate version

Agent Substrate does not publish Helm charts yet. The charts and images used here are built from [agent-substrate/substrate#4149](https://github.com/agent-substrate/substrate/pull/4149), which adds them upstream, at the commit set in `local/install.sh`. Set `SUBSTRATE_REGISTRY` to pull them from another registry.
