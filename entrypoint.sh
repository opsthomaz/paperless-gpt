#!/bin/sh
set -e

# Directories that hold what the service writes. Mount volumes on the first
# four to keep it. Everything else under /app (the binary, this script, the
# bundled default prompts) belongs to root and is never handed to the service
# account.
STATE_DIRS="/app/prompts /app/config /app/db /app/claude"
SERVICE_HOME=/home/paperless-gpt

# When not running as root, skip user/group creation and privilege drop.
# This covers Kubernetes runAsNonRoot and docker run --user scenarios
# where the entrypoint does not have permissions for addgroup/adduser/
# mkdir/chown/su-exec. The binary runs directly as the container's user.
if [ "$(id -u)" -ne 0 ]; then
    # The image ships these directories owned by 10001:10001, and a new named
    # volume inherits that. Anything else (a bind mount, another user ID) must
    # already be writable by this user: nothing here can change ownership.
    for STATE_DIR in /app/prompts /app/config /app/db; do
        mkdir -p "${STATE_DIR}" 2>/dev/null || true
        if [ ! -d "${STATE_DIR}" ] || [ ! -w "${STATE_DIR}" ]; then
            echo "ERROR: ${STATE_DIR} is not writable by user $(id -u):$(id -g)."
            echo "       Mount a volume there that this user owns (chown $(id -u):$(id -g) on the host),"
            echo "       or start the container as root and set PUID/PGID so the entrypoint prepares it."
            exit 1
        fi
    done
    # State of the Claude Code CLI (personal-account mode). Optional: without
    # a writable directory there only that mode is unavailable.
    mkdir -p /app/claude 2>/dev/null || true
    if [ ! -w /app/claude ]; then
        echo "WARN: /app/claude is not writable by user $(id -u):$(id -g); the Claude Code CLI (personal account mode) cannot keep its state"
    fi
    # The CLI and other tools need a home directory they can write to.
    if [ -z "${HOME}" ] || [ ! -d "${HOME}" ] || [ ! -w "${HOME}" ]; then
        if [ -d "${SERVICE_HOME}" ] && [ -w "${SERVICE_HOME}" ]; then
            HOME="${SERVICE_HOME}"
        else
            HOME=/tmp
        fi
        export HOME
    fi
    exec /app/paperless-gpt "$@"
fi

# Use environment variables PUID/PGID, otherwise default to 10001
PUID=${PUID:-10001}
PGID=${PGID:-10001}

# Validate PUID/PGID before using numeric test operators.
case "${PUID}" in
    ''|*[!0-9]*)
        echo "ERROR: PUID must be a positive integer (got PUID=${PUID})"
        exit 1
        ;;
esac
case "${PGID}" in
    ''|*[!0-9]*)
        echo "ERROR: PGID must be a positive integer (got PGID=${PGID})"
        exit 1
        ;;
esac
if [ "${PUID}" -eq 0 ] || [ "${PGID}" -eq 0 ]; then
    echo "ERROR: PUID and PGID must be positive, non-root IDs (got PUID=${PUID}, PGID=${PGID})"
    exit 1
fi

# Create group/user entries when the requested IDs are not taken yet.
# A GID/UID that already exists (e.g. Alpine ships group "users" with GID 100,
# which Unraid requires as PGID, see #995) is simply reused — privileges are
# dropped by numeric ID below, so a pre-existing entry with a different name
# works just as well. The image already has paperless-gpt as 10001:10001, so
# other IDs get an entry under a name of their own. Creation is best-effort:
# a failure must not prevent startup either.
if ! getent group "${PGID}" >/dev/null 2>&1; then
    GROUP_NAME=paperless-gpt
    if getent group "${GROUP_NAME}" >/dev/null 2>&1; then
        GROUP_NAME="paperless-gpt-${PGID}"
    fi
    addgroup -g "${PGID}" "${GROUP_NAME}" \
        || echo "WARN: could not create group ${GROUP_NAME} (GID ${PGID}); continuing with numeric GID"
fi

if ! getent passwd "${PUID}" >/dev/null 2>&1; then
    GROUP_NAME=$(getent group "${PGID}" | cut -d: -f1)
    USER_NAME=paperless-gpt
    if getent passwd "${USER_NAME}" >/dev/null 2>&1; then
        USER_NAME="paperless-gpt-${PUID}"
    fi
    adduser -D -H -S -h "${SERVICE_HOME}" -s /sbin/nologin -G "${GROUP_NAME:-nogroup}" -u "${PUID}" "${USER_NAME}" \
        || echo "WARN: could not create user ${USER_NAME} (UID ${PUID}); continuing with numeric UID"
fi

# Files the service creates are private to its user and group.
umask 027

# Only mutable state belongs to the runtime account. The executable,
# entrypoint, and bundled defaults remain root-owned and non-writable.
for MUTABLE_DIR in ${STATE_DIRS} "${SERVICE_HOME}"; do
    if ! mkdir -p "${MUTABLE_DIR}"; then
        echo "WARN: could not create ${MUTABLE_DIR}; continuing without it"
        continue
    fi
    # Reclaim the mount root first so restarts work with only CHOWN, SETUID,
    # and SETGID capabilities even when the previous run left it mode 0750.
    # On a host directory (bind mount) this ends with the directory itself
    # owned by ${PUID}:${PGID} with mode 0750, as on a named volume.
    if ! { chown 0:0 "${MUTABLE_DIR}" && chmod 0750 "${MUTABLE_DIR}"; }; then
        # A read-only mount, or a file system that does not keep ownership.
        # The service reports what it cannot write when it needs to.
        echo "WARN: could not set owner and mode of ${MUTABLE_DIR}; leaving it as it is"
        continue
    fi
    # Hand over what is inside: files created by a different user ID before,
    # or by a root shell (docker exec runs as root, for example a CLI login
    # that writes /app/claude). -h changes a symbolic link itself and never
    # the file it points to: without it, a link placed in one of these
    # directories would make root give away a file outside of them. This
    # walks the state directories only, which are small, never all of /app.
    # Not fatal: with capabilities dropped (cap_drop: ALL) root cannot enter
    # a subdirectory that is private to the service, and that one already
    # belongs to it.
    chown -hR "${PUID}:${PGID}" "${MUTABLE_DIR}" \
        || echo "WARN: could not change the owner of everything in ${MUTABLE_DIR} (expected with reduced capabilities when it has private subdirectories)"
    # The directory itself, whatever the walk above reached.
    chown "${PUID}:${PGID}" "${MUTABLE_DIR}" \
        || echo "WARN: could not hand ${MUTABLE_DIR} to ${PUID}:${PGID}"
done

# Drop privileges and execute the main application. Numeric uid:gid makes
# su-exec apply exactly the requested IDs, independent of which passwd/group
# entry (if any) they resolve to. HOME is set after the drop (via env) because
# su-exec overwrites it with the home dir of whatever passwd entry the UID
# resolves to (e.g. "/" for a pre-existing nobody/65534).
echo "Starting application as ${PUID}:${PGID}"
exec su-exec "${PUID}:${PGID}" env HOME="${SERVICE_HOME}" /app/paperless-gpt "$@"
