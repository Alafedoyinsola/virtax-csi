# Sourced after cluster.sh, with three nodes: a database on node-3 that is written to from node-1, and what to ask of them.
say "a database on node-3, and somebody who writes to it"
apply < "${database:-e2e/database.yaml}"
# The other node has the image too, so that what is timed is not a download.
apply <<'Y'
{ apiVersion: v1, kind: Pod, metadata: { name: pull }, spec: { restartPolicy: Never, nodeSelector: { kubernetes.io/hostname: node-2 }, containers: [{ name: pull, image: "docker.io/library/postgres:17-alpine", command: ["true"] }] } }
Y
kube rollout status statefulset/db --timeout="${patience}s" >/dev/null || give_up "A database starts" "it does not"
kube wait --for=jsonpath='{.status.phase}'=Succeeded pod/pull --timeout="${patience}s" >/dev/null || give_up "The image is on both nodes" "it is not"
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

intact() { # after what
  local how=$1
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
  intact "$how"
  kube get events --field-selector reason=MachineStopped --no-headers | tail -1
}
back() { # node number
  vx machine start "${node[$1]}" >/dev/null
  untainted() { [ -z "$(kube get node "node-$1" -o 'jsonpath={.spec.taints}')" ] && kube wait --for=condition=Ready "node/node-$1" --timeout=1s; }
  if within "$patience" untainted "$1"; then pass "node-$1 is started and takes pods again" ok; else fail "node-$1 is started and takes pods again" "$(kube get node "node-$1" -o 'jsonpath={.spec.taints} {.metadata.annotations}')"; vx machine get "${node[$1]}"; vx machine logs "${node[$1]}" 2>&1 | tail -n 25 | cut -c1-300; kube describe node "node-$1" | sed -n '/^Conditions/,/^Addresses/p'; fi
}

# The image adds the line that lets others in to pg_hba.conf with a plain >>, once, and flushes it never. A power cut soon
# after loses it, on any disk, and then the database refuses everybody. What the database itself commits needs no help.
rule() { kube exec db-0 -- grep -c '^host all all all' /data/db/pg_hba.conf | tr -d '\r\n'; }
is "The database lets others in" 1 "$(rule)"
kube exec db-0 -- sync
