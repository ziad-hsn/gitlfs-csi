#!/usr/bin/env bash
# Runs the storage tests of the Kubernetes e2e suite for external drivers, those named
# "External Storage [Driver: gitlfs-csi] ...", against the driver installed from the chart.
#
# Usage: run.sh
# Needs the variables of "make e2e-servers", LFSCSI_TEST_IMAGE (an image of the driver that the
# cluster's nodes hold), KUBERNETES_VERSION (the cluster's release, whose e2e suite is run), helm,
# kubectl, curl and tar.
set -euo pipefail

root=$(git rev-parse --show-toplevel)
version=${KUBERNETES_VERSION:?set KUBERNETES_VERSION to the release of the cluster, such as v1.37.0}
image=${LFSCSI_TEST_IMAGE:?set LFSCSI_TEST_IMAGE to an image of the driver that the nodes hold}
repository=${LFSCSI_TEST_PUBLIC_GIT_URL:?load the variables of make e2e-servers}
commit=${LFSCSI_TEST_COMMIT:?load the variables of make e2e-servers}
kubeconfig=${KUBECONFIG:-$HOME/.kube/config}
work=$root/bin/external-e2e

rm -rf "$work"
mkdir -p "$work"
curl -fsSL "https://dl.k8s.io/release/$version/kubernetes-test-linux-amd64.tar.gz" |
  tar -xz -C "$work" kubernetes/test/bin/e2e.test
sed -e "s#@REPOSITORY@#$repository#" -e "s#@COMMIT@#$commit#" "$root/test/external-e2e/testdriver.yaml" > "$work/testdriver.yaml"

# The image is on the nodes already: it is never pulled.
helm install gitlfs-csi "$root/charts/gitlfs-csi" --namespace gitlfs-csi --create-namespace \
  --set "image.repository=${image%:*}" --set "image.tag=${image##*:}" --set image.pullPolicy=Never \
  --wait --timeout 5m
finish() {
  kubectl logs --namespace gitlfs-csi --selector app.kubernetes.io/name=gitlfs-csi --all-containers --prefix --tail -1
  helm uninstall gitlfs-csi --namespace gitlfs-csi --wait
}
trap finish EXIT

"$work/kubernetes/test/bin/e2e.test" -ginkgo.v \
  -ginkgo.focus='External.Storage.*gitlfs-csi' -ginkgo.skip='\[Disruptive\]' \
  -storage.testdriver="$work/testdriver.yaml" -kubeconfig="$kubeconfig" -report-dir="$work"
