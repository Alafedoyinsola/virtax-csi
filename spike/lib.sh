# Sourced by the spikes, from the root of the repository.
export PATH="$HOME/.local/bin:$PATH"
VIRTAX_API=${VIRTAX_API:-$(sed -nE 's/^at = "(.*)"/\1/p' cluster.toml | head -1)}
VIRTAX_API_KEY=${VIRTAX_API_KEY:-$(cat .virtax-state/api-key)}
export VIRTAX_API VIRTAX_API_KEY
[ -z "${GITHUB_ACTIONS:-}" ] || echo "::add-mask::$VIRTAX_API_KEY"
mkdir -p results; table=results/$(basename "$0" .sh).md
printf '| | Question | What happened |\n|-|-|-|\n' > "$table"
bad=0

say()  { printf '\n== %s\n' "$*"; }
now()  { awk '{ printf "%d", $1 * 1000 }' /proc/uptime; }  # ms; a runner's wall clock can step back
row()  { printf '| %s | %s | %s |\n' "$1" "$2" "$(tr '\n|' ' /' <<<"$3" | cut -c1-300)" | tee -a "$table"; }
pass() { row PASS "$1" "$2"; }
fail() { row FAIL "$1" "$2"; bad=$((bad + 1)); }
note() { row note "$1" "$2"; }                              # a fact to design around, neither good nor bad
is()   { [ "$2" = "$3" ] && pass "$1" "$3" || fail "$1" "wanted '$2', got '$3'"; }
id()   { jq -r .id; }
within() { local s=$1 end; shift; end=$(($(now) + s * 1000)); until "$@" >/dev/null 2>&1; do [ "$(now)" -lt "$end" ] || return 1; sleep 0.1; done; }

# Prints the /dev node of the block with this name, found by its serial number. Runs inside a machine.
find_dev='for b in /sys/block/vd*; do [ "$(cat $b/serial 2>/dev/null)" = "$1" ] && { echo /dev/${b##*/}; exit 0; }; done; exit 1'
dev() { vx machine exec "$1" -- sh -c "$find_dev" sh "$2" | tr -d '\r\n'; }
gone() { ! dev "$1" "$2"; }
# How many disks there are, or how many with this label. Fails loudly when the list cannot be read.
disks() { vx disk list --json | jq --arg label "${1:-}" '[.. | objects | select((.id? // "" | tostring | startswith("dsk_")) and ($label == "" or any((.labels // {}) | to_entries[]; "\(.key)=\(.value)" == $label)))] | length'; }
finish() { cat "$table" >> "${GITHUB_STEP_SUMMARY:-/dev/null}"; say "$bad failed"; [ "$bad" = 0 ]; }
