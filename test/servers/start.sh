#!/usr/bin/env bash
# Starts a Gitea server in a container, with Git and LFS behind one port, and fills it with
# seed.sh, which writes the tests' variables to a file.
#
# Usage: start.sh <file for the variables>
# Needs docker, git, git-lfs, curl and sha256sum. The server listens on 127.0.0.1 only.
set -euo pipefail

env_file=${1:?usage: start.sh <file for the variables>}
container=${GITLFS_CSI_TEST_CONTAINER:-gitlfs-csi-test-servers}
port=${GITLFS_CSI_TEST_PORT:-3900}
url=http://127.0.0.1:$port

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

"$(dirname "$0")/seed.sh" "$url" "$env_file" docker exec -u git "$container"
