# 🏗️ Cluster API Control Plane Provider for Hosted Control Planes

[![Go Report Card](https://goreportcard.com/badge/github.com/teutonet/cluster-api-provider-hosted-control-plane)](https://goreportcard.com/report/github.com/teutonet/cluster-api-provider-hosted-control-plane)
[![License](https://img.shields.io/badge/license-AGPL%20v3-blue.svg)](LICENSE)
[![CLA assistant](https://cla-assistant.io/readme/badge/teutonet/cluster-api-provider-hosted-control-plane)](https://cla-assistant.io/teutonet/cluster-api-provider-hosted-control-plane)

A Kubernetes Cluster API control plane provider that enables management of hosted control planes as first-class
Kubernetes resources. This provider allows you to create and manage highly available Kubernetes control plane components
(API Server, Controller Manager, Scheduler, and etcd) as hosted services, decoupling them from the underlying
infrastructure.

## 🌟 What is a Hosted Control Plane?

Traditional Kubernetes clusters tightly couple the control plane components with worker nodes on the same
infrastructure.
Hosted control planes break this coupling by running control plane components as managed services, offering:

- **Infrastructure Independence**: Control planes run separately from worker nodes
- **Enhanced Reliability**: Dedicated infrastructure for control plane components
- **Simplified Operations**: Automated lifecycle management and upgrades
- **Cost Optimization**: Shared control plane infrastructure across multiple clusters
- **Faster Provisioning**: Pre-provisioned control planes reduce cluster creation time

## 🚀 Key Features

### 🎯 Core Capabilities

- **Multi-Replica Control Plane**: Horizontal scaling for high availability
- **Automated ETCD Management**: Built-in backup/restore with S3 integration
- **Gateway API Integration**: Modern traffic routing and load balancing
- **Certificate Management**: Automated TLS via cert-manager integration
- **OpenTelemetry Observability**: Comprehensive tracing and monitoring
- **Cloud-Native Storage**: S3-compatible backup solutions

### 🔧 Advanced Features

- **Network Policy Support**: Component-based access control with automatic policy generation
  - When [Cilium](https://cilium.io/) is detected, Cilium Network Policies are created instead of vanilla Kubernetes
    Network Policies (recommended)
  - Cilium policies provide enhanced capabilities such as DNS-based filtering, allowing workload pods to communicate
    only with their specific control plane endpoints
  - Falls back to vanilla Kubernetes Network Policies when Cilium is not available

## 🏛️ Architecture

```mermaid
graph TB
    subgraph MC["🏗️ Management Cluster"]
        subgraph HCP["🎛️ Hosted Control Plane"]
            direction TB
            subgraph CP["Control Plane Components"]
                direction LR
                API["📡 API Server"]
                CM["🔧 Controller Manager"]
                SCHED["⏰ Scheduler"]
                API --- CM --- SCHED
            end

            ETCD["💾 ETCD Cluster"]
            CP --- ETCD
        end

        CAPI["🤖 Cluster API"]
        PROVIDER["🏠 HCP Provider"]
    end

    subgraph WC["🔨 Workload Cluster"]
        direction LR
        W1["👷 Worker Node 1"]
        W2["👷 Worker Node 2"]
        WN["👷 Worker Node N"]
        W1 --- W2 --- WN
    end

    HCP -->|"🔑 Kubeconfig"| WC
    CAPI --> PROVIDER
    PROVIDER --> HCP

    style MC fill:#e1f5fe,color:#000
    style HCP fill:#f3e5f5,color:#000
    style WC fill:#e8f5e8,color:#000
    style API fill:#fff3e0,color:#000
    style CM fill:#fff3e0,color:#000
    style SCHED fill:#fff3e0,color:#000
    style ETCD fill:#fce4ec,color:#000
```

## 🛠️ Installation

### Prerequisites

- Kubernetes cluster (management cluster) v1.28+
- Cluster API v1.11+ installed
- cert-manager v1.18+ for certificate management
- Gateway API v1.5+ CRDs installed (`TLSRoute` and `ListenerSet` v1)
- A shared Gateway that allows ListenerSets, or a Gateway with a TLS wildcard listener (see
  [Gateway and DNS Configuration](#gateway-and-dns-configuration))

### Gateway and DNS Configuration

Hosted control planes are reached through a Gateway. There are two ways to set it up.

#### Shared Gateway with ListenerSets (default)

If a `HostedControlPlane` sets no `spec.gateway`, the operator creates a `ListenerSet` per cluster on a shared Gateway,
with two TLS passthrough listeners on port 443 (the API server and the Konnectivity hostname), and attaches the
TLSRoutes to it. The Gateway needs no per-cluster configuration, it only has to allow ListenerSets from the cluster
namespaces:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: ingress-controller
  namespace: ingress
spec:
  gatewayClassName: envoy
  allowedListeners:
    namespaces:
      from: All
  listeners:
    - name: default
      protocol: HTTP
      port: 80
```

The operator finds the Gateway and the domain through these environment variables (see
[Configuration](#configuration)):

- `GATEWAY_NAMESPACE` / `GATEWAY_NAME`: the shared Gateway, default `ingress/ingress-controller`
- `GATEWAY_BASE_DOMAIN`: the endpoint of a cluster is `<cluster-name>.<cluster-namespace>.<GATEWAY_BASE_DOMAIN>`.
  Without it, a `HostedControlPlane` without `spec.gateway` fails to reconcile.

#### Dedicated Gateway (`spec.gateway`)

Set `spec.gateway` to use a Gateway of your own instead. It needs a **TLS listener using a wildcard hostname**, no
ListenerSet is created, and the TLSRoutes attach to that Gateway.

Create a Gateway with a TLS passthrough listener:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: capi
  namespace: capi-system
spec:
  gatewayClassName: your-gateway-class # e.g., cilium, envoy, etc.
  listeners:
    - name: tls-passthrough
      protocol: TLS
      # this is the exposed port, the number here might be different
      # depending on your gateway-api provider
      port: 443
      hostname: "*.clusters.example.com" # Must be a wildcard
      tls:
        mode: Passthrough
      allowedRoutes:
        namespaces:
          from: All
```

**Important**: The listener **must** use:

- `protocol: TLS` (not HTTPS)
- A wildcard hostname (e.g., `*.clusters.example.com`)
- `tls.mode: Passthrough` to allow the API server to terminate TLS

#### DNS Configuration

Configure DNS to resolve the wildcard domain to your Gateway's external IP/hostname.

Each cluster gets an endpoint derived from the wildcard:

```
<cluster-name>.<cluster-namespace>.<wildcard-domain>
```

For example, with hostname `*.clusters.example.com`:

- Cluster `prod` in namespace `clusters` → `prod.clusters.clusters.example.com`
- Cluster `staging` in namespace `team-a` → `staging.team-a.clusters.example.com`

**Konnectivity subdomain**: The Konnectivity server (used for node-to-control-plane communication) requires an
additional `konnectivity.` prefix:

```
konnectivity.<cluster-name>.<cluster-namespace>.<wildcard-domain>
```

This means your DNS setup must handle requests like `konnectivity.prod.clusters.clusters.example.com`. Depending on your
DNS provider, you may need:

- A deeper wildcard record that matches the three-label prefix, for example: `*.*.*.clusters.example.com`
- Or explicit DNS records for each required Konnectivity hostname

### cert-manager Configuration

cert-manager must be configured to enable secret owner reference propagation. This ensures that certificate secrets are
properly garbage collected when the owning Certificate resource is deleted.

For more details, see the [cert-manager documentation on secret owner references](https://cert-manager.io/docs/usage/certificate/#cleaning-up-secrets-when-certificates-are-deleted).

### Install the Provider

```bash
# Install using the latest release
kubectl apply -f https://github.com/teutonet/cluster-api-provider-hosted-control-plane/releases/latest/download/control-plane-components.yaml

# Or install a specific version
kubectl apply -f https://github.com/teutonet/cluster-api-provider-hosted-control-plane/releases/download/v1.5.0/control-plane-components.yaml
```

### Verify Installation

```bash
kubectl get pods -n capi-hosted-control-plane-system
```

## 📖 Usage

### Basic Hosted Control Plane

```yaml
apiVersion: controlplane.cluster.x-k8s.io/v1alpha1
kind: HostedControlPlane
metadata:
  name: my-hosted-control-plane
  namespace: clusters
spec:
  version: v1.33.0
  replicas: 3
  # Optional: without it, the operator's shared Gateway is used through a ListenerSet.
  # See "Gateway and DNS Configuration" section above
  gateway:
    name: capi
    namespace: capi-system
```

### Integration with Cluster API

```yaml
apiVersion: cluster.x-k8s.io/v1beta1
kind: Cluster
metadata:
  name: my-cluster
spec:
  controlPlaneRef:
    apiVersion: controlplane.cluster.x-k8s.io/v1alpha1
    kind: HostedControlPlane
    name: my-hosted-control-plane
  infrastructureRef:
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
    kind: AWSCluster # Or your infrastructure provider
    name: my-aws-cluster
```

## 🔐 Authentication

### clusters OIDC Provider (Management Cluster Tokens)

The provider automatically configures a built-in OIDC authenticator that trusts tokens issued by the **management
cluster's Kubernetes service account issuer** (`https://kubernetes.default.svc.cluster.local`). This lets management
cluster service accounts authenticate directly against workload cluster API servers without any manual OIDC setup.

Tokens validated through this provider receive a username of the form:

```
management-cluster:<subject-claim>
```

For example, a service account token with `sub: system:serviceaccount:clusters:my-sa` would produce the Kubernetes
username `management-cluster:system:serviceaccount:clusters:my-sa`.

#### Using the Default OIDC Provider

To authenticate against a workload cluster using a management cluster service account token, project the token with
one of the accepted audiences:

- `https://kubernetes.default.svc.cluster.local`
- `workload-cluster:<cluster-namespace>/<cluster-name>`

Example projected volume in a management cluster pod:

```yaml
volumes:
  - name: workload-token
    projected:
      sources:
        - serviceAccountToken:
            path: token
            audience: workload-cluster:clusters/my-cluster
            expirationSeconds: 3600
```

Then bind the desired RBAC role to the prefixed username in the workload cluster:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: my-sa-admin
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: management-cluster:system:serviceaccount:clusters:my-sa
```

> **Note**: The issuer URL `https://kubernetes.default.svc.cluster.local` is reserved and cannot be used as a key in
> `spec.oidcProviders`.

#### Management Cluster Requirements

The workload cluster API servers run as pods in the management cluster and initialize this authenticator by fetching
the issuer's discovery document (`/.well-known/openid-configuration`) and its JWKS (`/openid/v1/jwks`) from the
management cluster API server, **without any credentials**. The management cluster therefore has to:

1. use `https://kubernetes.default.svc.cluster.local` as its service account issuer (`--service-account-issuer`, the
   default for kubeadm based clusters). The `iss` claim of the tokens and the `jwks_uri` advertised in the discovery
   document must match this URL;
2. accept anonymous requests on its API server (`--anonymous-auth=true`, the upstream default), or at least on the
   two discovery endpoints when the anonymous authenticator is restricted with an `AuthenticationConfiguration`;
3. allow unauthenticated clients to read the discovery endpoints. Kubernetes only binds the
   `system:service-account-issuer-discovery` ClusterRole to `system:serviceaccounts` by default, so an additional
   binding is needed:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: service-account-issuer-discovery-unauthenticated
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:service-account-issuer-discovery
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: system:unauthenticated
```

If these requirements are not met (for example on RKE2, which sets `--anonymous-auth=false` by default, or on clusters
hardened according to the CIS benchmark), every workload cluster API server logs
`oidc authenticator: initializing plugin: 401 Unauthorized` (or `403 Forbidden`) every 10 seconds and management
cluster tokens are rejected. Other authenticators keep working.

#### Disabling the Management Cluster OIDC Provider

If you don't use management cluster tokens, or can't meet the requirements above, set the `MANAGEMENT_CLUSTER_OIDC`
environment variable of the controller to `false`. The authenticator is then no longer added to the
`AuthenticationConfiguration` of the workload clusters, and their API servers are rolled out with the new
configuration on the next reconciliation. The issuer URL stays reserved in `spec.oidcProviders`.

```bash
kubectl -n capi-hosted-control-plane-system set env \
  deployment/capi-hosted-control-plane-controller-manager MANAGEMENT_CLUSTER_OIDC=false
```

### Custom OIDC Providers

Additional JWT/OIDC authenticators can be configured via `spec.oidcProviders`. The map key is the issuer URL.

```yaml
spec:
  oidcProviders:
    https://sso.example.com:
      audiences:
        - my-workload-cluster
      claimMappings:
        username: claims.email
        groups: claims.groups
      claimValidationRules:
        - expression: claims.email_verified == true
          message: email must be verified
```

Each provider supports:

| Field                  | Required | Description                                                            |
| ---------------------- | -------- | ---------------------------------------------------------------------- |
| `audiences`            | Yes      | Accepted `aud` claim values (at least one must match)                  |
| `claimMappings`        | Yes      | CEL expressions mapping token claims to `username` and `groups`        |
| `certificateAuthority` | No       | PEM-encoded CA bundle for verifying the provider's TLS certificate     |
| `claimValidationRules` | No       | CEL expressions that must evaluate to `true` for the token to be valid |

## 🔑 RBAC for Users

The release manifest ships two aggregated ClusterRoles so that subjects bound to the builtin `view`, `edit` or `admin`
ClusterRoles can access `HostedControlPlane` and `HostedControlPlaneTemplate` resources without additional RBAC:

- `capi-hosted-control-plane-hostedcontrolplane-viewer` is aggregated into `view` and grants read access to
  `hostedcontrolplanes`, `hostedcontrolplanes/status`, `hostedcontrolplanes/scale` and `hostedcontrolplanetemplates`.
- `capi-hosted-control-plane-hostedcontrolplane-editor` is aggregated into `edit` and `admin`. It grants the same read
  access plus write access to `hostedcontrolplanes`, `hostedcontrolplanes/scale` and `hostedcontrolplanetemplates`.

`edit` and `admin` do not inherit `view`, which is why the editor role carries the read verbs as well.
Note that write access to a `HostedControlPlane` includes the free-form component `args`, audit webhook settings and
secret mounts, so it should be treated as privileged.
To not ship the roles, remove `./rbac-aggregation.yaml` from `config/kustomization.yaml` or patch them out when building.

## 🎛️ Configuration

### Environment Variables

| Variable                      | Description                      | Default                               |
| ----------------------------- | -------------------------------- | ------------------------------------- |
| `LEADER_ELECTION`             | Enable leader election           | true                                  |
| `WEBHOOK_CERT_DIR`            | Directory for webhook certs      | /tmp/k8s-webhook-server/serving-certs |
| `MAX_CONCURRENT_RECONCILES`   | Max concurrent reconciles        | 10                                    |
| `CONTROLLER_NAMESPACE`        | Namespace for the controller     |                                       |
| `LOG_FORMAT`                  | Log format (json or text)        | json                                  |
| `LOG_LEVEL`                   | Log level (debug, info, etc.)    | info                                  |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OpenTelemetry collector endpoint | -                                     |
| `MANAGEMENT_CLUSTER_OIDC`     | Trust management cluster tokens  | true                                  |
| `GATEWAY_NAMESPACE`           | Namespace of the shared Gateway  | ingress                               |
| `GATEWAY_NAME`                | Name of the shared Gateway       | ingress-controller                    |
| `GATEWAY_BASE_DOMAIN`         | Base domain of cluster endpoints | -                                     |

## 📈 Monitoring

If the [Prometheus Operator](https://prometheus-operator.dev/) CRDs are installed, the components we run for a cluster
are scraped automatically:

- **konnectivity server** (management cluster): `PodMonitor`
- **kube-apiserver** (management cluster): `PodMonitor` with an allowlist, about 15 of the ~16k-46k series per pod are
  kept: the egress dialer (`apiserver_egress_dialer_dial_*`, the apiserver's dials to konnectivity, so failures like
  "No agent available" are visible), `apiserver_current_inflight_requests` and `apiserver_request_total` for
  `pods/exec|log|attach|portforward` and all 5xx except the health check endpoints (`/readyz`, `/livez`, `/healthz`). The endpoint is authenticated, the client certificate below is used and
  needs `get` on `/metrics` in the workload cluster.
- **konnectivity agent** and **CoreDNS** (workload cluster): `ScrapeConfig`s that discover the pods through the internal
  apiserver Service and scrape them through the pod proxy of the apiserver, so the pod network of the workload cluster
  does not need to be reachable. The credential is a client certificate issued from the cluster CA
  (user `control-plane-metrics`), which is only allowed to `get`, `list` and `watch` pods and to `get` `pods/proxy` in
  `kube-system`, and to `get` `/metrics`. The workload cluster network policies allow the proxy to reach the metrics ports.

All metrics carry the labels `capi_cluster_name` and `capi_cluster_namespace`, so they can be told apart from the
metrics of the management cluster.

The monitors need the labels your Prometheus selects (`podMonitorSelector`, `scrapeConfigSelector`). If there is exactly
one `Prometheus` in the management cluster they are derived from it, otherwise set them explicitly. The namespace
selectors of the Prometheus must allow the namespace of the HostedControlPlane.

```yaml
spec:
  monitoring:
    prometheus:
      # disabled: true
      monitorLabels:
        release: kube-prometheus-stack
```

The `MonitoringReady` condition says why monitoring is not set up (no CRDs, no or multiple Prometheus, ...). It never
blocks anything and is not part of `Ready`.

The metrics of the operator itself are exposed by a `ServiceMonitor` that is not part of the release manifests, enable
`./prometheus` in [`config/kustomization.yaml`](config/kustomization.yaml) to build it. The metrics endpoint
authenticates its callers, so the service account of the Prometheus needs to be allowed to `get` the non resource URL
`/metrics`.

## 🧪 Development

### Prerequisites

- Go 1.25+
- kubectl
- [Task](https://taskfile.dev) (for building and testing)

### Build and Test

```bash
# Build the project
task build

# Run tests
task test

# Run linting
task lint

# Generate manifests
task manifests

# Full CI pipeline
task ci
```

### Local Development

```bash
# have CAPI installed
task manifests
kubectl apply -f ./build/control-plane-components.yaml
task dev
# Run the controller locally within you IDE (.run for IDEA provided)
```

## 🤝 Contributing

We welcome contributions! Please see our [Contributing Guide](CONTRIBUTING.md)
for details on:

- Code of Conduct
- Development process
- Pull request guidelines
- Issue reporting

### Development Workflow

1. Fork the repository
2. Create a feature branch (`git switch -c feature/amazing-feature`)
3. Make your changes
4. Run tests and linting (`task ci`)
5. Commit your changes (`git commit`)
6. Push to the branch (`git push fork feature/amazing-feature`)
7. Open a Pull Request (`gh pr create` is amazing!)

## 📋 Compatibility

| Component    | Version |
| ------------ | ------- |
| Kubernetes   | v1.28+  |
| Cluster API  | v1.11+  |
| cert-manager | v1.18+  |
| Gateway API  | v1.5+   |
| Go           | 1.25+   |

## 🛣️ Roadmap

- [x] **Enhanced Monitoring**: Prometheus metrics
- [ ] **Auto-Scaling**: Dynamic control plane scaling based on load

## 🆘 Support

- **GitHub Issues**: [Report bugs or request features](https://github.com/teutonet/cluster-api-provider-hosted-control-plane/issues)
- **Discussions**: [Community discussions and Q&A](https://github.com/teutonet/cluster-api-provider-hosted-control-plane/discussions)

## 📫 Contact

[kubernetes@teuto.net](mailto:kubernetes@teuto.net)

## 📄 License

This project is licensed under the GNU Affero General Public License v3.0 -
see the [LICENSE](LICENSE) file for details - with an additional permission:
software that only uses the Kubernetes API resources (CRDs) and the API Go types of this project does not
have to be open source. Modifications of the project itself stay AGPL-3.0, including the obligation to offer the source
to users of a modified version over the network. See [LICENSE-EXCEPTION](LICENSE-EXCEPTION) for the exact terms.

SPDX identifier: `AGPL-3.0-or-later WITH AdditionRef-HCP-Interface-Exception`

---

<div align="center">

**Built with ❤️ by the [teuto.net](https://teuto.net) team**

[⭐ Star us on GitHub](https://github.com/teutonet/cluster-api-provider-hosted-control-plane) • [🐛 Report Issues](https://github.com/teutonet/cluster-api-provider-hosted-control-plane/issues) • [💬 Join Discussions](https://github.com/teutonet/cluster-api-provider-hosted-control-plane/discussions)

</div>
