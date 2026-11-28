# Karpenter provider for CBWS

A [Karpenter](https://karpenter.sh) cloud provider that creates and deletes
[CBWS](https://cbws.cloud) compute machines for a Kubernetes cluster.

Status: prototype. The end-to-end test scales a real cluster up and down on
every change, but the APIs it uses are `v1alpha1` and can change.

## How it works

- **Instance types** come from the CBWS machine types: one instance type per
  machine type name, with one on-demand offering per zone. An offering is
  unavailable while its machine type is out of stock.
- **Prices** are per family: an hourly price per vCPU and per GiB of memory.
  Until prices can be read from an API, they come from the chart's `pricing`
  values. Machine types of a family without a price are not offered, unless
  a default price is set.
- **Create** picks the cheapest available offering that matches the
  NodeClaim, creates a bootstrap token, and creates a machine whose userdata
  joins the cluster with `kubeadm join`. The kubelet registers with the
  provider ID `cbws://<project>/<machine>` and the `karpenter.sh/unregistered`
  taint. The token is deleted once the node has registered.
- **Drift**: Karpenter replaces a node, within the NodePool's disruption
  budgets, when its machine would be created differently now. That is when
  the node class's `image`, `serviceAccount` or `createMetadata` changed
  (`NodeClassDrift`), or when `image` resolves to another image
  (`ImageDrift`). With `{version}` in the image, a cluster upgrade replaces
  the nodes with ones of the new version. A change of `sshKeys` does not
  replace nodes.
- **Nodes** are initialized by the
  [CBWS cloud controller manager](https://github.com/Marlinc/cbws-cloud-controller-manager),
  which uses the same provider IDs.

CBWS machines have no labels, so the provider recognizes its machines by a
name prefix (`cbws.machinePrefix`, default `karpenter-`). Use a project per
cluster, or a prefix per cluster.

## Requirements

- **A kubeadm cluster.** The provider reads `kube-public/cluster-info` and
  creates bootstrap tokens. CBWS managed Kubernetes clusters are kubeadm
  clusters, and so is a cluster you set up yourself with kubeadm.
- **Machines must reach the API server** at the address in `cluster-info`.
  For a cluster on a private network, the machines must be created on that
  network (see `createMetadata` below).
- **The CBWS cloud controller manager.** Without it, new nodes keep the
  `node.cloudprovider.kubernetes.io/uninitialized` taint.
- **A node image** with kubeadm and the kubelet installed, or a plain Ubuntu
  image, in which case the machines install them at boot.
- **A CBWS service account** for the controller that can create and delete
  machines in the project.

## Installation

### 1. A service account for the controller

Create a service account in the project and give it access to machines:

```sh
cbws -p <project> iam service-accounts create karpenter
cbws -p <project> projects add-member serviceAccount karpenter@<project>.iam-sa.cbws.xyz --role roles/owner
```

Store a key of it as a Kubernetes secret in the namespace Karpenter will run
in. The chart mounts it into the controller:

```sh
cbws -p <project> iam service-accounts keys create karpenter@<project>.iam-sa.cbws.xyz --output key.json
kubectl create namespace karpenter
kubectl -n karpenter create secret generic cbws-karpenter --from-file=credentials.json=key.json
rm key.json
```

To do without a key, see [Workload identity federation](#workload-identity-federation).

### 2. The CBWS cloud controller manager

Install it as its README describes. In a cluster whose other nodes belong to
another cloud controller manager, as in a CBWS managed cluster, set
`disableNodeNameFallback: true` in its cloud config, so that it only handles
nodes with a `cbws://` provider ID and leaves the other nodes alone.

### 3. Karpenter

Install the chart of a release from the CBWS registry. It is public, so no
login is needed:

```sh
helm install karpenter oci://nl-ein.registry.cbws.cloud/playground/karpenter/karpenter-chart \
  --version 0.1.1 \
  --namespace karpenter \
  --set cbws.project=<project> \
  --set cbws.credentials.existingSecret=cbws-karpenter
```

The chart installs the CRDs (Karpenter's NodePool, NodeClaim and NodeOverlay,
and CBWSNodeClass), the RBAC, and the controller with two replicas and leader
election. The image is public, so no pull secret is needed. See
[`values.yaml`](charts/karpenter-provider-cbws/values.yaml) for prices,
resources and scheduling. Set your prices, so that Karpenter compares machine
type families by cost:

```yaml
pricing:
  families:
    g4: {vcpuHour: 0.01, memGiBHour: 0.005}
```

### 4. A node class and a node pool

Start from [`examples/`](examples) and adjust:

- `image`: the node image. CBWS has one per Kubernetes version,
  `projects/undercloud/images/kubernetes-{version}`, where `{version}`
  becomes the cluster's version.
- `createMetadata`: the gRPC metadata a machine needs to land on the
  cluster's private network. Leave it empty for machines with public
  addresses.
- The NodePool's requirements, limits and, for Cilium, the startup taint
  (see below).

```sh
kubectl apply -f examples/nodeclass.yaml -f examples/nodepool.yaml
kubectl get cbwsnodeclasses,nodepools
```

Both should be `Ready`. A pod that does not fit on the existing nodes now
makes Karpenter create a machine.

### CBWS managed Kubernetes or a cluster of your own

| | CBWS managed cluster | Your own kubeadm cluster |
|---|---|---|
| Other nodes | Node pools of the managed cluster, initialized by another cloud controller manager | Your control plane and any nodes you created |
| Cloud controller manager | Run the CBWS one next to the existing one, with `disableNodeNameFallback: true` | The CBWS one, for all nodes |
| Machines | On the cluster's private network, through `createMetadata` | Anywhere the API server is reachable from |
| Node image | `projects/undercloud/images/kubernetes-{version}` | `projects/undercloud/images/kubernetes-{version}`, or a plain Ubuntu image or family |
| Controller access to the API | In-cluster, as usual | In-cluster, as usual |

Keep managed node pools and Karpenter NodePools apart, with their own labels
or taints, so that two autoscalers do not act on the same workloads.

### Cilium

Cilium taints a new node with `node.cilium.io/agent-not-ready` until its agent
runs. Karpenter does not know this taint, so it thinks pending pods cannot go
on the new node and starts another one. Declare the taint as a startup taint
in the NodePool, as the example does:

```yaml
spec:
  template:
    spec:
      startupTaints:
        - key: node.cilium.io/agent-not-ready
          value: "true"
          effect: NoExecute
```

### Workload identity federation

Instead of a key, the controller can exchange the token of its Kubernetes
service account for a token of the CBWS service account, through the CBWS
Security Token Service. This is optional and takes more setup than a key.

Let a workload identity pool trust the cluster's service account issuer. CBWS
does not fetch the keys itself, so upload the cluster's JWKS:

```sh
kubectl get --raw /.well-known/openid-configuration | jq -r .issuer   # the issuer
kubectl get --raw /openid/v1/jwks > cluster-jwks.json

cbws -p <project> sts workload-identity-pools create kubernetes
cbws -p <project> sts workload-identity-pools providers create <cluster> --pool kubernetes \
  --issuer-uri <issuer> \
  --attribute-mapping subject=assertion.sub \
  --attribute-condition 'assertion.sub == "system:serviceaccount:karpenter:karpenter"' \
  --jwks-file cluster-jwks.json
```

Kubeadm clusters share the default issuer
`https://kubernetes.default.svc.cluster.local`, so use one provider per
cluster: the JWKS tells them apart. Upload the JWKS again when the cluster's
service account signing key changes.

Let the federated subject of the controller act as the CBWS service account.
Federated subjects use the project's unique ID, which
`cbws projects get <project> -f json` shows as `uniqueId`:

```sh
cbws -p <project> iam service-accounts add-member karpenter federated \
  "projects/<project-unique-id>/workloadIdentityPools/kubernetes/subject/system:serviceaccount:karpenter:karpenter"
```

Then install the chart with these values instead of `cbws.credentials`:

```sh
--set cbws.workloadIdentity.provider=projects/<project>/workloadIdentityPools/kubernetes/providers/<cluster> \
--set cbws.workloadIdentity.serviceAccount=karpenter@<project>.iam-sa.cbws.xyz
```

The chart's release name and namespace determine the subject: with release
`karpenter` in namespace `karpenter`, the service account is
`system:serviceaccount:karpenter:karpenter`.

## CBWSNodeClass

| Field | Meaning |
|---|---|
| `image` | Required. Image or image family. `{version}` becomes the cluster version. |
| `createMetadata` | gRPC metadata sent with every `CreateMachine` call. |
| `serviceAccount` | Email of the service account the machines run as. |
| `sshKeys` | Public keys for the image's default user. |

## Configuration

The chart sets these environment variables on the controller:

| Environment variable | Chart value | Meaning |
|---|---|---|
| `CBWS_PROJECT` | `cbws.project` | Required. The project to create machines in. |
| `CBWS_MACHINE_PREFIX` | `cbws.machinePrefix` | Prefix of the machine names. Default `karpenter-`. |
| `CBWS_PRICING_FILE` | `pricing` | Prices, as JSON. |
| `CBWS_CREDENTIALS` | `cbws.workloadIdentity` or `cbws.credentials.existingSecret` | Credentials file: workload identity federation or a service account key. Without either, the SDK defaults apply. |

## Images and releases

CI publishes to the public repository `nl-ein.registry.cbws.cloud/playground/karpenter`:

- the image `karpenter-provider-cbws`, as `:main` and `:<commit>` after the
  end-to-end test passes on `main`, and as `:vX.Y.Z` for a release;
- the chart `karpenter-chart`, as version `X.Y.Z` for a release. Its name says
  that it is a chart, so it is not mistaken for an image.

To release:

1. Set `appVersion` (and `version`) in `charts/karpenter-provider-cbws/Chart.yaml`
   to the new version, and merge that to `main`.
2. Tag the head of `main` with the version, such as `v0.1.0`, and push the tag.
3. Run the `e2e` workflow on `main` with that version.

The run does the end-to-end test. Only when it passes, the `publish` job
checks that the tag points at the tested commit and that the chart's
`appVersion` is the version, and pushes the image and the chart.

## Development

```sh
go test ./...
go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 object crd paths=./pkg/apis/... output:crd:artifacts:config=charts/karpenter-provider-cbws/crds
```

The Karpenter CRDs in the chart are copies of the ones of the Karpenter
version in `go.mod`. Copy them again after upgrading Karpenter; CI checks that
they match.

### End-to-end test

[`TestKarpenter`](e2e/karpenter_test.go) runs the provider and the CBWS cloud
controller manager locally against a real kubeadm cluster. It creates a
CBWSNodeClass, a NodePool and a pod that only fits on that NodePool, and
checks that:

- Karpenter creates exactly one node, and the pod runs on it;
- the node has its provider ID and labels, and no startup taints of the
  provider or the cloud controller manager;
- the bootstrap token is deleted after the node registers;
- the node and its machine are removed once the pod is gone.

Only one run may use a cluster at a time. The settings are in the test's
package comment. The [e2e workflow](.github/workflows/e2e.yml) runs it with
workload identity federation and needs these repository variables:

| Variable | Value |
|---|---|
| `CBWS_PROVIDER` | The workload identity provider |
| `CBWS_SERVICE_ACCOUNT` | The CI service account. It needs `roles/owner` and `services/k8s.cbws.cloud/roles/cluster-admin-access` on the cluster's project, and `services/registry.cbws.cloud/roles/writer` on the image repository. |
| `CBWS_KARPENTER_PROJECT` | The project of the cluster |
| `CBWS_KARPENTER_CLUSTER` | The cluster name |
| `CBWS_KARPENTER_IMAGE` | Node image, `{version}` becomes the cluster version |
| `CBWS_KARPENTER_CREATE_METADATA` | Optional `key=value` pairs for `CreateMachine` |
| `CBWS_KARPENTER_STARTUP_TAINTS` | Optional, such as `node.cilium.io/agent-not-ready=true:NoExecute` |
| `CBWS_REGISTRY_IMAGE` | Image to publish, without a tag |

## License

Apache-2.0
