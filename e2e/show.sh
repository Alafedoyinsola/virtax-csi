# Sourced by the video's scenes: how they look, and what more than one of them does.
. spike/lib.sh >/dev/null
. ./.nodes
kubectl() { vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl "$@"; }
apply() { vx machine exec "${node[1]}" --input -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl apply -f -; }
bold=$'\e[1m' dim=$'\e[2m' green=$'\e[32m' red=$'\e[31m' yellow=$'\e[33m' cyan=$'\e[36m' off=$'\e[0m'
scene() { printf '\e[2J\e[H%s%s%s\n\n' "$bold$cyan" "$1" "$off"; }
tell() { printf '%s\n' "$1"; sleep "$(awk -v n="${#1}" 'BEGIN { print 0.8 + n * 0.045 }')"; }
type_out() { printf '%s$%s ' "$green" "$off"; local i; for ((i = 0; i < ${#1}; i++)); do printf %s "${1:i:1}"; sleep 0.015; done; }
run() { type_out "$1"; echo; eval "$1"; echo; sleep "${2:-1.5}"; } # types a command, and runs it
die() { echo "$red$1$off"; exit 1; }

# A clock, what is seen of the cluster, and below it what happened when.
log=()
event() { log+=("$(printf '%5.1f s  %s' "$1" "$2")"); }
since() { awk -v ms="$(($(now) - $1))" 'BEGIN { print ms / 1000 }'; }
board() { # title, what the clock counts from, seconds, and then pairs: what, how it is
  printf '\e[H%s%s%s\e[K\n\e[K\n' "$bold$cyan" "$1" "$off"
  printf '  %-30s %s%6.1f s%s\e[K\n\e[K\n' "$2" "$bold$yellow" "$3" "$off"; shift 3
  printf '  %-30s %s\e[K\n' "$@"
  printf '\e[K\n'; printf '  %s\e[K\n' "${log[@]}"; printf '\e[J'
}

rows() { kubectl exec writer -- sh -c 'wc -l < /acknowledged' | tr -d '\r'; }
compare=$(cat <<'S2'
cut -d" " -f1 /acknowledged | sort > /noted
for try in 1 2 3 4 5; do
  if PGCONNECT_TIMEOUT=5 psql -h "$DB_SERVICE_HOST" -U postgres -qAtc "select n from t" > /there; then
    sort /there > /sorted; echo "confirmed: $(wc -l < /noted)   missing: $(comm -23 /noted /sorted | wc -l)"; exit
  fi; sleep 1
done; echo "the table cannot be read"; exit 1
S2
)
nothing_lost() { # how many rows there were before the kill
  run 'kubectl exec writer -- sh -c "$compare" | tee /tmp/compared' 2
  grep -q "missing: 0" /tmp/compared || die "rows are missing, or could not be read"
  gap=$(kubectl exec writer -- awk -v from="$1" 'NR > from && $2 - last > most { most = $2 - last } { last = $2 } END { printf "%.1f", most }' /acknowledged)
  tell "The client was without its database for ${bold}$gap seconds$off."
}
