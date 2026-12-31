# virtax-csi

Kubernetes volumes that are [virtax](https://github.com/boxd-sh/virtax) disks, for clusters whose nodes are virtax
machines. When a node's machine dies, its volumes and pods are moved to another node in seconds. A volume can also be kept
[on two servers](#volumes-on-two-servers-experimental), so that it survives the loss of one: that part is new, and experimental.

It is a [CSI](https://github.com/container-storage-interface/spec) driver: volumes are made, grown while in use,
snapshotted, restored, cloned and moved between nodes, as file systems (ext4) or raw blocks.

**[Watch the demo](https://cdn.jsdelivr.net/gh/Alafedoyinsola/virtax-csi@e8a2d35/docs/demo.mp4)** (2:46, [file](docs/demo.mp4)): a node is killed
under a database, and then a whole server loses its power, both with a clock running. It was
[recorded](.github/workflows/demo.yml) on a real virtax, in two runs, by [`e2e/scenes.sh`](e2e/scenes.sh) and
[`e2e/scenes-mirror.sh`](e2e/scenes-mirror.sh).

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
| With this driver's failover | after 11.1 to 21.3 s, in 13 runs ([11.1](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51947777009), [11.3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51944283188), [12.0](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51945542395), [12.2](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51943342077), [12.3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51944931785), [14.5](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51941739581), [14.7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51946700917), [15.6](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51955575339), [16.7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51946700926), [16.7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51964603770), [18.9](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51957540278), [19.0](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51954517015), [21.3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51961466611)) |
| Kubernetes alone (`--failover-after=0s`) | not within 480 s; the pod is still `Terminating` |

No row that the database had confirmed was lost, in the 12 of these runs that could compare them; the largest had
11,171. (In the run of 14.5 s the comparison could not read the table and failed. That was the test's fault, and is
mended.) About 5 s of the time is the wait in step 1, and most of the rest is the pod
starting on the other node.

If the node's kernel crashes instead, virtax boots the machine again, and the database comes back on the same node
(after 27 to 31 s in the same test). That is virtax's doing, not failover's.

### With two virtax servers

[`e2e/servers.sh`](e2e/servers.sh) has the database's node on one virtax worker, and the other two nodes on another.
[Both parts passed](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/51964603814), and with v0.2.0
[three times each](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52930544839), and [again](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52999032003) on virtax 0.1.29:

| What happens | What the driver does |
|-|-|
| The database's machine is killed | The database answers again on the other server after 10.9 to 19.8 s, with its volume and every confirmed row. The killed node joins again when it is started |
| The server is cut off from all but its disks, for 111 s | Nothing. virtax calls the server dead and Kubernetes calls the node not ready, but the database still writes there, unseen: 183 rows. Then it carries on, the same pod, never restarted |
| The server is frozen, and somebody stops the machine | Nothing, while virtax says "running, wanted stopped". When the server wakes, the machine does stop, and the database is back on the other server, with every confirmed row: with v0.2.0, 12 to 20 s after the stop |

The second row is why a silent server is left alone: a volume given to another node then would have had two writers.

Both servers were on one GitHub runner, the second as a virtual machine, with a pool over NVMe/TCP that the runner
served. So this shows what is done, not how fast separate servers are. The kill has passed in all 9 runs
that count. The first runs do not: their pool refused some reads, which was the test's fault.

[One run](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52928188951/attempts/2) of v0.2.0 failed in the last row:
75 s after waking, the database was still on the server that had been frozen, and took rows there. So the machine was
running, and virtax had most likely not stopped it yet, but the test did not look. No row was missing. The test now waits
for the stop, and this has not happened again.

## Volumes on two servers (experimental)

virtax confirms a write once it is in the memory of the worker's storage server. If the whole worker dies, the last
confirmed writes can be gone, and what it had plugged in cannot safely be given to another node. The StorageClass
`virtax-mirrored` is for data that has to outlive that:

- A volume is two virtax disks, its halves, on two nodes whose machines are on different workers. DRBD, in the kernels of
  the two nodes, confirms a write when both halves have it.
- When the two nodes lose sight of each other, the kernel holds every write and asks which half may go on. Each node may be
  dead, or alive and asking the same at this moment, so one place decides: an object in Kubernetes that can be claimed by
  one of them only (`kubectl get mirrors`). Whoever cannot reach Kubernetes confirms nothing.
- If the node that has the volume in use says nothing for 5 seconds, the other half is given the claim. From then on the
  old node can confirm nothing any more, dead or alive. Only then are its pods deleted, and they start at the other half.
- When the old node is back, its half is brought up to date, and what it wrote without a confirmation is dropped.

[`e2e/mirror.sh`](e2e/mirror.sh) has a PostgreSQL on such a volume, on three k3s nodes and two virtax servers (0.1.28, and 0.1.29 in the last run), and
somebody on a third machine who inserts one row after the other:

| What happens | Runs | What the database does |
|-|-|-|
| Its server loses its power | 11 of 11 | It answers again on the other server, after 19.1 to 31.4 s |
| Its server is cut off from everybody but its disks, and lives on | 23 of 23 | It answers again on the other server, after 17.5 to 29.9 s. From 7 s after the cut on, the old one confirmed nothing, also not to its own node |
| That server comes back. When its half is up to date, the other node's machine is killed | 18 of 18, see below | The old half is up to date 46 to 89 s after the server is back. Then the database moves to it, after 14.5 to 30.9 s |
| The server with the other half loses its power | 17 of 17 | It goes on, the same pod, never restarted. Nobody waited longer than 7.7 s |
| The disk under it fails | 12 of 12 | It goes on through the other half, the same pod. Its own half is whole again after 33 to 63 s |

**No row that the database had confirmed was missing**, in any of the 128 comparisons, the largest with 8,061 rows. And
wherever both halves were there again, DRBD compared all of their blocks, 48 times, and found no difference.

These are all the runs ([1](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52914773339),
[2](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52917286206),
[3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52918855432),
[4](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52921329038),
[5](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52923717040),
[6](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52928173566),
[7](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52930534353),
[8](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52999024695)) that came as far as breaking something, the red ones
too. They are red for four reasons. In the first 5 cuts the old half did not get up to date in time: once because the driver
let go of held writes too early, and DRBD then refused to join the halves, and 4 times because it copied at 250 KB/s. Both are
mended, and the 18 cuts since then went through to the end. 5 runs went well, but the test did not accept a warning of DRBD's
that is explained below. And 2 ended before the test began: virtax did not let go of a disk, and an image could not be
downloaded.

Both servers were on one GitHub runner, so this shows what is done, not how fast separate servers are.

### What to know before using it

- **It is new.** Once, in 46 databases made on a mirrored volume during the [trial](spike/mirror.sh) that came before this,
  PostgreSQL found a damaged page right after the start, and the guest's kernel logged a failed write. It did not happen
  again in 90 more databases and 192,963 writes that were read back, nor in the 51 databases of the runs above, and **I do
  not know the cause**. That was with virtax 0.1.21; use 0.1.28 or newer.
- The two nodes need DRBD 8.4, which virtax's own kernel does not have: run them as `--kind efi` machines, with Ubuntu
  24.04, `linux-modules-extra` and `drbd` in `/etc/modules-load.d`, as [`scripts/mirror-image.sh`](scripts/mirror-image.sh)
  does. Nodes without it work as before, for all other volumes.
- The driver sets the kernel's `drbd.usermode_helper`: DRBD can be used for nothing else on these nodes.
- A pod with such a volume can run on its two nodes only. A node with a half that is out of date is tainted
  `csi.virtax.dev/out-of-date` until that is mended, so no new pod starts there, whatever volumes it has.
- When a half goes on alone, the kernel logs `Voluntary context switch within RCU read-side critical section!` once. That is
  DRBD's own mistake, in the newest Linux too: it writes to the disk under a lock that is not meant for that. With Ubuntu's
  kernel the lock holds all the same.
- About half as many confirmed writes per second as on a plain virtax disk, as measured in the trial.
- It cannot be grown, copied or snapshotted yet.
- After a failure, one half is all there is until the other one is up to date. DRBD copies what was missed, and also every
  area of 4 MiB that was written to lately, at most 1,237 of them, or about 5 GB. It copied 14 to 35 MB/s here.
- The nodes talk to each other on the ports from 7801 up, without a password or encryption. Keep others away from them.
- If Kubernetes cannot be reached either when the two nodes part, writes are held until it can be.
- One gap is known: if virtax refuses a write to one half, this is noted within a second. Should the good half's server die
  before that, or while Kubernetes cannot be reached, then the other half may go on without what was confirmed since.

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

**Mirrored volumes** ([`internal/mirror`](internal/mirror)). [`agent.go`](internal/mirror/agent.go) runs on each node with a
half and does the one next thing it needs, [`fence.go`](internal/mirror/fence.go) answers the kernel's question, and
[`takeover.go`](internal/mirror/takeover.go), in the controller, moves a volume away from a node that is silent.

## Install

You need a virtax cluster, and Kubernetes on its machines. This is tested with virtax 0.1.29, failover between two servers
also with 0.1.21, and mirrored volumes with 0.1.28.

1. **Label the nodes' machines** with `csi.virtax.dev/cluster=NAME`. A Kubernetes node has to have its machine's name,
   and the name has to be used once.
2. **Run the broker**: put virtax's API key and a random token in a secret store, and this in `cluster.toml`. Then `virtax-install up cluster.toml`.
   [`scripts/install-broker.sh`](scripts/install-broker.sh) does all of it for a test cluster.

   ```toml
   [[cluster.host_services]]
   name = "virtax-csi"
   at = "10.64.255.210"
   image = "ghcr.io/alafedoyinsola/virtax-csi:v0.2.0"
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

Then use the StorageClass `virtax`. The image is `ghcr.io/alafedoyinsola/virtax-csi:v0.2.0`, for x86-64.

### From v0.1.0

```sh
kubectl apply -f deploy/virtax-csi.yaml
```

That is all. [`e2e/upgrade.sh`](e2e/upgrade.sh) does it under a PostgreSQL that is written to, with the published images, on
clusters of 2 and 3 nodes. In all 5 runs of it ([2](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/52999310031) and [3](https://github.com/Alafedoyinsola/virtax-csi/actions/runs/53000634337))
it was done after 4 to 12 s. The database stayed the same pod, never restarted, nobody waited longer than 1.1 s, and no
confirmed row was missing. What v0.1.0 made works on: a volume grows and moves to another node, a snapshot is restored, and
when the database's machine is killed, the database comes back on another node.

- **Take this file, not the one of the tag `v0.2.0`.** On a cluster with only two nodes, that one never finishes, because its
  second controller waits for a third node. The volumes work all the same. If you have applied it, apply this one: then it is
  done after 4 s.
- **Leave the broker as it is.** Its code is the same in both versions. To change its image, virtax has to restart the worker,
  and if there is only one worker, virtax refuses that until all of its machines are stopped.

## Tests

| | On | What |
|-|-|-|
| [`test`](.github/workflows/test.yml) | a virtax in memory | The official csi-sanity suite, and what it does not ask: lost answers, two controllers at once, a crash between copying and growing, a machine that is started while its volumes are taken |
| [`sanity`](e2e/sanity.sh) | real virtax | csi-sanity through the broker, with real disks: 75 passed, 0 failed, 32 skipped, 1 pending |
| [`k8s`](e2e/k8s.sh) | real virtax, 2 k3s nodes | A volume's whole life, with its data checked at each step. No disk is left behind, and virtax's key is in no Secret |
| [`failover`](e2e/failover.sh) | real virtax, 3 k3s nodes | The above |
| [`upgrade`](e2e/upgrade.sh) | real virtax, 2 and 3 k3s nodes | From v0.1.0 to this version, under a database |
| [`two servers`](e2e/servers.sh) | real virtax on 2 servers, 3 k3s nodes | The above, with two servers |

| [`mirrored volumes`](e2e/mirror.sh) | real virtax on 2 servers, 3 k3s nodes, two of them with DRBD | The above. [Started by hand](.github/workflows/mirrored.yml), or by a change to the branch `mirrored-volumes` |
| [the fault model](internal/mirror/model_test.go) | simulated DRBD and Kubernetes | 4,000 random sequences of crashes, cuts, lost answers and failing disks, with the real agent and takeover. No confirmed write may be missing, and every volume has to recover |

Those on a real virtax install it on a GitHub runner: fork this and run the
[`e2e`](.github/workflows/e2e.yml) workflow, or read [its runs](https://github.com/Alafedoyinsola/virtax-csi/actions/workflows/e2e.yml).
On a host of your own, `scripts/install-virtax.sh`, `scripts/install-broker.sh demo IMAGE` and `e2e/k8s.sh` do the same.

[`two servers`](.github/workflows/two.yml) is started by hand, and stops at once on a runner with an AMD processor: there
0 of 12 machines came up on the second server, and with Intel's 24 of 24. Run it again until it gets one.

## Limits

- A volume is for one node at a time (ReadWriteOnce, ReadWriteOncePod), as a virtax disk is.
- ext4 only: the machines' kernel has no xfs.
- 24 volumes per node. virtax accepts more, but a machine has 26 PCI slots for them.
- If a whole virtax worker is lost, plain volumes do not move, on purpose: virtax cannot know that its machines stopped. A person
  has to decide. [Mirrored volumes](#volumes-on-two-servers-experimental) do move, and have [limits of their own](#what-to-know-before-using-it).
- A snapshot is of one volume at one moment, as after a power cut. Programs that flush what they confirm are fine.
- With several virtax workers, tested on two that shared one host. Not tested on servers of their own, or on more than two.

## Made during the hackathon

All of it, for the [virtax holiday hackathon](https://virtax.dev/hackathon) of December 2026: the driver, broker,
failover, tests and scripts. Not mine are the protocol files in [`proto`](proto), which are virtax's (Apache-2.0), the
code generated from them in `internal/pb`, the Kubernetes sidecars that every CSI driver uses, and DRBD,
which is a part of Linux.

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
