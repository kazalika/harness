#!/bin/sh
set -eu

fail() {
    printf 'harness: %s\n' "$*" >&2
    exit 1
}

build_source() {
    command -v go >/dev/null || fail "Go 1.22+ is required to build Harness"
    src=
    case "$0" in
        */install.sh)
            src=$(CDPATH='' cd -P "$(dirname "$0")" && pwd)
            ;;
    esac
    if [ -z "$src" ] || [ "$version" != latest ] || [ ! -f "$src/go.mod" ] || [ ! -d "$src/cmd/harness" ]; then
        src="$tmp/src"
        ref=$version
        if [ "$ref" = latest ]; then ref=main; fi
        git clone --depth 1 --branch "$ref" https://github.com/kazalika/harness.git "$src"
    fi
    (cd "$src" && GOWORK=off CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$tmp/harness" ./cmd/harness)
}

download() {
    curl -q -fsSL --proto '=https' -o "$2" "$1"
}

verify() {
    expected=$(awk -v file="$asset" '
        $2 == file { count++; hash=$1; if (NF != 2) bad=1 }
        END {
            if (bad || count != 1 || length(hash) != 64 || hash ~ /[^0-9a-f]/) exit 1
            print hash
        }' "$tmp/SHA256SUMS") || fail "Invalid SHA256SUMS for $asset"
    if command -v sha256sum >/dev/null; then
        actual=$(sha256sum < "$tmp/harness")
    else
        actual=$(shasum -a 256 < "$tmp/harness")
    fi
    [ "${actual%% *}" = "$expected" ] || fail "SHA-256 mismatch for $asset"
}

cleanup() {
    if [ -n "$stage" ]; then rm -f "$stage"; fi
    rm -rf "$tmp"
}

main() {
    case "$#:${1-}" in
        0:) source_only=0 ;;
        1:--from-source) source_only=1 ;;
        *) fail "Usage: install.sh [--from-source]" ;;
    esac
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail "Unsupported OS" ;;
    esac
    case "$(uname -m)" in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) fail "Unsupported architecture" ;;
    esac
    dir=${HARNESS_INSTALL_DIR:-"$HOME/.local/bin"}
    case "$dir" in /*) ;; *) dir="$PWD/$dir" ;; esac
    version=${HARNESS_VERSION:-latest}
    base=https://github.com/kazalika/harness/releases
    case "$version" in
        latest) base="$base/latest/download" ;;
        *[!a-zA-Z0-9._+-]*) fail "Invalid HARNESS_VERSION" ;;
        v[0-9]*) base="$base/download/$version" ;;
        *) fail "Expected latest or a v-prefixed tag" ;;
    esac

    stage=
    tmp=$(mktemp -d /tmp/harness.XXXXXXXX)
    trap cleanup EXIT
    trap 'exit 1' HUP INT TERM
    asset=harness-$os-$arch
    if [ "$source_only" = 1 ]; then
        build_source
    elif download "$base/$asset" "$tmp/harness"; then
        download "$base/SHA256SUMS" "$tmp/SHA256SUMS" || fail "Cannot download SHA256SUMS"
        verify
    else
        printf '%s\n' 'Release unavailable, building from source' >&2
        rm -f "$tmp/harness"
        build_source
    fi

    mkdir -p "$dir"
    [ ! -d "$dir/harness" ] || fail "$dir/harness is a directory"
    stage=$(mktemp "$dir/.harness.XXXXXXXX")
    cat "$tmp/harness" > "$stage"
    chmod 0755 "$stage"
    if [ "$os" = darwin ]; then
        xattr -d com.apple.quarantine "$stage" 2>/dev/null || true
    fi
    mv -f "$stage" "$dir/harness"
    stage=
    printf 'Installed %s/harness\n' "$dir"
    if [ "${HARNESS_SKIP_INIT:-0}" != 1 ]; then "$dir/harness" init; fi
    case ":${PATH-}:" in
        *:"$dir":*) ;;
        *) printf 'Add this directory to PATH: %s\n' "$dir" ;;
    esac
    printf 'Next steps:\n  harness doctor\n  harness ui\n'
}

main "$@"
