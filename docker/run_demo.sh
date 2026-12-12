#!/bin/bash
# RT-K3S demo: (1) offline RealTime plugin checks, (2) control-plane-only k3s with the RT-scheduler.
set -u
D=/opt/rtk3s
fail=0
log() { echo "[demo] $*"; }

log "== 1. RealTime scheduler plugin checks (rtcheck) =="
rtcheck || fail=1

log "== 2. k3s server (control plane only, unprivileged) with RT-Scheduler.yaml =="
k3s server --disable-agent --disable-cloud-controller --disable-network-policy --disable-helm-controller \
  --disable traefik,servicelb,metrics-server,local-storage,coredns \
  --kube-scheduler-arg=config=$D/RT-Scheduler.yaml \
  --kube-controller-manager-arg=controllers=*,-nodelifecycle \
  > /tmp/k3s.log 2>&1 &
K3S=$!
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
for i in $(seq 1 120); do
  kubectl get --raw /readyz >/dev/null 2>&1 && break; sleep 1
done
if ! kubectl get --raw /readyz >/dev/null 2>&1; then
  log "API server not ready"; tail -40 /tmp/k3s.log; log "RESULT: FAIL"; exit 1
fi
kubectl version --short 2>/dev/null | sed 's/^/[demo] /'
# wait for the scheduler to hold the lease
for i in $(seq 1 60); do
  kubectl -n kube-system get lease kube-scheduler >/dev/null 2>&1 && break; sleep 1
done
grep -i -m3 'RT-scheduler\|scheduler.*profile' /tmp/k3s.log | cut -c1-200 | sed 's/^/[demo] k3s.log: /'

for i in $(seq 1 60); do  # pods need the default ServiceAccount (created by controller-manager)
  kubectl get serviceaccount default >/dev/null 2>&1 && break; sleep 1
done
kubectl apply -f $D/nodes.yaml
kubectl get nodes -L RealTimeCriticality

# pod <name> <criticality> <wcet> <deadline>
mkpod() {
cat <<YAML | kubectl apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata: {name: $1}
spec:
  schedulerName: RT-scheduler
  tolerations: [{operator: Exists}]
  containers:
  - name: task
    image: busybox
    realTime: {criticality: "$2", rtWcet: $3, rtDeadline: $4, rtPeriod: $4}
YAML
}
waitpod() {  # wait until scheduled or FailedScheduling
  for i in $(seq 1 30); do
    n=$(kubectl get pod $1 -o jsonpath='{.spec.nodeName}' 2>/dev/null)
    [ -n "$n" ] && { echo "$n"; return; }
    kubectl get events --field-selector involvedObject.name=$1,reason=FailedScheduling -o name 2>/dev/null | grep -q . && { echo "<unschedulable>"; return; }
    sleep 1
  done
  echo "<timeout>"
}

declare -A NODE
sched() { mkpod "$@"; NODE[$1]=$(waitpod $1); log "pod $1 crit=$2 U=$3/$4 -> ${NODE[$1]}"; }

sched a1 A 95 100
sched a2 A 95 100
sched a3 A 95 100
sched a4 A 95 100
sched a5 A 95 100
sched c1 C 50 100
sched big A 390 100

log "stored realTime field of a1: $(kubectl get pod a1 -o jsonpath='{.spec.containers[0].realTime}')"
kubectl get pods -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName,CRIT:.spec.containers[0].realTime.criticality,WCET:.spec.containers[0].realTime.rtWcet,DEADLINE:.spec.containers[0].realTime.rtDeadline
kubectl get events --field-selector involvedObject.name=big,reason=FailedScheduling -o custom-columns=MSG:.message --no-headers | head -1 | sed 's/^/[demo] big: /'
kubectl describe pod a1 | grep -i -A4 'real' | sed 's/^/[demo] describe: /' | head -6

ok() { if eval "$1"; then log "PASS: $2"; else log "FAIL: $2"; fail=1; fi; }
ok '[ -n "$(kubectl get pod a1 -o jsonpath={.spec.containers[0].realTime.rtWcet})" ]' "API server stores the realTime container fields"
X=${NODE[a1]}
ok '[[ $X == rt-a? ]]' "crit-A pod placed on an RT node of criticality A ($X)"
ok '[ "${NODE[a2]}" = "$X" ] && [ "${NODE[a3]}" = "$X" ] && [ "${NODE[a4]}" = "$X" ]' "crit-A pods packed on the same node until U=3.8 (a2..a4 on $X)"
ok '[[ ${NODE[a5]} == rt-a? ]] && [ "${NODE[a5]}" != "$X" ]' "5th crit-A pod (U would exceed 0.95*4) goes to the other A node (${NODE[a5]})"
ok '[ "${NODE[c1]}" = rt-c ]' "crit-C pod isolated on the criticality-C node"
ok '[ "${NODE[big]}" = "<unschedulable>" ]' "pod with U=3.9 rejected by the RT admission test (no node has room)"
ok '! printf "%s\\n" "${NODE[@]}" | grep -qx plain' "no RT pod placed on the node without RealTimeCriticality label"

kill $K3S; wait $K3S 2>/dev/null
if [ $fail = 0 ]; then log "RESULT: PASS"; else log "RESULT: FAIL"; exit 1; fi
