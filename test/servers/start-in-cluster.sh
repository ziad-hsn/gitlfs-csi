#!/usr/bin/env bash
# Starts the Gitea server of the tests in the cluster kubectl reaches, at a node's address and the
# NodePort of git-server.yaml, and fills it with seed.sh, which writes the tests' variables to a
# file. Pods reach the server at that URL as well as the machine the script runs on, which has to
# reach the nodes' addresses: on Linux, the nodes of a kind cluster.
#
# Usage: start-in-cluster.sh <file for the variables>
# Needs kubectl, git, git-lfs, curl and sha256sum.
set -euo pipefail

env_file=${1:?usage: start-in-cluster.sh <file for the variables>}
here=$(dirname "$0")
namespace=gitlfs-csi-test-servers
node_port=30080

address=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
[ -n "$address" ] || { echo "start-in-cluster.sh: the first node has no InternalIP address" >&2; exit 1; }
url=http://$address:$node_port

kubectl delete namespace "$namespace" --ignore-not-found --wait
sed "s#@ROOT_URL@#$url/#" "$here/git-server.yaml" | kubectl apply -f -
kubectl -n "$namespace" rollout status deployment/git-server --timeout=5m

for _ in $(seq 1 180); do
  if curl -fsS -o /dev/null "$url/api/healthz" 2>/dev/null; then break; fi
  sleep 1
done
curl -fsS -o /dev/null "$url/api/healthz"

"$here/seed.sh" "$url" "$env_file" kubectl -n "$namespace" exec deployment/git-server --
