#!/usr/bin/env bash
# A node dies under a database that is being written to. How long until it answers again, and is anything lost?
# With ALONE=1 the driver's failover is off, to see what Kubernetes does alone.
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
nodes=3 memory=2560M
. "$(dirname "$0")/cluster.sh"

say "a database on node-3, and somebody who writes to it"
apply <<'Y'
apiVersion: v1
kind: Service
metadata: { name: db }
spec: { selector: { app: db }, ports: [{ port: 5432 }] }
---
apiVersion: apps/v1
kind: StatefulSet
metadata: { name: db }
spec:
  serviceName: db
  selector: { matchLabels: { app: db } }
  template:
    metadata: { labels: { app: db } }
    spec:
      affinity:
        nodeAffinity:
          requiredDuringSchedulingIgnoredDuringExecution: # not where Kubernetes itself runs, which stays up here
            nodeSelectorTerms: [{ matchExpressions: [{ key: kubernetes.io/hostname, operator: In, values: [node-2, node-3] }] }]
          preferredDuringSchedulingIgnoredDuringExecution:
            - { weight: 100, preference: { matchExpressions: [{ key: kubernetes.io/hostname, operator: In, values: [node-3] }] } }
      containers:
        - name: postgres
          image: docker.io/library/postgres:17-alpine
          env:
            - { name: POSTGRES_PASSWORD, value: test }
            - { name: PGDATA, value: /data/db }
          readinessProbe: { exec: { command: [pg_isready, -h, 127.0.0.1, -U, postgres] }, periodSeconds: 1 }
          volumeMounts: [{ name: data, mountPath: /data }]
  volumeClaimTemplates:
    - metadata: { name: data }
      spec: { storageClassName: virtax, accessModes: [ReadWriteOnce], resources: { requests: { storage: 2Gi } } }
---
apiVersion: v1
kind: Pod
metadata: { name: writer }
spec:
  nodeSelector: { kubernetes.io/hostname: node-1 }
  containers:
    - name: writer
      image: docker.io/library/postgres:17-alpine
      env: [{ name: PGPASSWORD, value: test }, { name: PGCONNECT_TIMEOUT, value: "1" }]
      # Notes a number only once the database has said that it is committed. By address: the DNS may be on the dead node.
      command:
        - sh
        - -c
        - |
          ask() { timeout 3 psql -h "$DB_SERVICE_HOST" -U postgres -qAtc "$1" 2>/tmp/said || { echo "$(cut -d' ' -f1 /proc/uptime) exit $?: $(cat /tmp/said)" >> /refused; return 1; }; }
          until ask 'create table if not exists t (n int primary key)'; do sleep 0.2; done
          n=1
          while :; do
            if ask "insert into t values ($n) on conflict do nothing"; then echo "$n $(cut -d' ' -f1 /proc/uptime)" >> /acknowledged; n=$((n + 1)); else sleep 0.1; fi
          done
Y
# The other node has the image too, so that what is timed is not a download.
apply <<'Y'
{ apiVersion: v1, kind: Pod, metadata: { name: pull }, spec: { restartPolicy: Never, nodeSelector: { kubernetes.io/hostname: node-2 }, containers: [{ name: pull, image: "docker.io/library/postgres:17-alpine", command: ["true"] }] } }
Y
kube rollout status statefulset/db --timeout=120s >/dev/null || give_up "A database starts" "it does not"
kube wait --for=jsonpath='{.status.phase}'=Succeeded pod/pull --timeout=90s >/dev/null || give_up "The image is on both nodes" "it is not"
written() { kube exec writer -- sh -c 'wc -l < /acknowledged' 2>/dev/null | tr -d '\r\n'; }
beyond() { [ "$(written)" -gt "$1" ]; }
where() { kube get pod db-0 -o 'jsonpath={.spec.nodeName}'; }
within 60 beyond 50 || give_up "Somebody writes to it" "$(written) rows"
pass "A database starts, and is written to" "on $(where)"

why() { # Goes the way from the writer to the database step by step.
  say "why the writer gets no answer"
  local at; at=$(kube get pod db-0 -o 'jsonpath={.status.podIP}')
  echo "-- the writer: rows, last refusals, processes"; kube exec writer -- sh -c 'wc -l /acknowledged; tail -n 2 /acknowledged; wc -l /refused; tail -n 6 /refused; ps -o pid,ppid,stat,args'
  echo "-- inside the database"; kube exec db-0 -- psql -U postgres -c 'select count(*), max(n) from t' -c 'select pid, state, wait_event_type, wait_event, query from pg_stat_activity where client_addr is not null'
  echo "-- whom it lets in"; rule; echo
  echo "-- it can write"; kube exec db-0 -- timeout 10 psql -U postgres -c 'insert into t values (-1) on conflict do nothing'
  echo "-- from the writer, to the pod $at and to the service"
  kube exec writer -- sh -c "timeout 5 psql -h $at -U postgres -Atc 'select 1' 2>&1; echo exit \$?; timeout 5 psql -h \$DB_SERVICE_HOST -U postgres -Atc 'select 1' 2>&1; echo exit \$?; ping -c 2 -W 1 $at"
  echo "-- what the service points to"; kube get endpointslices -l kubernetes.io/service-name=db -o yaml | grep -A12 -E '^  endpoints:'
  vx machine exec "${node[1]}" -- sh -c "iptables-save -t nat 2>/dev/null | grep -E 'default/db|DNAT.*5432'; ip route; ip neigh show dev flannel.1; bridge fdb show dev flannel.1 2>/dev/null"
  echo "-- the database's log"; kube logs db-0 --tail=25
}

survive() { # how it dies, node number, what to do to the machine
  local how=$1 dead=$2; shift 2
  say "$how"
  is "The database is on the node that is to die" "node-$dead" "$(where)"
  note "Who looks after the nodes" "$(kube -n virtax-csi get lease virtax-csi-failover -o 'jsonpath={.spec.holderIdentity}') on $(kube -n virtax-csi get pods -o wide --no-headers | awk '/^controller/ { print $1, $7 }' | tr '\n' ' ')"
  local before; before=$(written)
  "$@" >/dev/null 2>&1
  if ! within 120 beyond $((before + 100)); then why 2>&1; give_up "$how: it is back" "it is not, after 120 s"; fi
  local gap; gap=$(kube exec writer -- awk -v from="$before" 'NR > from && $2 - last > most { most = $2 - last } { last = $2 } END { printf "%.1f", most }' /acknowledged)
  pass "$how: the database answers again" "after $gap s, on $(where)"
  # Every number that was ever acknowledged has to be there. A list that cannot be read is no list without them.
  local lost; lost=$(kube exec writer -- sh -c '
    cut -d" " -f1 /acknowledged | sort > /noted
    for try in 1 2 3 4 5 6 7 8 9 10; do
      if PGCONNECT_TIMEOUT=5 psql -h "$DB_SERVICE_HOST" -U postgres -qAtc "select n from t" > /there; then
        sort /there > /sorted; echo "$(comm -23 /noted /sorted | wc -l) of $(wc -l < /noted)"; exit
      fi
      sleep 1
    done; echo unknown' | tr -d '\r')
  is "$how: committed rows lost, since the start" 0 "${lost%% of *}"
  note "$how: rows compared" "${lost##* of }"
  kube get events --field-selector reason=MachineStopped --no-headers | tail -1
}
back() { # node number
  vx machine start "${node[$1]}" >/dev/null
  untainted() { [ -z "$(kube get node "node-$1" -o 'jsonpath={.spec.taints}')" ] && kube wait --for=condition=Ready "node/node-$1" --timeout=1s; }
  if within 120 untainted "$1"; then pass "node-$1 is started and takes pods again" ok; else fail "node-$1 is started and takes pods again" "$(kube get node "node-$1" -o 'jsonpath={.spec.taints} {.metadata.annotations}')"; fi
}

# The image adds the line that lets others in to pg_hba.conf with a plain >>, once, and flushes it never. A power cut soon
# after loses it, on any disk, and then the database refuses everybody. What the database itself commits needs no help.
rule() { kube exec db-0 -- grep -c '^host all all all' /data/db/pg_hba.conf | tr -d '\r\n'; }
is "The database lets others in" 1 "$(rule)"
kube exec db-0 -- sync

if [ -n "${ALONE:-}" ]; then
  say "the machine is killed, and Kubernetes is alone"
  before=$(written); t=$(now); vx machine stop "${node[3]}" --force >/dev/null
  if within 480 beyond $((before + 100)); then note "Kubernetes alone: the database answers again" "after about $((($(now) - t) / 1000)) s"
  else note "Kubernetes alone: the database answers again" "not within 480 s"; fi
  note "Its pod" "$(kube get pod db-0 -o wide --no-headers | tr -s ' ')"
  finish; exit
fi

survive "The machine is killed" 3 vx machine stop "${node[3]}" --force
back 3
crash() { vx machine exec "${node[2]}" -- sh -c 'echo 1 > /proc/sys/kernel/sysrq; echo c > /proc/sysrq-trigger'; }
note "The machine before its kernel crashes" "$(vx machine get "${node[2]}" | grep -E 'Phase')"
survive "Its kernel crashes" 2 crash
note "The machine after its kernel crashed" "$(vx machine get "${node[2]}" | grep -E 'Phase|Ended|Waiting' | tr -s ' ')"
finish
