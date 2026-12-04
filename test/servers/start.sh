#!/usr/bin/env bash
# Starts a Gitea server in a container, with Git and LFS behind one port, fills a private
# repository with the commits the tests need, and writes the tests' variables to a file.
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
api -d '{"name": "models", "private": true, "default_branch": "main"}' "$url/api/v1/user/repos"
# A repository that was renamed: the server answers requests for its old name with a redirect.
api -d '{"name": "renamed-from", "private": true}' "$url/api/v1/user/repos"
api -X PATCH -d '{"name": "renamed-to"}' "$url/api/v1/repos/$user/renamed-from"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
git init -q -b main .
git config user.name "$user"
git config user.email "$user@example.test"
git config commit.gpgsign false
git lfs install --local >/dev/null

# commit records everything in the working tree and prints the new commit's id.
commit() {
  git add -A
  git commit -q -m "$1"
  git rev-parse HEAD
}

echo "A repository for the tests of gitlfs-csi." > README.md
commit "Add the README" >/dev/null

# A commit with a parent that no branch will point at, and without LFS objects: quick to fetch.
mkdir models
printf '{"name": "test"}\n' > models/config.json
printf '#!/bin/sh\necho ok\n' > models/run.sh
chmod +x models/run.sh
plain=$(commit "Add files stored in Git")

# The same, with LFS objects, a symbolic link, a file in Git that is large enough for a fetch to
# take more than one read, and the manifest the tests compare a tree with.
git lfs track 'models/*.bin' >/dev/null
for size in 1024 65536 1048576 4194304 8388608; do
  head -c "$size" /dev/urandom > "models/weights-$size.bin"
done
head -c 3145728 /dev/urandom | base64 > models/tokens.txt
ln -s models/config.json config.json
(cd models && sha256sum config.json run.sh tokens.txt weights-*.bin > SHA256SUMS)
with_objects=$(commit "Add files stored in LFS and the manifest")

echo "The tip of main." >> README.md
tip=$(commit "Change the README")

git push -q "http://$user:$password@127.0.0.1:$port/$user/models.git" main

cat > "$env_file" <<VARIABLES
export LFSCSI_TEST_GIT_URL=$url/$user/models.git
export LFSCSI_TEST_GIT_USERNAME=$user
export LFSCSI_TEST_GIT_PASSWORD=$password
export LFSCSI_TEST_GIT_REDIRECT_URL=$url/$user/renamed-from.git
export LFSCSI_TEST_COMMIT=$tip
export LFSCSI_TEST_MANIFEST=models/SHA256SUMS
export LFSCSI_TEST_NON_TIP_COMMITS=$plain,$with_objects
export LFSCSI_TEST_LFS_URL=$url/$user/models.git/info/lfs
export LFSCSI_TEST_LFS_USERNAME=$user
export LFSCSI_TEST_LFS_PASSWORD=$password
VARIABLES
echo "test servers are up at $url; variables written to $env_file"
