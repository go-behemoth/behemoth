#!/usr/bin/env bash
#
# Runs the Kubernetes example of the standalone service in a kind cluster, as
# examples/service/README.md says, and checks that it serves.
#
#   scripts/kubernetes_example.sh [IMAGE]
#
# IMAGE is the image of behemothd to run, behemothd:local by default. When
# Docker doesn't have it, the script builds it from service/Dockerfile. Then
# it:
#
#   1. creates the kind cluster behemoth-example, after it deletes one of
#      that name, and loads IMAGE into it as behemothd:local, the image the
#      example names
#   2. loads the image of PostgreSQL, which the example doesn't include, and
#      starts it in the cluster
#   3. creates the two Secrets, as the README does
#   4. runs the review Job and checks that it prints SQL, then runs the
#      migration Job, and applies the service
#   5. waits for the rollout, and checks that no pod of the service
#      restarted: the service started on a migrated database
#   6. sends a sign-up and a sign-in through a port-forward to the Service
#   7. runs the scenarios of tests/lab that need no more than HTTP requests
#   8. deletes a pod, and checks that its log ends with the line "stopped":
#      the service stopped within the grace period
#
# kubectl reads a kubeconfig of the script's own, so the script never changes
# your current context, and never applies anything to another cluster. It
# deletes the cluster at the end, unless KEEP_CLUSTER=1. On a failure it
# prints the state of the cluster first.
#
# It needs Docker, kind, kubectl, curl, and Go. CI runs it in the job test-image
# of .github/workflows/go.yml.

set -euo pipefail

CLUSTER=behemoth-example
LOCAL_IMAGE=behemothd:local
POSTGRES_IMAGE=postgres:18-alpine
LAB_PORT=30080 # of each node, for the scenarios of tests/lab

die() { echo "kubernetes_example: $*" >&2; exit 1; }
step() { echo; echo "== $*"; }

usage() {
  sed -n '3,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'
  exit 2
}

case "${1:-}" in -h|--help) usage ;; esac
[ $# -le 1 ] || usage
IMAGE=${1:-$LOCAL_IMAGE}

for tool in docker kind kubectl curl go; do
  command -v "$tool" >/dev/null || die "$tool is not installed"
done

REPO=$(cd "$(dirname "$0")/.." && pwd)
EXAMPLE=$REPO/examples/service/kubernetes
WORK=$(mktemp -d)
export KUBECONFIG=$WORK/kubeconfig
PORT_FORWARD=

# diagnose prints what a failure needs: the objects, the events, and the logs.
diagnose() {
  set +e
  echo
  echo "== the state of the cluster"
  kubectl get all,configmaps,secrets -o wide
  kubectl get events --sort-by=.lastTimestamp | tail -30
  kubectl describe pods -l app.kubernetes.io/name=behemothd | tail -60
  kubectl logs -l app.kubernetes.io/name=behemothd --all-containers --prefix --tail=40
}

finish() {
  local status=$?
  [ -z "$PORT_FORWARD" ] || kill "$PORT_FORWARD" 2>/dev/null || true
  [ "$status" = 0 ] || diagnose
  if [ "${KEEP_CLUSTER:-}" = 1 ]; then
    echo "The cluster $CLUSTER stays. Its kubeconfig: kind get kubeconfig --name $CLUSTER"
  else
    kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$status"
}
trap finish EXIT

# wait_job NAME waits up to three minutes for the Job NAME to complete, and
# fails as soon as it has failed.
wait_job() {
  local name=$1 conditions
  for _ in $(seq 180); do
    conditions=$(kubectl get job "$name" -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
    case " $conditions " in
      *" Complete "*) return 0 ;;
      *" Failed "*) kubectl logs "job/$name" >&2 || true; die "the Job $name failed" ;;
    esac
    sleep 1
  done
  die "the Job $name didn't complete within three minutes"
}

# status METHOD PATH [BODY] prints the status of a request to the service.
status() {
  curl -s -o /dev/null -w '%{http_code}' -X "$1" "http://127.0.0.1:18080$2" \
    -H 'Content-Type: application/json' ${3:+-d "$3"}
}

expect() {
  local want=$1 got=$2 what=$3
  [ "$got" = "$want" ] || die "$what: got $got, want $want"
  echo "$what: $got"
}

kind version
kubectl version --client

step "the image $IMAGE"
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  docker build -f "$REPO/service/Dockerfile" -t "$IMAGE" "$REPO"
fi
[ "$IMAGE" = "$LOCAL_IMAGE" ] || docker tag "$IMAGE" "$LOCAL_IMAGE"

step "the cluster $CLUSTER"
# A cluster left by KEEP_CLUSTER=1 holds a migrated database, on which the
# review prints nothing.
kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
# The port is for the scenarios of tests/lab.
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 3m --config - <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $LAB_PORT, hostPort: $LAB_PORT, listenAddress: 127.0.0.1}
EOF
kind load docker-image "$LOCAL_IMAGE" --name "$CLUSTER"

step "PostgreSQL"
# The cluster would pull the image without Docker's mirrors and login, so
# Docker pulls it. The archive holds one platform: "kind load docker-image"
# asks for all of them, and fails when Docker's containerd image store has
# pulled only one.
docker image inspect "$POSTGRES_IMAGE" >/dev/null 2>&1 || docker pull -q "$POSTGRES_IMAGE"
docker save --platform "linux/$(docker version --format '{{.Server.Arch}}')" -o "$WORK/postgres.tar" "$POSTGRES_IMAGE"
kind load image-archive "$WORK/postgres.tar" --name "$CLUSTER"
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: postgres
spec:
  selector:
    matchLabels:
      app: postgres
  template:
    metadata:
      labels:
        app: postgres
    spec:
      containers:
        - name: postgres
          image: $POSTGRES_IMAGE
          env:
            - {name: POSTGRES_USER, value: behemoth}
            - {name: POSTGRES_PASSWORD, value: behemoth}
            - {name: POSTGRES_DB, value: behemoth}
          ports:
            - containerPort: 5432
          # Over TCP: during its first start the image runs a temporary
          # server on the socket only.
          readinessProbe:
            exec:
              command: [pg_isready, -h, 127.0.0.1, -U, behemoth, -d, behemoth]
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: postgres
spec:
  selector:
    app: postgres
  ports:
    - port: 5432
EOF
kubectl rollout status deployment/postgres --timeout=3m

step "the Secrets"
(
  umask 077
  docker run --rm "$LOCAL_IMAGE" secret generate > "$WORK/1"
  echo 'postgres://behemoth:behemoth@postgres:5432/behemoth?sslmode=disable' > "$WORK/dsn"
)
kubectl create secret generic behemothd-secrets --from-file="$WORK/1" --from-literal=current=1 \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret generic behemothd-database --from-file="$WORK/dsn" \
  --dry-run=client -o yaml | kubectl apply -f -

step "the review Job"
kubectl delete -k "$EXAMPLE/migrate-review" --ignore-not-found
kubectl apply -k "$EXAMPLE/migrate-review"
wait_job behemothd-migrate-review
kubectl logs job/behemothd-migrate-review > "$WORK/review.log"
grep -q 'CREATE TABLE' "$WORK/review.log" || { cat "$WORK/review.log"; die "the review printed no SQL"; }
echo "The review printed $(grep -c 'CREATE TABLE' "$WORK/review.log") CREATE TABLE statements."
kubectl delete -k "$EXAMPLE/migrate-review"

step "the migration Job"
kubectl delete job behemothd-migrate --ignore-not-found
kubectl apply -k "$EXAMPLE/migrate"
wait_job behemothd-migrate
# Through a file: under pipefail, "kubectl logs | head -1" fails with 141
# when kubectl writes again after head has exited (SIGPIPE).
kubectl logs job/behemothd-migrate > "$WORK/migrate.log"
head -1 "$WORK/migrate.log"

step "the service"
kubectl apply -k "$EXAMPLE"
kubectl rollout status deployment/behemothd --timeout=3m
selector='app.kubernetes.io/name=behemothd,!app.kubernetes.io/component'
restarts=$(kubectl get pods -l "$selector" -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{" "}{end}')
for n in $restarts; do
  [ "$n" = 0 ] || die "a pod of the service restarted: restart counts $restarts"
done
echo "Restart counts: $restarts"

step "requests through a port-forward"
kubectl port-forward service/behemothd 18080:80 >"$WORK/port-forward.log" 2>&1 &
PORT_FORWARD=$!
for _ in $(seq 30); do
  [ "$(status GET /healthz)" = 200 ] && break
  sleep 1
done
expect 200 "$(status GET /healthz)" "GET /healthz"
expect 200 "$(status GET /readyz)" "GET /readyz"
credentials='{"email":"ada@example.com","password":"correct horse battery staple"}'
expect 201 "$(status POST /api/auth/sign-up/email "$credentials")" "a sign-up"
expect 200 "$(status POST /api/auth/sign-in/email "$credentials")" "a sign-in"
kill "$PORT_FORWARD"
PORT_FORWARD=

step "the scenarios of tests/lab"
# A port-forward leads to one pod. A Service with a port on the node leads to a pod
# of the cluster's choice for each connection. The lab names the address of each of
# its clients, as an ingress does, so the service has to trust the address that the
# requests come from: the node's own, or its address in the pod network.
node=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
gateway=$(kubectl get nodes -o jsonpath='{.items[0].spec.podCIDR}')
kubectl set env deployment/behemothd "BEHEMOTH_CONFIG__ROUTER__TRUSTED_PROXIES=[$node/32, $gateway]"
kubectl rollout status deployment/behemothd --timeout=3m
kubectl apply -f - <<EOF
apiVersion: v1
kind: Service
metadata:
  name: behemothd-lab
spec:
  type: NodePort
  selector:
    app.kubernetes.io/name: behemothd
  ports:
    - {port: 80, targetPort: http, nodePort: $LAB_PORT}
EOF
for _ in $(seq 30); do
  [ "$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$LAB_PORT/readyz")" = 200 ] && break
  sleep 1
done
(
  cd "$REPO/tests"
  go test ./lab -count=1 -v -run '^(TestFlows|TestForgedAddress|TestOriginBehindAGateway|TestVisitors)$' \
    -target "http://127.0.0.1:$LAB_PORT" -target-base-url https://auth.example.com -target-is-a-test-system
)

step "a pod that stops"
pod=$(kubectl get pods -l "$selector" -o jsonpath='{.items[0].metadata.name}')
kubectl logs -f "$pod" > "$WORK/stop.log" 2>&1 &
logs=$!
kubectl delete pod "$pod" --wait=true --timeout=1m
wait "$logs" || true
last=$(tail -1 "$WORK/stop.log")
case "$last" in
  *'"msg":"stopped"'*) echo "The last line of $pod: $last" ;;
  *) cat "$WORK/stop.log"; die "the log of $pod doesn't end with the line stopped" ;;
esac

step "done"
echo "The Kubernetes example serves."
