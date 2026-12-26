# virtax-csi

Work in progress: a [CSI](https://github.com/container-storage-interface/spec) driver that gives Kubernetes pods
[virtax](https://github.com/boxd-sh/virtax) disks as their volumes. An entry for the
[virtax holiday hackathon](https://virtax.dev/hackathon); everything here is written during it.

There is no driver yet. First come two spikes, which run on a real virtax on GitHub's runners:

- [`spike/plug.sh`](spike/plug.sh): does a disk that is plugged into a running machine behave as a driver needs?
- [`spike/k3s.sh`](spike/k3s.sh): can a pod on a k3s node mount such a disk for another pod?

## Thanks

[raj921/virtax-ci-test](https://github.com/raj921/virtax-ci-test) and
[bejenaru1/warmfork](https://github.com/bejenaru1/warmfork) showed that virtax and k3s run on GitHub's runners, and how
to get there: SSH to the runner itself, the forwarding rules, and the legacy iptables for k3s.
