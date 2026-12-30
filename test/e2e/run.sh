#!/usr/bin/env bash
# Test de bout en bout de l'agent : un vrai Kubernetes (k3s) dans un conteneur, le chart Helm,
# et une fausse API qui note ce que l'agent envoie. Il faut Docker et helm. KEEP=1 garde les conteneurs.
# Les filtres jq sont entre apostrophes : leurs $ ne sont pas des variables du shell.
# shellcheck disable=SC2016
set -euo pipefail

cd "$(dirname "$0")/../.."
ROOT=$PWD
OUT=$ROOT/test/e2e/out
mkdir -p "$OUT"
K3S=monitaroo-kubernetes-e2e
CTR=monitaroo-kubernetes-e2e-api
VERSION=$(sed -n 's/^version: //p' chart/Chart.yaml)-e2e
IMAGE=monitaroo-kubernetes-agent
GO_IMAGE=$(sed -n 's/^GO_IMAGE ?= //p' Makefile)
TEAM=mtt_e2eTeamToken0123456789abcdefghijklmnop
K3S_IMAGE=${K3S_IMAGE:-rancher/k3s:v1.36.1-k3s1}
SA=system:serviceaccount:monitaroo:monitaroo-agent
REPORTS='[.[] | select(.path == "/api/agent/v1/cluster/report")]'

cleanup() { [ -n "${KEEP:-}" ] || docker rm -fv "$CTR" "$K3S" >/dev/null 2>&1 || true; }
trap cleanup EXIT

pass=0
fail=0
check() { # check <nom> <commande…>
	local name=$1
	shift
	if "$@"; then
		echo "  ok     $name"
		pass=$((pass + 1))
	else
		echo "  ÉCHEC  $name"
		fail=$((fail + 1))
	fi
}
# q interroge le journal de la fausse API, jqf applique jq à son entrée standard (jq est dans le conteneur).
q() { docker exec "$CTR" jq -s "$@" /srv/requests.jsonl; }
jqf() { docker exec -i "$CTR" jq "$@"; }
wait_for() { # wait_for <secondes> <filtre jq renvoyant un nombre>
	for _ in $(seq 1 $(($1 / 5))); do
		[ "$(q "$2")" -gt 0 ] && return 0
		sleep 5
	done
	return 1
}
kc() { docker exec -i "$K3S" kubectl "$@"; }
can() { [ "$(kc auth can-i "$@" --as="$SA" 2>/dev/null)" = yes ]; }
cannot() { ! can "$@"; }
# state <section> : dernière valeur envoyée d'une section.
state() { q -c "[${REPORTS}[] | .body.state.$1 // empty] | last"; }
workload() { state workloads | jqf -r ".[] | select(.namespace == \"boutique\" and .name == \"$1\") | $2"; }

case $(docker info --format '{{.Architecture}}') in
	aarch64 | arm64) ARCH=arm64 ;;
	*) ARCH=amd64 ;;
esac

echo "== Construction ($ARCH)"
docker run --rm -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH="$ARCH" -v "$ROOT":/src -w /src \
	-v monitaroo-agent-gocache:/root/.cache "$GO_IMAGE" go build -o test/e2e/out/fakeapi ./test/fakeapi
docker build -q --build-arg VERSION="$VERSION" -t "$IMAGE:$VERSION" . >/dev/null
helm lint chart --set token=x >"$OUT/lint.txt" 2>&1 && lint=0 || lint=$?
check "chart valide" test "$lint" = 0

echo "== Kubernetes ($K3S_IMAGE)"
docker rm -fv "$CTR" "$K3S" >/dev/null 2>&1 || true
docker run -d --name "$K3S" --privileged --tmpfs /run --tmpfs /var/run "$K3S_IMAGE" \
	server --disable traefik --disable metrics-server --disable servicelb >/dev/null
docker run -d --name "$CTR" --network "container:$K3S" -v "$OUT/fakeapi":/fakeapi:ro alpine:3 \
	sh -c "mkdir -p /srv/dl && apk add -q jq && exec /fakeapi -addr :8080 -team-token $TEAM" >/dev/null
for _ in $(seq 1 60); do [[ $(kc get nodes 2>/dev/null) == *' Ready'* ]] && break; sleep 2; done
docker save "$IMAGE:$VERSION" | docker exec -i "$K3S" ctr -n k8s.io images import - >/dev/null
kc apply -f - <test/e2e/cluster.yaml >/dev/null
node_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$K3S")

echo "== 1. Installation par le chart"
helm template monitaroo chart --namespace monitaroo --set token="$TEAM" --set name="Boutique e2e" --set project=12 \
	--set environment=production --set apiUrl="http://$node_ip:8080" --set image.repository=$IMAGE \
	--set image.tag="$VERSION" >"$OUT/manifest.yaml"
kc create namespace monitaroo >/dev/null
# Le niveau le plus strict de Kubernetes : un pod qui demanderait un privilège serait refusé.
kc label namespace monitaroo pod-security.kubernetes.io/enforce=restricted >/dev/null
kc apply -f - <"$OUT/manifest.yaml" >/dev/null
check "pod en marche, accepté par le niveau « restricted »" kc -n monitaroo rollout status deploy/monitaroo-agent --timeout=90s
wait_for 60 "$REPORTS | length" || true
# Le manifeste pour kubectl : le jeton est dans un Secret créé à part, jamais dans le fichier.
helm template monitaroo chart --namespace monitaroo --set existingSecret=monitaroo-agent >"$OUT/kubectl.yaml"
check "manifeste pour kubectl accepté, sans Secret" bash -c \
	"! grep -q '^kind: Secret' '$OUT/kubectl.yaml' && docker exec -i $K3S kubectl apply --dry-run=server -f - <'$OUT/kubectl.yaml' >/dev/null"
q '[.[] | select(.path == "/api/agent/v1/cluster/register")]' >"$OUT/register.json"
check "inscription avec nom, projet et environnement" test \
	"$(jqf -c '[.[0].status, .[0].auth, .[0].body.name, .[0].body.project_id, .[0].body.environment]' <"$OUT/register.json")" = '[201,"team","Boutique e2e",12,"production"]'
check "identifiant du cluster : celui de kube-system" test \
	"$(jqf -r '.[0].body.facts.uid' <"$OUT/register.json")" = "$(kc get namespace kube-system -o 'jsonpath={.metadata.uid}')"

echo "== 2. Droits"
for r in nodes pods persistentvolumeclaims deployments.apps statefulsets.apps daemonsets.apps cronjobs.batch jobs.batch; do
	check "peut lister $r" can list "$r" -A
done
check "peut lire la consommation des nœuds" can get nodes --subresource=stats
for r in secrets configmaps events serviceaccounts; do check "ne peut pas lire $r" cannot get "$r" -A; done
check "ne peut pas lire les journaux" cannot get pods --subresource=log -A
check "ne peut pas ouvrir de session dans un pod" cannot create pods --subresource=exec -A
check "ne peut pas passer par le relais des nœuds" cannot get nodes --subresource=proxy
for v in create update patch delete; do check "ne peut pas $v" cannot "$v" deployments.apps -A; done

echo "== 3. État"
wait_for 120 "[${REPORTS}[] | .body.state.workloads // empty | .[] | select(.name == \"boucle\" and .pods[0].status == \"CrashLoopBackOff\")] | length" || true
wait_for 120 "[${REPORTS}[] | .body.state.workloads // empty | .[] | select(.name == \"sain\" and .ready == 2)] | length" || true
state facts >"$OUT/facts.json"
check "version et distribution ($(jqf -c '[.version, .distribution]' <"$OUT/facts.json"))" test "$(jqf -r .distribution <"$OUT/facts.json")" = k3s
check "un nœud prêt, avec sa place" test "$(state nodes | jqf -c '[length, .[0].ready, .[0].allocatable.cpu > 0, .[0].requested.cpu > 0.2]')" = '[1,true,true,true]'
check "workload sain : 2 pods sur 2" test "$(workload sain '[.desired, .ready, .updating, .pods_count, .images[0]] | tostring')" = '[2,2,false,2,"busybox:1.37"]'
check "réservation et limite d'un pod" test "$(workload sain '[.pod_requests.cpu, .pod_limits.memory] | tostring')" = '[0.1,67108864]'
check "pod en boucle, avec son code de sortie" test "$(workload boucle '[.ready, .pods[0].status, .pods[0].exit_code, .pods[0].container] | tostring')" = '[0,"CrashLoopBackOff",3,"app"]'
check "pod sans place, et pourquoi" test "$(workload trop-gros '.pods[0] | [.status, (.message | contains("Insufficient cpu"))] | tostring')" = '["Unschedulable",true]'
check "image introuvable ($(workload image-absente '.pods[0].status'))" grep -Eq '^(ErrImagePull|ImagePullBackOff)$' <(workload image-absente '.pods[0].status')
check "volume rattaché à son workload" test "$(state volumes | jqf -c '.[] | [.name, .phase, .size, .workloads[0].name]')" = '["donnees","Bound",1073741824,"sain"]'
wait_for 120 "[${REPORTS}[] | .body.state.workloads // empty | .[] | select(.name == \"tache\" and .run.last_result == \"failed\")] | length" || true
check "tâche planifiée en échec" test "$(workload tache '[.kind, .run.last_result, .run.failed_reason] | tostring')" = '["CronJob","failed","BackoffLimitExceeded"]'

echo "== 4. Consommation (deux mesures, 5 minutes au plus)"
wait_for 330 "[${REPORTS}[] | .body.samples[]] | if length > 1 then 1 else 0 end" || true
q "[${REPORTS}[] | .body.samples[]]" >"$OUT/samples.json"
check "deux mesures à 5 minutes d'écart" test "$(jqf '(.[1].time | fromdate) - (.[0].time | fromdate)' <"$OUT/samples.json")" = 300
check "kubelet lu avec un certificat vérifié" test "$(state agent | jqf -c .)" = '{"api":"ok","kubelets_read":1,"kubelets_failed":[]}'
# Les deux pods tournent à vide, bridés à 0,2 cœur chacun : 0,4 en régime établi, un peu moins sur
# l'intervalle où ils ont démarré.
cpu=$(jqf '.[1].workloads[] | select(.name == "sain") | .cpu' <"$OUT/samples.json")
check "processeur du workload sain : $cpu cœur, 0,3 à 0,42 attendu" test "$(jqf -n --argjson cpu "$cpu" '$cpu > 0.3 and $cpu < 0.42')" = true
check "nœud : processeur, mémoire et disque" test "$(jqf -c '.[1].nodes[0] | [.cpu >= 0.4, .memory > 0, .disk_used > 0, .disk_total > .disk_used]' <"$OUT/samples.json")" = '[true,true,true,true]'

echo "== 5. Ce qui sort du cluster"
docker exec "$CTR" cat /srv/requests.jsonl >"$OUT/requests.jsonl"
kc -n monitaroo exec deploy/monitaroo-agent -- /monitaroo-kubernetes-agent collect -duration 2s >"$OUT/collect.json" 2>/dev/null || true
check "collect montre ce qui part, dans le pod" test "$(jqf -c '[(.state | keys), (.samples | length)]' <"$OUT/collect.json")" = '[["agent","facts","nodes","volumes","workloads"],1]'
check "sans secret non plus" bash -c "! grep -q secret-e2e '$OUT/collect.json'"
check "aucun secret d'application dans les envois" bash -c "! grep -q secret-e2e '$OUT/requests.jsonl'"
check "ni le jeton de l'équipe" bash -c "! grep -q $TEAM '$OUT/requests.jsonl'"
check "envois compressés, tous acceptés" test "$(q -c "[${REPORTS}[] | [.encoding, .status]] | unique")" = '[["gzip",202]]'

echo "== 6. Redémarrage du pod"
kc -n monitaroo delete pod -l app.kubernetes.io/name=monitaroo-agent --wait=true >/dev/null
wait_for 90 '[.[] | select(.path == "/api/agent/v1/cluster/register")] | if length > 1 then 1 else 0 end' || true
check "même cluster, même jeton : aucun doublon" test \
	"$(q -c '[.[] | select(.path == "/api/agent/v1/cluster/register")] | [(map(.body.agent_token) | unique | length), .[1].status]')" = '[1,200]'
kc -n monitaroo logs deploy/monitaroo-agent >"$OUT/journal.txt"
check "journal sans erreur" bash -c "! grep -Eqi 'cannot|rejected|unexpected|panic' '$OUT/journal.txt'"

echo
echo "$pass vérifications réussies, $fail en échec (traces dans test/e2e/out/)"
[ "$fail" = 0 ]
