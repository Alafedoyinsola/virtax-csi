# virtax-csi

Kubernetes volumes that are [virtax](https://github.com/boxd-sh/virtax) disks, for clusters whose nodes are virtax
machines. When a node's machine dies, its volumes and pods are moved to another node in seconds.

It is a [CSI](https://github.com/container-storage-interface/spec) driver: volumes are made, grown while in use,
snapshotted, restored, cloned and moved between nodes, as file systems (ext4) or raw blocks.

**[Watch the demo](https://cdn.jsdelivr.net/gh/Alafedoyinsola/virtax-csi@65897f0/docs/demo.mp4)** (2:12, [file](docs/demo.mp4)): a node is killed under
a database, with a clock running. It was [recorded](.github/workflows/demo.yml) on a real virtax by
[`e2e/scenes.sh`](e2e/scenes.sh).

## When a node dies

A node that says nothing may be dead or only cut off. If it still writes to a volume, mounting that volume elsewhere
destroys it. So Kubernetes waits, and a StatefulSet's pod waits until a person steps in.

virtax knows which of its machines are stopped. The driver uses that, and only that:

1. The machine is stopped, is meant to be, and has been for 5 seconds.
2. Its volumes are unplugged from it. It could not write to them now even if somebody started it.
3. Only then is Kubernetes told, with its own `node.kubernetes.io/out-of-service` taint, and the pods are deleted.
4. When the machine runs again and its new kubelet is ready, the taint goes.

It does nothing for a machine that is hibernated (its memory still has the file systems open), that is gone, or whose
virtax worker went silent. None of these is proof that nothing writes.

Measured by [`e2e/failover.sh`](e2e/failover.sh): a PostgreSQL StatefulSet on three k3s nodes, a client on another node
that inserts one row after the other, and `vx machine stop --force` on the database's node.

| | The database answers again |
|-|-|
| With this driver's failover | after 11.3 to 16.7 s, in 7 runs ([11.3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51944283188), [12.0](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51945542395), [12.2](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51943342077), [12.3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51944931785), [14.5](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51941739581), [14.7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51946700917), [16.7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51946700926)) |
| Kubernetes alone (`--failover-after=0s`) | not within 480 s; the pod is still `Terminating` |

No row that the database had confirmed was lost, in the six of these runs that could compare them; the largest had
11,171. (In the run of 14.5 s the comparison could not read the table and failed. That was the test's fault, and is
mended.) About 5 s of the time is the wait in step 1, and most of the rest is the pod
starting on the other node.

If the node's kernel crashes instead, virtax boots the machine again, and the database comes back on the same node
(after 28 to 31 s in the same test). That is virtax's doing, not failover's.

## How it is built

```
 Kubernetes nodes, which are virtax machines             virtax worker
┌───────────────────────────────────────────┐    ┌─────────────────────────┐    ┌─────────┐
│ controller ×2: CSI sidecars, failover     │───▶│ broker (a host service) │───▶│ virtax  │
│ node, on each: format, mount, grow        │    │ has virtax's API key    │    │ API     │
└───────────────────────────────────────────┘    └─────────────────────────┘    └─────────┘
```

**The broker** ([`internal/broker`](internal/broker)). virtax's API key can do everything, and does not belong in a
Kubernetes Secret. A virtax [host service](https://docs.virtax.dev) keeps it instead. The driver shows the broker a token
that is for one Kubernetes cluster, and the broker asks virtax's `WhoIs` which machine is calling: a token that leaks is
of no use outside that cluster's machines. The broker lets through only what the driver needs, only for disks and
machines with the cluster's label, and shows everything else as not found.

**The controller** ([`internal/driver/controller.go`](internal/driver/controller.go)). Every call can be repeated, by
another replica too, after a crash at any point. All state is in the labels of virtax's disks; there is no database.
A volume is taken from one machine for another only if virtax says that the first is stopped.

**The node part** ([`internal/driver/node.go`](internal/driver/node.go), [`internal/host`](internal/host)) finds a disk by
its serial number, not by the order in which disks appeared, and never formats one that has something on it.

**Failover** ([`internal/failover`](internal/failover)) runs in the controller, in the one replica that leads.

## Install

You need a virtax cluster (0.1.21 is what this is tested with), and Kubernetes on its machines.

1. **Label the nodes' machines** with `csi.virtax.dev/cluster=NAME`. A Kubernetes node has to have its machine's name,
   and the name has to be used once.
2. **Run the broker**: put virtax's API key and a random token in a secret store, and this in `cluster.toml`. Then `virtax-install up cluster.toml`.
   [`scripts/install-broker.sh`](scripts/install-broker.sh) does all of it for a test cluster.

   ```toml
   [[cluster.host_services]]
   name = "virtax-csi"
   at = "10.64.255.210"
   image = "ghcr.io/alafedoyinsola/virtax-csi:v0.1.0"
   args = ["broker"]
   config = { clusters = { "NAME" = "TOKEN" } }
   variables = { VIRTAX_API = "ADDRESS", VIRTAX_API_KEY = { store = "STORE", name = "API_KEY" }, TOKEN = { store = "STORE", name = "TOKEN" } }
   ```

3. **For snapshots**, install the
   [snapshot controller and its CRDs](https://github.com/kubernetes-csi/external-snapshotter#usage).
4. **Install the driver**:

   ```sh
   kubectl apply -f deploy/virtax-csi.yaml
   kubectl -n virtax-csi create secret generic virtax --from-literal=cluster=NAME --from-literal=token=TOKEN
   ```

Then use the StorageClass `virtax`. The image is `ghcr.io/alafedoyinsola/virtax-csi:v0.1.0`, for x86-64.

## Tests

| | On | What |
|-|-|-|
| [`test`](.github/workflows/test.yml) | a virtax in memory | The official csi-sanity suite, and what it does not ask: lost answers, two controllers at once, a crash between copying and growing, a machine that is started while its volumes are taken |
| [`sanity`](e2e/sanity.sh) | real virtax | csi-sanity through the broker, with real disks: 75 passed, 0 failed, 32 skipped, 1 pending |
| [`k8s`](e2e/k8s.sh) | real virtax, 2 k3s nodes | A volume's whole life, with its data checked at each step. No disk is left behind, and virtax's key is in no Secret |
| [`failover`](e2e/failover.sh) | real virtax, 3 k3s nodes | The above |

The last three install virtax on a GitHub runner: fork this and run the
[`e2e`](.github/workflows/e2e.yml) workflow, or read [its runs](https://github.com/Alafedoyinsola/virtax-csi/actions/workflows/e2e.yml).
On a host of your own, `scripts/install-virtax.sh`, `scripts/install-broker.sh demo IMAGE` and `e2e/k8s.sh` do the same.

## Limits

- A volume is for one node at a time (ReadWriteOnce, ReadWriteOncePod), as a virtax disk is.
- ext4 only: the machines' kernel has no xfs.
- 24 volumes per node. virtax accepts more, but a machine has 26 PCI slots for them.
- If a whole virtax worker is lost, nothing moves, on purpose: virtax cannot know that its machines stopped.
- A snapshot is of one volume at one moment, as after a power cut. Programs that flush what they confirm are fine.
- Tested on virtax with one worker. With several it should work the same, but that has not been tried.

## Made during the hackathon

All of it, for the [virtax holiday hackathon](https://virtax.dev/hackathon) of December 2026: the driver, broker,
failover, tests and scripts. Not mine are the protocol files in [`proto`](proto), which are virtax's (Apache-2.0), the
code generated from them in `internal/pb`, and the Kubernetes sidecars that every CSI driver uses.

It began with [spikes](spike) on real virtax, to learn what a driver can rely on: a disk is there 140 ms after it is
plugged in, its serial number is cut to 20 characters, a stopped machine still holds its disks, a machine cannot reach
the virtax API by itself.

## Thanks

[raj921/virtax-ci-test](https://github.com/raj921/virtax-ci-test) and
[bejenaru1/warmfork](https://github.com/bejenaru1/warmfork) showed that virtax and k3s run on GitHub's runners, and how
to get there: SSH to the runner itself, the forwarding rules, and the legacy iptables for k3s.

## Licence

[Apache-2.0](LICENSE), copyright 2026 Alafedoyinsola. The protocol files in `proto` are virtax's, under
[the same licence](proto/LICENSE).
