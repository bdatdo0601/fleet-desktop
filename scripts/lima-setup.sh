#!/usr/bin/env bash
set -euo pipefail

INSTANCE="${LIMA_INSTANCE:-fleet-desktop}"
DISK_NAME="${LIMA_DISK_NAME:-fleet-desktop-profiles}"
DISK_SIZE="${LIMA_DISK_SIZE:-16GiB}"
PLUGIN_WS_URL="${PLUGIN_WS_URL:-ws://127.0.0.1:18440/ws/worker}"
WORKER_TOKEN="${WORKER_TOKEN:-}"
WORKER_ID="${WORKER_ID:-${INSTANCE}}"
PROFILES_DIR="/var/lib/fleet-desktop/profiles"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
LIMA_YAML="${REPO_ROOT}/vm/lima/fleet-desktop.yaml"
SYSTEMD_DIR="${REPO_ROOT}/vm/systemd"
WORKER_BIN="${REPO_ROOT}/bin/desktop-worker-linux-arm64"

if ! command -v limactl >/dev/null 2>&1; then
  echo "error: limactl is not installed (run: brew install lima)" >&2
  exit 1
fi

if [[ -z "${WORKER_TOKEN}" ]]; then
  echo "error: WORKER_TOKEN environment variable is required" >&2
  exit 1
fi

if ! limactl disk ls --json 2>/dev/null | grep -Eq "\"name\"[[:space:]]*:[[:space:]]*\"${DISK_NAME}\""; then
  echo "Creating persistent Lima disk: ${DISK_NAME} (${DISK_SIZE})"
  limactl disk create "${DISK_NAME}" --size "${DISK_SIZE}"
fi

if ! limactl ls --format '{{.Name}}' 2>/dev/null | grep -Fxq "${INSTANCE}"; then
  echo "Creating Lima VM instance: ${INSTANCE}"
  limactl start --name="${INSTANCE}" --tty=false "${LIMA_YAML}"
else
  echo "Ensuring Lima VM instance is running: ${INSTANCE}"
  limactl start "${INSTANCE}"
fi

echo "Building desktop-worker (linux/arm64)"
mkdir -p "${REPO_ROOT}/bin"
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "${WORKER_BIN}" ./cmd/desktop-worker
)

echo "Installing desktop-worker and systemd units inside ${INSTANCE}"
limactl copy "${WORKER_BIN}" "${INSTANCE}:/tmp/desktop-worker"
limactl copy "${SYSTEMD_DIR}/xvnc.service" "${INSTANCE}:/tmp/xvnc.service"
limactl copy "${SYSTEMD_DIR}/desktop-session.service" "${INSTANCE}:/tmp/desktop-session.service"
limactl copy "${SYSTEMD_DIR}/fleet-desktop-worker.service" "${INSTANCE}:/tmp/fleet-desktop-worker.service"

ENV_TMP="$(mktemp)"
trap 'rm -f "${ENV_TMP}"' EXIT
chmod 0600 "${ENV_TMP}"
cat > "${ENV_TMP}" <<EOF
WORKER_ID=${WORKER_ID}
WORKER_TOKEN=${WORKER_TOKEN}
PLUGIN_WS_URL=${PLUGIN_WS_URL}
DISPLAY=:1
VNC_ADDR=127.0.0.1:5901
PROFILES_DIR=${PROFILES_DIR}
EOF
limactl copy "${ENV_TMP}" "${INSTANCE}:/tmp/worker.env"

limactl shell "${INSTANCE}" -- sudo bash -s -- "${DISK_NAME}" "${PROFILES_DIR}" <<'EOF'
set -euo pipefail
DISK_NAME="$1"
PROFILES_DIR="$2"

DISK_MOUNT="/mnt/lima-${DISK_NAME}"
mkdir -p "${PROFILES_DIR}"
if mountpoint -q "${DISK_MOUNT}" && [[ "${DISK_MOUNT}" != "${PROFILES_DIR}" ]]; then
  if ! mountpoint -q "${PROFILES_DIR}"; then
    mount --bind "${DISK_MOUNT}" "${PROFILES_DIR}"
  fi
  if ! grep -Fq "${DISK_MOUNT} ${PROFILES_DIR} none bind" /etc/fstab; then
    echo "${DISK_MOUNT} ${PROFILES_DIR} none bind 0 0" >> /etc/fstab
  fi
fi

mkdir -p "${PROFILES_DIR}/chromium" "${PROFILES_DIR}/firefox" /etc/fleet-desktop
chown -R fleetdesktop:fleetdesktop "${PROFILES_DIR}"

install -m 0755 /tmp/desktop-worker /usr/local/bin/desktop-worker
install -m 0600 -o fleetdesktop -g fleetdesktop /tmp/worker.env /etc/fleet-desktop/worker.env
install -m 0644 /tmp/xvnc.service /etc/systemd/system/xvnc.service
install -m 0644 /tmp/desktop-session.service /etc/systemd/system/desktop-session.service
install -m 0644 /tmp/fleet-desktop-worker.service /etc/systemd/system/fleet-desktop-worker.service
rm -f /tmp/desktop-worker /tmp/worker.env /tmp/xvnc.service /tmp/desktop-session.service /tmp/fleet-desktop-worker.service

systemctl daemon-reload
systemctl enable --now xvnc.service desktop-session.service fleet-desktop-worker.service
systemctl restart fleet-desktop-worker.service
systemctl --no-pager --lines=5 status xvnc.service desktop-session.service fleet-desktop-worker.service
EOF

echo "Lima setup complete for ${INSTANCE} (persistent profiles at ${PROFILES_DIR})."
