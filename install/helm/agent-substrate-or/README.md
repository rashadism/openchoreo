# Agent Substrate on OpenChoreo

Runs stateful, per-session workloads such as agents on [Agent Substrate](https://ate.dev), managed through OpenChoreo. Each session of an agent gets its own sandbox, which is suspended while idle and restored on the next call.

The chart installs three things in a data plane:

- The `AteTemplate` CRD, which describes one agent in one environment.
- `ateor-controller`, which turns each `AteTemplate` into an Agent Substrate atespace and actor templates.
- `ateor-gateway`, which callers reach agents through. It keeps sessions, checks that a caller belongs to the agent's project, and suspends idle sessions.

## Install

### Prerequisites

- Kubernetes 1.37 or later.
- Agent Substrate, with its credential provider enabled. Installing it is not part of this chart.
- A Postgres database, and a Secret in the release namespace that holds its connection string.
- An OpenChoreo control plane that knows the `ate` workload type.

### Let both components into Agent Substrate

Agent Substrate has to accept `ateor-controller` on its API and `ateor-gateway` on its API and router. With the namespace `openchoreo-agent-substrate`, set these values on the Agent Substrate chart:

```yaml
ateApi:
  authorization:
    bootstrapOwners:
      - spiffe://cluster.local/ns/openchoreo-agent-substrate/sa/ateor-controller
atenetRouter:
  ingressAllowedSPIFFEIDs:
    - spiffe://cluster.local/ns/openchoreo-agent-substrate/sa/ateor-gateway
```

Keep the entries you already have in both lists. Then create the namespace and label it, since Agent Substrate's API admits only namespaces that carry this label. Give the chart a namespace of its own: anything that can run a pod as `ateor-controller` there can do anything in Agent Substrate.

```bash
kubectl create namespace openchoreo-agent-substrate
```

```bash
kubectl label namespace openchoreo-agent-substrate ate.dev/api-access=true
```

### Install the chart

```bash
helm upgrade --install agent-substrate-or install/helm/agent-substrate-or --namespace openchoreo-agent-substrate --set postgres.connectionStringSecretRef.name=<secret>
```

The Secret holds the connection string under the key `connection-string`. Both components create their tables on first start.

Helm does not update a chart's CRDs. When upgrading, apply them first:

```bash
kubectl apply --server-side -f install/helm/agent-substrate-or/crds/
```

Two things about the Agent Substrate install matter for isolation between projects:

- Every project's agents leave through the same egress gateway, and only each session's egress policy keeps them apart. Do not give anyone else edit access to atespaces on an install that OpenChoreo uses.
- `ateor-controller` keeps one entry per project environment in the credential provider's policy ConfigMap. It puts its entries back if an upgrade of Agent Substrate resets the file, within five minutes.

### Apply the platform types

The project type and the agent component type are control plane resources, so they are applied to the control plane and are not part of the chart. Examples are in [substrate-openchoreo-samples](https://github.com/rashadism/substrate-openchoreo-samples/tree/main/samples/platform). From a checkout of that repository:

```bash
kubectl apply -f samples/platform/
```

- `ClusterProjectType/with-agents` gives each environment of a project a pool of Agent Substrate workers, in a namespace of its own, and lets agents call the project's components. Set `workerImage` to the worker image of your Agent Substrate install. It also puts the label `ate.openchoreo.dev/atespace` on the project's namespace. A project type of your own needs that label too, or its components get no token for `ateor-gateway`.
- `ClusterComponentType/agent` renders an `AteTemplate` and a Service that is an alias of `ateor-gateway`. If you install the chart in another namespace, change the alias's `externalName` to match.
- `ClusterAuthzRole/agent-session-viewer` and `agent-session-operator` hold the actions for managing sessions. Bind them to the people who operate agents.

### Let OpenChoreo's API manage sessions

OpenChoreo's API reaches `ateor-gateway` through the data plane's cluster agent. Two settings turn that on, and without them the session endpoints answer 501.

On the data plane chart, point the cluster agent at the gateway:

```yaml
clusterAgent:
  agentSubstrate:
    gatewayURL: http://ateor-gateway-admin.openchoreo-agent-substrate.svc.cluster.local
```

On the control plane chart, serve the endpoints:

```yaml
openchoreoApi:
  config:
    agentSubstrate:
      enabled: true
```

`ateor-gateway` admits only the cluster agent there. It accepts a ServiceAccount token issued for it alone, and only from the cluster agent's own pod. If the cluster agent runs under another name or namespace than the data plane chart's defaults, set `clusterAgent.serviceAccount` and `clusterAgent.podLabels` on this chart to match.

The call from the cluster agent to `ateor-gateway` stays inside the cluster and is not encrypted. The chart's NetworkPolicy keeps other pods away from the management port, which needs a CNI that enforces network policies.

## Declaring an agent

An agent is a Component of type `ate/agent` in a project of type `with-agents`. [`samples/demo`](https://github.com/rashadism/substrate-openchoreo-samples/tree/main/samples/demo) in the samples repository has a project with two agents, a regular service and a component that calls an agent.

The image must be pinned by digest. One built from source by the build workflows in `samples/getting-started` already is. CPU, memory and durations are written as strings, such as `"1"`, `512Mi` and `10m`. An agent's container has to:

- Serve HTTP on port 80.
- Keep what should survive a sleep under the state path, `/workspace` unless set otherwise. Unless the state level is `memory`, every wake starts a new process.
- Stay alive on SIGTERM.
- Start without the network. The first start of a revision has none, and the files it writes under the state path are copied into every session.
- Call only declared hosts, over HTTPS, and trust the CA bundle the platform mounts. The common CA environment variables point at it. Only outside hosts can be declared. Components of the agent's own project are reachable without declaring them, and nothing else in the cluster is.

`state.level` sets what a sleep keeps. `files`, the default, keeps the state path. `rootfs` also keeps what the container wrote elsewhere on its filesystem, apart from `/tmp` and `/dev/shm`, which are held in memory. `memory` also keeps the running process, so a wake continues where the agent stopped. Three things are different at `memory`:

- Every session starts as a copy of the process from the revision's first start. Create whatever must differ between sessions, such as ids, random seeds and connections, when the first request arrives.
- A wake can still start a new process, for example when no worker that can restore the memory has room, or after an upgrade of Agent Substrate. Keep what the agent cannot lose under the state path at every level.
- Connections that were open before a sleep are gone after it, so reconnect on the next use.

## Calling an agent

A component that depends on an agent gets the agent's address the usual way, through `dependencies` on its Workload. Only components and agents of the same project environment can use it.

To start or manage a session, a component sends a Kubernetes ServiceAccount token issued for `ateor-gateway`. The chart's admission policy mounts that token in the containers of every component pod of a project whose namespace has the `ate.openchoreo.dev/atespace` label, and sets `ATE_TOKEN_FILE` to its path. Init containers do not get it, and a container that already sets the variable keeps its own value. No ComponentType has to change. Kubernetes renews the file, so read it for each call. A pod that was already running when the chart was installed gets the token when it restarts. The audience, the mount path and the variable name are chart values under `componentToken`.

A session is started with an explicit call. `requestId` is chosen by the caller, and the same caller sending the same one again gets the same session. Once that session is deleted or has failed, the same `requestId` starts a new one:

```bash
curl -X POST -H "Authorization: Bearer $(cat $ATE_TOKEN_FILE)" -d '{"requestId": "user-42"}' $AGENT_URL/_ate/v1alpha1/sessions
```

Every other call names its session in the `X-Session-Id` header and goes to the session's sandbox, which is woken if it was asleep. These calls carry no token:

```bash
curl -H "X-Session-Id: $SESSION" $AGENT_URL/anything
```

If the sandbox cannot be woken, for example because no worker is free, the call answers 503. Wait and send it again.

| Call | Does |
|---|---|
| `POST /_ate/v1alpha1/sessions` | Starts a session |
| `GET /_ate/v1alpha1/sessions/{id}` | Returns the session and whether it is running or suspended |
| `POST /_ate/v1alpha1/sessions/{id}/suspend` | Suspends it now |
| `POST /_ate/v1alpha1/sessions/{id}/wake` | Wakes it now |
| `DELETE /_ate/v1alpha1/sessions/{id}` | Deletes it with its saved state |

Only the component that started a session can suspend or delete it here. Operators can do both through OpenChoreo's API, described under [Managing sessions](#managing-sessions).

The full contract is in [`openapi/ateor-gateway-api.yaml`](../../../openapi/ateor-gateway-api.yaml), with the request and response shapes and the error codes. Use it to generate a client in your language. The API is `v1alpha1` and may still change.

## Agents calling agents

An agent that calls another agent adds the header `X-Actor-Token` with any value. Agent Substrate replaces the value with a token that identifies the calling session, and `ateor-gateway` refuses the call without it. An agent can suspend its own session with `POST http://ateor-gateway.openchoreo-agent-substrate.svc.cluster.local/_ate/v1alpha1/session/suspend` and the same header.

## Logs

An agent has no pod of its own, so its logs are found by the name of its actor template.
`ateor-controller` names each one after what the agent belongs to: `comp-<component UID>-<revision>`
for a component, `res-<resource UID>-<revision>` for a resource, and `ate-<AteTemplate UID>-<revision>`
for an `AteTemplate` that belongs to neither. Agent Substrate writes that name on every
line a session prints, and a logs module that supports it turns the name back into the
owner's label. The OpenSearch logs module does.

The kinds of owner are a list built into the controller. To use another list, mount a
file in the same form as [`owners.yaml`](../../../internal/ateor/controller/owners.yaml)
and pass its path with `--owners-file`.

## Managing sessions

Operators manage an agent's sessions through OpenChoreo's API, on the release binding of the component in an environment:

| Call | Does | Action needed |
|---|---|---|
| `GET /api/v1alpha1/namespaces/{ns}/releasebindings/{name}/atetemplate` | Returns the agent's revisions and how many sessions are on each | `atesession:view` |
| `GET /api/v1alpha1/namespaces/{ns}/releasebindings/{name}/sessions` | Lists the sessions, newest first | `atesession:view` |
| `GET .../sessions/{id}` | Returns one session | `atesession:view` |
| `POST .../sessions/{id}/suspend` | Suspends it now | `atesession:update` |
| `POST .../sessions/{id}/wake` | Wakes it now | `atesession:update` |
| `DELETE .../sessions/{id}` | Deletes it with its saved state | `atesession:delete` |

Each also needs `releasebinding:view`. The actions can be limited to an environment in a role binding, like the other component actions. A binding that already limits a role with every action to some environments has to name `atesession:*` in its conditions too.

A session that does not exist answers 404. A component with no agent running in the environment yet and a session that is busy answer 409 with the reason. A data plane that is handling too many session calls, has no worker free to wake a session on, or is not connected answers 429 with `Retry-After` and the reason. A session whose sandbox crashed answers 409 on wake. One that did not answer in time answers 504, and the change may still complete, so read the session again before repeating it.

## Local setup

[substrate-openchoreo-samples](https://github.com/rashadism/substrate-openchoreo-samples) has a script that sets up one k3d cluster with Agent Substrate, OpenChoreo and this chart, and a demo project to try.
