#!/usr/bin/env bash
# Regenerate the MailCore XCFrameworks after a Go or bridge change.
#
# Why this exists rather than a bare `gomobile bind`:
#
#   gomobile requires golang.org/x/mobile in the module's dependency graph. The
#   only ways to get it there also pull x/mobile's own dependency floors into
#   go.mod (golang.org/x/text v0.42.0, x/net v0.59.0, x/crypto v0.57.0 today).
#   internal/mail -> go-message/charset -> x/text/encoding is on the
#   message-decoding path, so the repository does not let a bind move those
#   versions: this script saves the pinned go.mod/go.sum, adds the mobile
#   dependency only for the duration of the bind, and restores the pins
#   afterwards.
#
#   The pins currently sit at or above those floors, so the bind-time graph
#   selects the same x/text and x/net as the server. That is a property of the
#   current pins, not something the script relies on: `gomobile bind` compiles
#   the bridge with whatever graph go.mod holds at bind time. So the bridge tests
#   and the charset tests (internal/mail, including the charset corpus) run again
#   under the bind-time graph, after it is established and before anything is
#   bound, and the versions that end up in the framework are printed.
#
# Usage:
#   scripts/build-apple-mailcore.sh            # normal build, pins preserved
#   ALLOW_DEP_UPGRADE=1 scripts/...            # keep the upgraded go.mod for review
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUTPUT_DIR="${REPO_ROOT}/build/apple-mailcore"
TARGETS="${TARGETS:-ios,macos}"
PACKAGE="./mobilebridge/"
GOMOBILE_VERSION="$(sed -n 's/^GOMOBILE_VERSION="\(.*\)"$/\1/p' "${REPO_ROOT}/scripts/apple-toolchain.env")"
GOMOBILE_VERSION="${GOMOBILE_VERSION:-latest}"
IOS_MIN_VERSION="$(sed -n 's/^IOS_MIN_VERSION="\(.*\)"$/\1/p' "${REPO_ROOT}/scripts/apple-toolchain.env")"
IOS_MIN_VERSION="${IOS_MIN_VERSION:-18.0}"
MACOS_MIN_VERSION="$(sed -n 's/^MACOS_MIN_VERSION="\(.*\)"$/\1/p' "${REPO_ROOT}/scripts/apple-toolchain.env")"
MACOS_MIN_VERSION="${MACOS_MIN_VERSION:-15.0}"
GO_VERSION="$(sed -n 's/^GO_VERSION="\(.*\)"$/\1/p' "${REPO_ROOT}/scripts/apple-toolchain.env")"

fail() { echo "error: $*" >&2; exit 1; }
note() { echo "-- $*"; }

# verify_deployment_target reads the Mach-O minimum OS out of the built archive.
# gomobile silently defaults the macOS target to the SDK version, so a missing
# flag produces a framework that looks fine and cannot be linked by an app
# supporting macOS 15. Checking the binary is the only reliable signal.
#
# The minimum must equal the product's: a higher one is that failure (the app
# would require a newer system than it promises), and a lower one means the
# flag did not reach the build either. Until review round 3 (N02) this only
# refused a lower value, so the case it was written for passed.
verify_deployment_target() {
  local framework="$1" target="$2" binary dump minos expected
  binary="$(find "${framework}" -type f -path "*/MailCore.framework/*" -name MailCore -print -quit)"
  [[ -n "${binary}" ]] || fail "cannot locate the Mach-O binary inside ${framework}"
  # otool is captured first and parsed second: an awk that exits early closes the
  # pipe, otool dies of SIGPIPE, and `set -o pipefail` would then treat a
  # successful read as a failed command.
  dump="$(otool -l "${binary}" 2>/dev/null || true)"
  minos="$(printf '%s\n' "${dump}" | awk '/LC_BUILD_VERSION/{found=1} found && /minos/{if (!value) value=$2} END{print value}')"
  [[ -n "${minos}" ]] || fail "cannot read the minimum OS version from ${binary}"
  expected="${MACOS_MIN_VERSION}"
  [[ "${target}" == "ios" ]] && expected="${IOS_MIN_VERSION}"
  echo "   deployment target: ${minos} (required: ${expected})"
  awk -v have="${minos}" -v want="${expected}" 'BEGIN {
    split(have, h, "."); split(want, w, ".");
    if (h[1] + 0 != w[1] + 0 || h[2] + 0 != w[2] + 0) exit 1;
  }' || fail "${target} framework requires ${minos} but the product supports ${expected}"
}

echo "== MailCore bridge build =="
echo "repository: ${REPO_ROOT}"
echo "targets:    ${TARGETS}"
echo "output:     ${OUTPUT_DIR}"
echo "gomobile:   ${GOMOBILE_VERSION}"

command -v go >/dev/null 2>&1 || fail "go is not on PATH"
command -v xcodebuild >/dev/null 2>&1 || fail "xcodebuild is not on PATH (install Xcode)"
command -v xcrun >/dev/null 2>&1 || fail "xcrun is not on PATH"

GOPATH_BIN="$(go env GOPATH)/bin"
if [[ -x "${GOPATH_BIN}/gomobile" ]]; then
  PATH="${GOPATH_BIN}:${PATH}"
fi
export PATH
if ! command -v gomobile >/dev/null 2>&1; then
  cat >&2 <<EOF
error: gomobile is not installed.

  go install golang.org/x/mobile/cmd/gomobile@${GOMOBILE_VERSION}
  gomobile init

The build fails here instead of emitting a stub framework.
EOF
  exit 1
fi
echo "toolchain:  $(command -v gomobile)"
echo "go:         $(go version)"
# The framework links the Go standard library in, so the toolchain decides which
# stdlib fixes ship. go.mod's toolchain line makes GOTOOLCHAIN=auto fetch it; a
# GOTOOLCHAIN=local override with an older Go would otherwise bind silently.
ACTUAL_GO="$(cd "${REPO_ROOT}" && go env GOVERSION)"
if [[ -n "${GO_VERSION}" && "${ACTUAL_GO}" != "${GO_VERSION}" ]]; then
  fail "go is ${ACTUAL_GO}, scripts/apple-toolchain.env pins ${GO_VERSION}"
fi
echo "xcode:      $(xcodebuild -version | head -1)"

note "verifying the bridge package builds for the host"
(cd "${REPO_ROOT}" && go build "${PACKAGE}")
note "running bridge tests under the pinned (server) module graph"
(cd "${REPO_ROOT}" && go test -count=1 "./mobilebridge/")

GOMOD_BACKUP="$(mktemp)"
GOSUM_BACKUP="$(mktemp)"
cp "${REPO_ROOT}/go.mod" "${GOMOD_BACKUP}"
cp "${REPO_ROOT}/go.sum" "${GOSUM_BACKUP}"
restore_pins() {
  if [[ "${ALLOW_DEP_UPGRADE:-0}" != "1" ]]; then
    cp "${GOMOD_BACKUP}" "${REPO_ROOT}/go.mod"
    cp "${GOSUM_BACKUP}" "${REPO_ROOT}/go.sum"
    note "restored pinned go.mod/go.sum (x/text ${PINNED_TEXT:-unchanged})"
  else
    note "ALLOW_DEP_UPGRADE=1: keeping the regenerated go.mod/go.sum for review"
  fi
  rm -f "${GOMOD_BACKUP}" "${GOSUM_BACKUP}"
}
trap restore_pins EXIT

PINNED_TEXT="$(sed -n 's/^\tgolang.org\/x\/text \(v[^ ]*\).*/\1/p' "${REPO_ROOT}/go.mod" | head -1)"
module_versions() {
  (cd "${REPO_ROOT}" && go list -m -f '{{.Path}} {{.Version}}' golang.org/x/text golang.org/x/net | tr '\n' ' ')
}
PINNED_VERSIONS="$(module_versions)"

note "adding golang.org/x/mobile for the bind"
# The tool directive, not a bare require: nothing in the package imports x/mobile
# (only the gomobile binary needs it), so `go mod tidy` would drop a plain
# require again and the bind would fail with "missing golang.org/x/mobile
# dependency". The directive records it as a tool dependency that tidy keeps.
(cd "${REPO_ROOT}" && go get -tool "golang.org/x/mobile/cmd/gobind@${GOMOBILE_VERSION}" >/dev/null 2>&1)
(cd "${REPO_ROOT}" && go mod tidy >/dev/null 2>&1)
if ! grep -q "golang.org/x/mobile" "${REPO_ROOT}/go.mod"; then
  fail "golang.org/x/mobile is still absent after go get -tool; cannot bind"
fi
BIND_VERSIONS="$(module_versions)"
note "module versions: pinned [${PINNED_VERSIONS}] -> bind [${BIND_VERSIONS}]"

# The framework is compiled from this graph, so this is the graph the bridge and
# the charset handling are certified under. The bind below must not start if
# either suite fails here.
note "running bridge and charset tests under the bind-time module graph"
(cd "${REPO_ROOT}" && go test -count=1 "./mobilebridge/" "./internal/mail/")

note "verifying the exported surface survives gobind"
# Runs here rather than in the normal suite because it needs the dependency that
# was just added. It fails loudly if gobind would silently drop a function.
(cd "${REPO_ROOT}" && go test -run TestExportedSurfaceSurvivesGobind -count=1 "./mobilebridge/")

note "gomobile init"
gomobile init

rm -rf "${OUTPUT_DIR}"
mkdir -p "${OUTPUT_DIR}"

IFS=',' read -r -a TARGET_LIST <<< "${TARGETS}"
declare -a SUMMARY=()
for target in "${TARGET_LIST[@]}"; do
  # Both platforms bind to the same framework name so Swift code says
  # `import MailCore` everywhere; the platform is expressed by which
  # directory the app links against, not by the module name.
  case "${target}" in
    ios)   expect="ios-arm64"; min_flag=(-iosversion "${IOS_MIN_VERSION}") ;;
    macos) expect="macos-arm64_x86_64"; min_flag=(-macosversion "${MACOS_MIN_VERSION}") ;;
    *) fail "unsupported target: ${target} (expected ios or macos)" ;;
  esac
  platform_dir="${OUTPUT_DIR}/${target}"
  framework="${platform_dir}/MailCore.xcframework"
  mkdir -p "${platform_dir}"
  note "binding ${target} (min ${min_flag[1]}) -> ${target}/MailCore.xcframework"
  # The deployment-target flags are not optional: without -macosversion gomobile
  # stamps the framework with the build SDK's version, which would make the
  # archive unlinkable on the macOS 15 the product supports.
  (cd "${REPO_ROOT}" && gomobile bind -target="${target}" "${min_flag[@]}" -trimpath -o "${framework}" "${PACKAGE}")
  [[ -d "${framework}" ]] || fail "gomobile reported success but ${framework} is missing"
  verify_deployment_target "${framework}" "${target}"

  slices=""
  for slice in "${framework}"/*/; do
    [[ -d "${slice}" ]] || continue
    slice_name="$(basename "${slice}")"
    slices="${slices}${slices:+, }${slice_name} ($(du -sh "${slice}" | awk '{print $1}'))"
  done
  [[ -n "${slices}" ]] || fail "${framework} contains no slices"
  if [[ "${slices}" != *"${expect}"* ]]; then
    echo "   WARNING: expected slice ${expect} not found for ${target}" >&2
  fi
  echo "   slices: ${slices}"
  SUMMARY+=("${target}: MailCore.xcframework -- ${slices}")
done

echo "== summary =="
for entry in "${SUMMARY[@]}"; do
  echo "   ${entry}"
done
echo "   embedded modules: ${BIND_VERSIONS} (server pins: ${PINNED_VERSIONS})"
echo "output: ${OUTPUT_DIR}"
echo
echo "A successful bind proves the archive compiles and links for the listed"
echo "slices. It does NOT prove on-device behaviour, memory ceilings under load,"
echo "cancellation during backgrounding, or App Store signing."
