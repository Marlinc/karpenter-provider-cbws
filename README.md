# Karpenter provider for CBWS

A [Karpenter](https://karpenter.sh) cloud provider that creates and deletes
[CBWS](https://cbws.cloud) compute machines for a Kubernetes cluster.

Status: early prototype. It has not run against a real cluster yet.

## How it works

- **Instance types** come from the CBWS machine types: one instance type per
  machine type name, with one on-demand offering per zone. An offering is
  unavailable while its machine type is out of stock.
- **Prices** are per family: an hourly price per vCPU and per GiB of memory.
  Until prices can be read from an API, they come from a JSON file
  (`CBWS_PRICING_FILE`). Machine types of a family without a price are not
  offered. Without a file, all families get the same rate, so Karpenter only
  compares sizes.
- **Create** picks the cheapest available offering that matches the
  NodeClaim, creates a bootstrap token, and creates a machine whose userdata
  joins the cluster with `kubeadm join`. The kubelet registers with the
  provider ID `cbws://<project>/<machine>` and the `karpenter.sh/unregistered`
  taint.
- **Nodes** are initialized by the
  [CBWS cloud controller manager](https://github.com/Marlinc/cbws-cloud-controller-manager),
  which uses the same provider IDs.

CBWS machines have no labels, so the provider recognizes its machines by a
name prefix (`CBWS_MACHINE_PREFIX`, default `karpenter-`). Use a project per
cluster.

## Requirements

- A kubeadm cluster: the provider reads `kube-public/cluster-info` and creates
  bootstrap tokens.
- The CBWS cloud controller manager.
- An image with kubeadm and the kubelet installed, or a plain Ubuntu image,
  in which case the userdata installs them.

### Cilium

Cilium taints a new node with `node.cilium.io/agent-not-ready` until its agent
runs. Karpenter does not know this taint, so it thinks pending pods cannot go
on the new node and starts another one. Declare the taint as a startup taint
in the NodePool:

```yaml
spec:
  template:
    spec:
      startupTaints:
        - key: node.cilium.io/agent-not-ready
          value: "true"
          effect: NoExecute
```

## CBWSNodeClass

```yaml
apiVersion: karpenter.cbws.cloud/v1alpha1
kind: CBWSNodeClass
metadata:
  name: default
spec:
  # {version} becomes the cluster's Kubernetes version, such as v1.35.6.
  image: projects/<project>/images/kubernetes-{version}
  # Optional gRPC metadata sent with every CreateMachine call.
  createMetadata: {}
  serviceAccount: ""
  sshKeys: []
```

## Configuration

| Environment variable | Meaning |
|---|---|
| `CBWS_PROJECT` | Required. The project to create machines in. |
| `CBWS_MACHINE_PREFIX` | Prefix of the machine names. Default `karpenter-`. |
| `CBWS_PRICING_FILE` | JSON prices, see below. |

```json
{
  "families": {
    "g4": {"vcpuHour": 0.01, "memGiBHour": 0.005}
  },
  "default": {"vcpuHour": 0.01, "memGiBHour": 0.005}
}
```

Credentials come from the CBWS SDK defaults (`CBWS_CREDENTIALS`, or the
metadata service of the machine the controller runs on).

## Development

```sh
go test ./...
go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 object crd paths=./pkg/apis/... output:crd:artifacts:config=charts/crds
```

## License

Apache-2.0
