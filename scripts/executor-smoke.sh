#!/bin/sh
# Smoke-tests the executor image: builds it, mounts it read-only at /.mecatl in a
# third-party environment image, starts mecatl-executor serve with throwaway
# mTLS certificates, and checks it through mecaexec.
# With --keep, leaves the container and certificates for manual testing;
# EXECUTOR_SMOKE_PORT pins the host port so it survives a docker restart.
set -eu

keep=false
[ "${1:-}" = --keep ] && keep=true

cd "$(git rev-parse --show-toplevel)"
work=$(mktemp -d "${TMPDIR:-/tmp}/executor-smoke.XXXXXX")
name=executor-smoke-$$
image=mecatl-executor:smoke
# Any image with /bin/sh; pinned by hand, since Renovate doesn't read this file.
env_digest=sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7
env_image=docker.io/library/python:3.13-slim@$env_digest
client_uri=spiffe://mecatl.test/provider
failed=0
passed=false

cleanup() {
	if [ "$passed" = false ]; then
		echo "--- executor logs"
		docker logs "$name" 2>&1 | tail -50 || true
	fi
	if [ "$keep" = false ] || [ "$passed" = false ]; then
		docker rm -f "$name" >/dev/null 2>&1 || true
		rm -rf "$work"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

issue() { # out-prefix CN SAN EKU
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$2" \
		-keyout "$1.key" -out "$1.csr" 2>/dev/null
	printf 'subjectAltName=%s\nextendedKeyUsage=%s\n' "$3" "$4" >"$1.ext"
	openssl x509 -req -in "$1.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" \
		-days 1 -extfile "$1.ext" -out "$1.crt" 2>/dev/null
	rm "$1.csr" "$1.ext"
}

mkdir -p "$work/tls" "$work/provider" "$work/client" "$work/workspace"
# Like the Pod's PVC, the workspace survives a restart; 65532 must write it.
chmod 0777 "$work/workspace"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
	-subj /CN=executor-smoke-ca -keyout "$work/ca.key" -out "$work/ca.crt" 2>/dev/null
issue "$work/tls/tls" executor "DNS:localhost,IP:127.0.0.1" serverAuth
issue "$work/client/client" provider "URI:$client_uri" clientAuth
issue "$work/client/other" other "URI:spiffe://mecatl.test/other" clientAuth
cp "$work/ca.crt" "$work/provider/ca.crt"
printf '%s\n' "$client_uri" >"$work/provider/client-uri"
# The image runs as 65532 and must read the mounted key.
chmod 644 "$work/tls/tls.key"

go build -o "$work/mecaexec" ./cmd/mecaexec
docker build -q -t "$image" -f build/execution-executor/Dockerfile . >/dev/null
docker pull -q "$env_image" >/dev/null
mount=type=image,source=$image,target=/.mecatl,readonly
if ! docker run --rm --mount "$mount" "$env_image" true >/dev/null 2>&1; then
	if [ "${EXECUTOR_SMOKE_REQUIRE_IMAGE_MOUNT:-}" = 1 ]; then
		echo "FAIL image mounts are required but unavailable"
		exit 1
	fi
	echo "no image mounts in this Docker; bind-mounting the executor instead"
	docker build -q -o "type=local,dest=$work/executor" \
		-f build/execution-executor/Dockerfile . >/dev/null
	mount=type=bind,source=$work/executor,target=/.mecatl,readonly
fi
docker run -d --name "$name" -p "127.0.0.1:${EXECUTOR_SMOKE_PORT:-}:7443" \
	--user 65532:65532 --read-only --mount "$mount" \
	--mount "type=bind,source=$work/workspace,target=/workspace" --tmpfs /tmp:exec -w /workspace \
	-v "$work/tls:/etc/mecatl-executor/tls:ro" \
	-v "$work/provider:/etc/mecatl-executor/provider:ro" \
	-e HOME=/workspace -e TMPDIR=/tmp -e USER=nonroot -e LOGNAME=nonroot \
	-e EXECUTOR_SMOKE_ENV=inherited \
	--entrypoint /.mecatl/mecatl-executor \
	"$env_image" serve -listen 0.0.0.0:7443 -files -commands >/dev/null
addr=$(docker port "$name" 7443/tcp | head -1)

mx() {
	"$work/mecaexec" -addr "$addr" -ca "$work/ca.crt" \
		-cert "$work/client/client.crt" -key "$work/client/client.key" "$@"
}

ready=false
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
	if mx -timeout 2s ls >/dev/null 2>&1; then
		ready=true
		break
	fi
	sleep 0.5
done
if [ "$ready" = false ]; then
	echo "FAIL executor did not become ready"
	exit 1
fi

check() { # name want got
	if [ "$2" = "$3" ]; then
		echo "ok   $1"
	else
		printf 'FAIL %s\n  want: %s\n  got:  %s\n' "$1" "$2" "$3"
		failed=1
	fi
}

echo smoke | mx create smoke.txt || true
check "file round trip" smoke "$(mx read smoke.txt 2>&1)"
check "executor runs from /.mecatl" /.mecatl/mecatl-executor \
	"$(mx run "tr '\\0' '\\n' </proc/1/cmdline | head -1" 2>/dev/null)"
check "/.mecatl is read-only" ro \
	"$(mx run "grep ' /.mecatl ' /proc/mounts | cut -d' ' -f4 | cut -d, -f1" 2>/dev/null)"
check "commands run as UID 65532" 65532 "$(mx run 'id -u' 2>/dev/null)"
check "commands inherit the container environment" \
	"$(docker exec "$name" sh -c 'printf %s "$PATH"') inherited" \
	"$(mx run 'printf "%s %s" "$PATH" "$EXECUTOR_SMOKE_ENV"' 2>/dev/null)"
image_env=$(docker image inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$env_image" |
	sed -n 's/^PYTHON_VERSION=//p')
check "commands see the environment image's ENV" "${image_env:-unset in the image}" \
	"$(mx run 'printf %s "$PYTHON_VERSION"' 2>/dev/null)"
rc=0
out=$(mx run 'echo out; exit 3' 2>/dev/null) || rc=$?
check "command output" out "$out"
check "command exit status" 3 "$rc"
check_refused() { # name cert-prefix
	got=$("$work/mecaexec" -addr "$addr" -ca "$work/ca.crt" \
		-cert "$2.crt" -key "$2.key" ls 2>&1 || true)
	case "$got" in
	*"bad certificate"*) check "$1" refused refused ;;
	*) check "$1" refused "$got" ;;
	esac
}
check_refused "server certificate refused as a client" "$work/tls/tls"
check_refused "client certificate with another URI refused" "$work/client/other"

if [ "$failed" -ne 0 ]; then
	exit 1
fi
passed=true
if [ "$keep" = true ]; then
	echo "container $name kept; certificates in $work"
	echo "mecaexec: $work/mecaexec -addr $addr -ca $work/ca.crt" \
		"-cert $work/client/client.crt -key $work/client/client.key"
	echo "cleanup: docker rm -f $name && rm -rf $work"
fi
