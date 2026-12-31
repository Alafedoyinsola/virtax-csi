# Sourced after cluster.sh: claims, and pods that use them.
claim() { # name size [kind source]
  local from=""
  [ -z "${3:-}" ] || from="dataSource: { kind: $3, name: $4$([ "$3" = VolumeSnapshot ] && echo ', apiGroup: snapshot.storage.k8s.io') },"
  apply <<Y
{ apiVersion: v1, kind: PersistentVolumeClaim, metadata: { name: $1 },
  spec: { storageClassName: virtax, accessModes: [ReadWriteOnce], $from resources: { requests: { storage: $2 } } } }
Y
}
pod() { # name claim node
  apply <<Y
{ apiVersion: v1, kind: Pod, metadata: { name: $1 }, spec: { terminationGracePeriodSeconds: 0, nodeSelector: { kubernetes.io/hostname: $3 },
  containers: [{ name: main, image: "docker.io/library/alpine:3.22", command: [sleep, "86400"], volumeMounts: [{ name: v, mountPath: /data }] }],
  volumes: [{ name: v, persistentVolumeClaim: { claimName: $2 } }] } }
Y
  kube wait --for=condition=Ready "pod/$1" --timeout=90s >/dev/null
}
in_pod() { local p=$1; shift; kube exec "$p" -- sh -c "$*" | tr -d '\r'; }
