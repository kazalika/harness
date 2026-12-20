#!/bin/sh
# Offline release installation tests. Run from the repository root.
set -eu
tmp=$(mktemp -d /tmp/harness-test.XXXXXXXX)
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp" HARNESS_HOME="$tmp/home" HARNESS_INSTALL_DIR="$tmp/test bin"
export PATH="$tmp:$PATH" HARNESS_VERSION=v0.1.0 HARNESS_SKIP_INIT=1
cat > "$tmp/curl" <<'SH'
#!/bin/sh
set -eu
while [ "$1" != -o ]; do shift; done
case "$3" in
    https://github.com/kazalika/harness/releases/download/v0.1.0/*)
        cp "$HOME/${3##*/}" "$2" ;;
    *) exit 1 ;;
esac
SH
chmod +x "$tmp/curl"
case "$(uname -s)" in Linux) os=linux ;; Darwin) os=darwin ;; *) exit 1 ;; esac
case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; arm64|aarch64) arch=arm64 ;; *) exit 1 ;; esac
asset=harness-$os-$arch
checksum() {
    if command -v sha256sum >/dev/null; then sha256sum "$asset"; else shasum -a 256 "$asset"; fi
}
printf '#!/bin/sh\nexit 99\n' > "$tmp/$asset"
(cd "$tmp" && checksum > SHA256SUMS)
sh < install.sh
target="$HARNESS_INSTALL_DIR/harness"
test -x "$target"
cmp "$tmp/$asset" "$target"
cp "$target" "$tmp/original"
printf 'tampered\n' >> "$tmp/$asset"
for scenario in mismatch duplicate missing; do
    case "$scenario" in
        duplicate) (cd "$tmp" && checksum >> SHA256SUMS) ;;
        missing) : > "$tmp/SHA256SUMS" ;;
    esac
    if sh < install.sh; then exit 1; fi
    cmp "$tmp/original" "$target"
done
