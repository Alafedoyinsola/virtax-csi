package failover

import (
	"context"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
)

// Lead runs the watchers while this process is the one of its kind that leads, until the context ends. The times are
// short, because the leader may be on the very node that died. Were there two for a moment, both would do the same.
func Lead(ctx context.Context, kube kubernetes.Interface, namespace, name string, watchers ...func(context.Context)) {
	for ctx.Err() == nil {
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock: &resourcelock.LeaseLock{
				LeaseMeta:  metav1.ObjectMeta{Namespace: namespace, Name: "virtax-csi-failover"},
				Client:     kube.CoordinationV1(),
				LockConfig: resourcelock.ResourceLockConfig{Identity: name},
			},
			LeaseDuration: 6 * time.Second, RenewDeadline: 4 * time.Second, RetryPeriod: time.Second,
			ReleaseOnCancel: true,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(ctx context.Context) {
					klog.Infof("%s looks after the nodes", name)
					var all sync.WaitGroup
					for _, watch := range watchers {
						all.Go(func() { watch(ctx) })
					}
					all.Wait()
				},
				OnStoppedLeading: func() { klog.Infof("%s looks after the nodes no more", name) },
			},
		})
	}
}
