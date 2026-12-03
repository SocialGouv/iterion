#!/usr/bin/env bash
# mongo-conformance — the local member of CI's `mongo-conformance` job.
#
# The second of the two gate contexts that had no local member: one `mongo`
# in the whole Taskfile, and it belonged to `cloud:up:deps`. So the lane's
# first proof could not be true.
#
# THE PACKAGE LIST IS READ FROM THE JOB, never restated here. A copy would
# drift the hour someone adds a Mongo-gated package, and the drift's failure
# mode is the worst one: a suite nobody runs locally, green by absence. The
# job's own header says the same thing about itself.
#
# Every `go test` invocation of the job runs, not just the first. The recipe in
# docs/development.md extracts `\./pkg/[a-z/]+/\.\.\.`, which cannot see a
# targeted line such as `./pkg/server/ -run '^TestRound3CloudCoordinatorBusHoldRecovery$'`,
# the public cloud coordinator against the durable outbox. A member that ran
# only the first would report a verdict for a job it had not finished.
#
# Exit codes: 0 every invocation green · 1 at least one red (named, with its
# log) · 2 a precondition refused, and the list is longer than it looks — each
# path a machine that cannot judge rather than a tree that is broken, and all
# of them greppable (`grep -cE '^[[:space:]]+exit 2'` — twelve, where a plain
# `grep -c 'exit 2'` counts fourteen by matching this sentence): yq missing, yq
# unable to read the job, the job's
# shape not recognised, timeout(1) missing, docker missing, its daemon not
# answering, no free port from the kernel or a pinned port that is not a
# number, the container refusing to start (its port or a pinned name already
# taken), mongod accepting no connection
# on the published port, the replica set never elected, the port unreachable
# from this process, and the member not finishing its own plan.
# A refusal is NOT a verdict.
set -euo pipefail

say() { printf '%s\n' "$*" >&2; }

cd "$(git rev-parse --show-toplevel)"

WORKFLOW=.github/workflows/tests.yml
# The container and its port belong to THIS run. Several sessions share one
# machine, and a fixed name and port meant the second run's start removed the
# first run's replica set mid-suite: no verdict, or a red that read as a store
# regression. The name carries the pid and a random suffix; the port is asked
# of the kernel below. Both are overridable for whoever needs a fixed one:
# ITERION_MONGO_CONF_CONTAINER and ITERION_MONGO_CONF_PORT. CI does not run
# this member — its job starts its own `mongo-rs` container on 27017 — so no
# CI step relies on either default.
CONTAINER=${ITERION_MONGO_CONF_CONTAINER:-iterion-mongo-conf-$$-$(od -An -N4 -tx4 /dev/urandom | tr -d ' \n')}
PORT=${ITERION_MONGO_CONF_PORT:-}
EVIDENCE=${ITERION_CI_GATE_EVIDENCE:-$(mktemp -d)}
mkdir -p "$EVIDENCE"

# ---------------------------------------------------------------------------
# The invocations, derived from the job. FIRST, before docker: deriving needs
# no container, and a member that cannot tell what to run must say so on any
# machine rather than only on one that could have run it.
# ---------------------------------------------------------------------------
# A YAML PARSER, never sed+grep over the file: the job's run block carries
# shell line continuations, and reconstructing a command from a line-oriented
# scan is how the second invocation got lost. `yq` does the parsing and `awk`
# does the shell's own job of joining continuations — text work, once the YAML
# is already a string.
#
# yq and not python3, measured: CI's `test-unit` runner has python3 WITHOUT
# PyYAML (`ModuleNotFoundError: No module named 'yaml'`), so the python form
# refused there — correctly, loudly, and uselessly. yq is pinned by devbox AND
# installed by digest inside the very jobs that run these guards, for exactly
# this reason. The two forms were compared line for line on this workflow
# before the swap: byte-identical, both invocations, including the second one
# that docs/development.md's regex cannot see.
command -v yq > /dev/null 2>&1 || {
	say "mongo-conformance: yq is not on PATH, and the invocations are READ from the job rather"
	say "than restated here. devbox pins yq-go 4.53.3, the version the workflow installs by"
	say "digest. Refusing is not a verdict."
	exit 2
}
YQERR=$(mktemp)
trap 'rm -f "$YQERR"' EXIT
mapfile -t INVOCATIONS < <(
	yq -r '.jobs["mongo-conformance"].steps[] | select(has("run")) | .run' "$WORKFLOW" 2> "$YQERR" |
		awk '{
			line = $0
			# The shell joins a trailing backslash with the next line; so does this.
			while (line ~ /\\[ \t]*$/) {
				sub(/\\[ \t]*$/, "", line)
				if ((getline nxt) <= 0) break
				sub(/^[ \t]+/, "", nxt)
				line = line " " nxt
			}
			sub(/^[ \t]+/, "", line); sub(/[ \t]+$/, "", line)
			if (line ~ /^#/ || line !~ /go test/) next
			gsub(/[ \t]+/, " ", line)
			print line
		}'
)

# The COUNT, never the status of a `||`. A `mapfile < <(cmd)` reports
# mapfile's own success: the process substitution hides the reader's exit from
# `set -e` and from `pipefail` alike, so a refusal computed inside it would be
# thrown away, the loop below would run zero invocations, and `exit "$failed"`
# would answer 0 — a gated context reporting green over nothing tested.
# Measured on this file before the guard existed. It is the same shape
# scripts/desktop/nix-pkgconfig-env.sh already uses after its own `mapfile`.
[ "${#INVOCATIONS[@]}" -gt 0 ] || {
	say "mongo-conformance: derived NO invocation from $WORKFLOW — either the job's shape changed"
	say "(teach this member rather than guessing) or yq could not read it."
	# yq's reason, CAPTURED rather than assumed: a reader that dies without
	# writing anything would otherwise leave the refusal citing an explanation
	# nobody printed.
	if [ -s "$YQERR" ]; then
		sed 's/^/  /' "$YQERR" >&2
	else
		say "  (yq printed no reason — it may have failed before reading: check its install)"
	fi
	say "Refusing is not a verdict: nothing was tested."
	exit 2
}

say "mongo-conformance: ${#INVOCATIONS[@]} invocation(s) derived from $WORKFLOW"

command -v docker > /dev/null 2>&1 || {
	say "mongo-conformance: docker is not on PATH, and this member needs a real replica set"
	say "(change streams and transactions). Refusing is not a verdict."
	exit 2
}
# The BINARY is not the service, and this is the frequent case rather than the
# exotic one: a stopped daemon, a user outside the docker group, a rootless
# daemon that was never started. Without this probe `docker run` fails under
# `set -e` and the member exits 1 — "a member is red" — about a machine that
# cannot judge at all.
# Bounded: a socket that accepts and then says nothing would hang this member
# for as long as the operator is willing to wait, where every wait below has a
# ceiling. A warm `docker info` here is 0.03 s (five runs), so 20 s is ~650x
# it — sized for a cold daemon, not for the usual case.
#
# `timeout` is a HOST binary: devbox pins no coreutils, so it can be missing
# (a BSD userland, a slim container image). Checked, because without this the
# absence arrives as "the daemon did not answer" with the real reason
# swallowed by the redirection — a refusal pointing at the wrong thing.
command -v timeout > /dev/null 2>&1 || {
	say "mongo-conformance: timeout(1) is not on PATH, so the docker probe below cannot be bounded"
	say "and a hung daemon would hang this member. devbox pins no coreutils; install one or run"
	say "this where timeout exists. Refusing is not a verdict."
	exit 2
}
timeout 20 docker info > /dev/null 2>&1 || {
	say "mongo-conformance: docker is on PATH but its daemon did not answer within 20 s (stopped,"
	say "unreachable socket, or hung). Refusing is not a verdict."
	exit 2
}

# ---------------------------------------------------------------------------
# The replica set. Three details that each cost a session — see
# docs/development.md; they are repeated as code, not as a comment pointing at
# a comment.
# ---------------------------------------------------------------------------
# Both, because a second `trap … EXIT` REPLACES the first: the earlier one
# removed $YQERR, and installing this one alone would leak it.
#
# The trap removes ONLY a container this run created, judged by a LABEL the
# start stamps with this run's own token and read back at removal — never by
# the name alone. A name is not ownership: a pinned name already in use is
# someone else's replica set, and a start that refused on it must leave that
# set alone; a start that half-failed under this run's name carries the token
# and is removed. No pre-start `docker rm` either — that line removed a
# sibling run's set.
RUN_TOKEN="$$-$(od -An -N8 -tx8 /dev/urandom | tr -d ' \n')"
OWNER_LABEL=io.iterion.mongo-conformance.run
cleanup() {
	if [ "$(docker inspect -f "{{index .Config.Labels \"$OWNER_LABEL\"}}" "$CONTAINER" 2> /dev/null)" = "$RUN_TOKEN" ]; then
		docker rm -f "$CONTAINER" > /dev/null 2>&1 || true
	fi
	rm -f "$YQERR"
}
trap cleanup EXIT

# A free port, asked of the kernel: bind port 0 on the loopback the suites
# connect to, read what it gave, release it. A port taken between the release
# and docker's bind makes the start refuse below — a refusal, never a red.
if [ -z "$PORT" ]; then
	PORT=$(python3 -I -c "
import socket
s = socket.socket()
s.bind(('127.0.0.1', 0))
print(s.getsockname()[1])
s.close()
" 2> "$EVIDENCE/port-alloc.err") || PORT=""
	[ -n "$PORT" ] || {
		say "mongo-conformance: the kernel gave no free port (python3 missing, or no loopback):"
		say "  $(cat "$EVIDENCE/port-alloc.err")"
		say "Pin one with ITERION_MONGO_CONF_PORT. Refusing is not a verdict."
		exit 2
	}
fi
case "$PORT" in
'' | *[!0-9]*)
	say "mongo-conformance: port '$PORT' is not a number (ITERION_MONGO_CONF_PORT?). Refusing is not a verdict."
	exit 2
	;;
esac
say "mongo-conformance: container $CONTAINER on 127.0.0.1:$PORT"

# mongod listens on the PUBLISHED port inside the container too, so the member
# it advertises resolves to itself. `-p 27018:27017` with a member advertised
# as localhost:27018 never initiates. And --ulimit nofile is not optional: the
# suites create a fresh database with ~10 indexes per subtest, and a default
# descriptor limit makes mongod die with "Too many open files" minutes in,
# which the tests then report as "connection refused". enableTestCommands is
# the job's own flag: the store suites inject faults through configureFailPoint.
# Guarded rather than left to `set -e`: an image this host cannot pull (no
# network), a port or a pinned name already taken is a machine that cannot
# judge, not a red tree.
docker run --rm -d --name "$CONTAINER" --label "$OWNER_LABEL=$RUN_TOKEN" --ulimit nofile=131072:131072 \
	-p "127.0.0.1:$PORT:$PORT" mongo:8.0 \
	--replSet rs0 --bind_ip_all --port "$PORT" --setParameter enableTestCommands=1 > /dev/null || {
	say "mongo-conformance: the mongo:8.0 container would not start (an image this host cannot"
	say "pull, port $PORT already taken, or the name $CONTAINER already in use). Refusing is not"
	say "a verdict."
	exit 2
}

# Wait for mongod to ACCEPT A CONNECTION before initiating. `docker run -d`
# returns as soon as the container exists, not when the server is listening,
# and `rs.initiate` against a socket nobody is on answers
# `MongoNetworkError: connect ECONNREFUSED` — measured, on the first run of
# this script. The CI job polls the same ping for the same reason; leaving it
# out is how a local member reports a refusal for a replica set that was
# merely slower than the next line.
up=""
for _ in $(seq 1 30); do
	if docker exec "$CONTAINER" mongosh --port "$PORT" --quiet \
		--eval 'db.runCommand({ping:1})' > /dev/null 2>&1; then
		up=yes
		break
	fi
	sleep 2
done
if [ -z "$up" ]; then
	say "mongo-conformance: mongod never accepted a connection on port $PORT."
	docker logs "$CONTAINER" > "$EVIDENCE/mongod.log" 2>&1 || true
	say "mongod's log: $EVIDENCE/mongod.log. Refusing is not a verdict: nothing was tested."
	exit 2
fi

docker exec "$CONTAINER" mongosh --port "$PORT" --quiet \
	--eval "try { rs.status() } catch (e) { rs.initiate({ _id: 'rs0', members: [{ _id: 0, host: 'localhost:$PORT' }] }) }" \
	> /dev/null

# POLL for PRIMARY. A single status read is not a wait: go test connecting
# mid-election answers ReplicaSetNoPrimary, which reads as a store regression
# on whatever change happens to be in the tree.
state=""
for _ in $(seq 1 30); do
	state=$(docker exec "$CONTAINER" mongosh --port "$PORT" --quiet \
		--eval 'try { print(rs.status().members[0].stateStr) } catch (e) { print("NOTREADY") }' 2> /dev/null | tail -1 || true)
	[ "$state" = "PRIMARY" ] && break
	sleep 2
done
if [ "$state" != "PRIMARY" ]; then
	say "mongo-conformance: the replica set never became PRIMARY (last state: ${state:-none})."
	say "Refusing is not a verdict: nothing was tested."
	docker logs "$CONTAINER" > "$EVIDENCE/mongod.log" 2>&1 || true
	say "mongod's log: $EVIDENCE/mongod.log"
	exit 2
fi
say "mongo-conformance: rs0 primary elected on port $PORT"

# Probe the path THE TESTS take, not the one docker exec takes.
#
# `docker exec mongosh` runs INSIDE the container and proves only that mongod
# is alive. The suites connect from this process's network namespace to the
# PUBLISHED port, and those are not the same route: measured 2026-11-12, a
# command confined by Claude Code's bubblewrap sandbox gets its own loopback,
# so `docker exec … ping` answered ok while a plain TCP connect to
# 127.0.0.1:<port> was refused. Without this probe the member then spent 60
# seconds per package tree failing with `ReplicaSetNoPrimary … connection
# refused` — 29 trees of nothing, reported in a shape that reads as a store
# regression on whatever change happens to be in the tree.
#
# The container's own IP is not a way round it: measured the same day,
# 172.17.0.2:27020 answered `Network is unreachable` from the same shell. The
# sandbox reaches no docker network at all.
#
# A control that certifies the wrong route certifies nothing.
if ! python3 -I -c "
import socket, sys
s = socket.socket(); s.settimeout(5)
try:
    s.connect(('127.0.0.1', $PORT))
except Exception as e:
    print(type(e).__name__ + ': ' + str(e), file=sys.stderr); sys.exit(1)
" 2> "$EVIDENCE/port-probe.err"; then
	say "mongo-conformance: this process cannot reach the published port 127.0.0.1:$PORT:"
	say "  $(cat "$EVIDENCE/port-probe.err")"
	say ""
	say "mongod is alive — docker exec reached it — but the suites connect from HERE, and this"
	say "network namespace has no route to a host-published port. A confined shell (bubblewrap,"
	say "a container without host networking, a restricted CI runner) looks exactly like this."
	say "Run the member from a plain shell on the host, or give this one host networking."
	say "Refusing is not a verdict: nothing was tested."
	exit 2
fi
say "mongo-conformance: the published port answers from this process too"

# ---------------------------------------------------------------------------
# Run each invocation, read its own exit code, keep going.
# ---------------------------------------------------------------------------
export ITERION_TEST_MONGO_URI="mongodb://localhost:$PORT/?replicaSet=rs0"
failed=0
i=0
: > "$EVIDENCE/mongo-conformance.matrix"
for inv in "${INVOCATIONS[@]}"; do
	i=$((i + 1))
	log="$EVIDENCE/mongo-conformance.$i.log"
	say "mongo-conformance: [$i/${#INVOCATIONS[@]}] $inv"
	# Redirected to a FILE and the code read on the very next line. Never a
	# pipe on a gate command: `| head` closes the pipe, SIGPIPE kills the run,
	# and the status read is head's — this repository announced a green Go
	# suite over a red package that way.
	set +e
	eval "$inv" > "$log" 2>&1
	rc=$?
	set -e
	printf '%d\t%d\t%s\t%s\n' "$i" "$rc" "$log" "$inv" >> "$EVIDENCE/mongo-conformance.matrix"
	if [ "$rc" -ne 0 ]; then
		failed=1
		say "mongo-conformance: invocation $i FAILED (rc=$rc) — $log"
		grep -E '^(--- FAIL|FAIL|panic:)' "$log" | head -20 >&2 || true
	fi
done

say ""
# Counted on the MATRIX, not on the loop variable: `i` is incremented inside
# the body, so it could only ever equal the plan and the comparison below
# would be decorative. The matrix holds one line per invocation whose exit
# code was actually recorded.
ran=$(wc -l < "$EVIDENCE/mongo-conformance.matrix")
say "mongo-conformance: ran $ran of ${#INVOCATIONS[@]} invocation(s); matrix at $EVIDENCE/mongo-conformance.matrix"
cat "$EVIDENCE/mongo-conformance.matrix" >&2
if [ "$ran" -ne "${#INVOCATIONS[@]}" ]; then
	say "mongo-conformance: ran $ran of ${#INVOCATIONS[@]} — the member did not finish its own plan."
	exit 2
fi
exit "$failed"
