#!/usr/bin/env bash
# Starts a Gitea server in a container, with Git and LFS behind one port, fills two private
# repositories with the same commits, one in each object format, and writes the tests' variables
# to a file.
#
# Usage: start.sh <file for the variables>
# Needs docker, git, git-lfs, curl and sha256sum. The server listens on 127.0.0.1 only.
set -euo pipefail

env_file=${1:?usage: start.sh <file for the variables>}
# The script changes directory further down.
case $env_file in
  /*) ;;
  *) env_file=$PWD/$env_file ;;
esac
container=${GITLFS_CSI_TEST_CONTAINER:-gitlfs-csi-test-servers}
port=${GITLFS_CSI_TEST_PORT:-3900}
url=http://127.0.0.1:$port
user=tester
password=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')

docker rm -f "$container" >/dev/null 2>&1 || true
# The server's data is kept in memory: it goes away with the container, and the database is set
# up much faster than on a slow disk.
docker run -d --name "$container" --tmpfs /data -p "127.0.0.1:$port:3000" \
  -e GITEA__security__INSTALL_LOCK=true \
  -e GITEA__server__ROOT_URL="$url/" \
  -e GITEA__server__LFS_START_SERVER=true \
  -e GITEA__database__DB_TYPE=sqlite3 \
  -e GITEA__service__DISABLE_REGISTRATION=true \
  gitea/gitea:latest >/dev/null

for _ in $(seq 1 180); do
  if curl -fsS -o /dev/null "$url/api/healthz" 2>/dev/null; then break; fi
  sleep 1
done
curl -fsS -o /dev/null "$url/api/healthz"

docker exec -u git "$container" gitea admin user create --username "$user" --password "$password" \
  --email "$user@example.test" --must-change-password=false >/dev/null
api() {
  curl -fsS -u "$user:$password" -H 'Content-Type: application/json' "$@" >/dev/null
}
api -d '{"name": "example", "private": true, "default_branch": "main", "object_format_name": "sha1"}' "$url/api/v1/user/repos"
api -d '{"name": "example-sha256", "private": true, "default_branch": "main", "object_format_name": "sha256"}' "$url/api/v1/user/repos"
# A repository that was renamed: the server answers requests for its old name with a redirect.
# It gets the commits of the SHA-1 repository.
api -d '{"name": "renamed-from", "private": true, "default_branch": "main", "object_format_name": "sha1"}' "$url/api/v1/user/repos"
api -X PATCH -d '{"name": "renamed-to"}' "$url/api/v1/repos/$user/renamed-from"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The files stored in LFS and the large file stored in Git are made once, so both repositories
# hold the same content.
mkdir "$work/content"
for size in 1024 65536 1048576 4194304 8388608; do
  head -c "$size" /dev/urandom > "$work/content/large-$size.bin"
done
# Large enough for a fetch to take more than one read.
head -c 3145728 /dev/urandom | base64 > "$work/content/text.txt"

# commit records everything in the working tree and prints the new commit's id.
commit() {
  git add -A
  git commit -q -m "$1"
  git rev-parse HEAD
}

# seed fills the repository <name> with four commits in the object format <format> and sets the
# variables plain, with_objects and tip to the ids of the last three.
seed() {
  local name=$1 format=$2
  mkdir "$work/$name"
  cd "$work/$name"
  git init -q -b main --object-format="$format" .
  git config user.name "$user"
  git config user.email "$user@example.test"
  git config commit.gpgsign false
  git lfs install --local >/dev/null

  echo "A repository for the tests of gitlfs-csi." > README.md
  first=$(commit "Add the README")

  # A commit with a parent that no branch points at, and without LFS objects: quick to fetch.
  mkdir data
  printf '{"name": "test"}\n' > data/config.json
  printf '#!/bin/sh\necho ok\n' > data/run.sh
  chmod +x data/run.sh
  plain=$(commit "Add files stored in Git")

  # The same, with LFS objects, a symbolic link, the large file stored in Git, and the manifest
  # the tests compare a tree with.
  git lfs track 'data/*.bin' >/dev/null
  cp "$work"/content/large-*.bin "$work/content/text.txt" data/
  ln -s data/config.json link
  (cd data && sha256sum config.json run.sh text.txt large-*.bin > SHA256SUMS)
  with_objects=$(commit "Add files stored in LFS and the manifest")

  echo "The tip of main." >> README.md
  tip=$(commit "Change the README")

  # A branch the tests move between commits. It starts at the first commit.
  git branch moving "$first"
  # Two tags: one that is only a name for the tip, one with a tag object of its own, on the
  # first commit.
  git tag light "$tip"
  git tag -a -m "The first commit" annotated "$first"
  git push -q "http://$user:$password@127.0.0.1:$port/$user/$name.git" main moving light annotated
  if [ "$name" = example ]; then
    git push -q "http://$user:$password@127.0.0.1:$port/$user/renamed-to.git" main
  fi
}

seed example sha1
sha1_plain=$plain sha1_with_objects=$with_objects sha1_tip=$tip
seed example-sha256 sha256

cat > "$env_file" <<VARIABLES
export LFSCSI_TEST_GIT_URL=$url/$user/example.git
export LFSCSI_TEST_GIT_USERNAME=$user
export LFSCSI_TEST_GIT_PASSWORD=$password
export LFSCSI_TEST_GIT_REDIRECT_URL=$url/$user/renamed-from.git
export LFSCSI_TEST_COMMIT=$sha1_tip
export LFSCSI_TEST_NON_TIP_COMMITS=$sha1_plain,$sha1_with_objects
export LFSCSI_TEST_SHA256_GIT_URL=$url/$user/example-sha256.git
export LFSCSI_TEST_SHA256_COMMIT=$tip
export LFSCSI_TEST_SHA256_NON_TIP_COMMITS=$plain,$with_objects
export LFSCSI_TEST_MANIFEST=data/SHA256SUMS
export LFSCSI_TEST_BRANCH=main
export LFSCSI_TEST_MOVING_BRANCH=moving
export LFSCSI_TEST_TAG=light
export LFSCSI_TEST_ANNOTATED_TAG=annotated
export LFSCSI_TEST_LFS_URL=$url/$user/example.git/info/lfs
VARIABLES
echo "test servers are up at $url; variables written to $env_file"
