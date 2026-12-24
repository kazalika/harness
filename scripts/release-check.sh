#!/bin/sh
set -eu
export LC_ALL=C
cd "$(git rev-parse --show-toplevel)"
tmp=$(mktemp -d /tmp/harness-release.XXXXXX)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM

# Report only filenames. Treat read errors as failures too.
reject() {
    if grep -aiE -q -e "$1" "$2"; then
        echo "Release check failed ($3): $2" >&2
        exit 1
    else
        status=$?
        [ "$status" -eq 1 ] || exit "$status"
    fi
}

home='/(home|Users)/[a-z0-9_-]'
secret='sk-[a-z0-9_-]{16,}|gh[pousr]_[a-z0-9_]{20,}|github_pat_[a-z0-9_]{20,}|AIza[a-z0-9_-]{32,}|(AKIA|ASIA)[A-Z0-9]{16}|-----BEGIN ([A-Z0-9]+ )*PRIVATE KEY-----'
assignment="(token|password|secret|api[_-]?key)[\"']?[[:space:]]*[:=][[:space:]]*[\"']?[a-z0-9_+/-]{20,}"
email='[a-z0-9._%+-]+@[a-z0-9.-]+[.][a-z]{2,}'
cr=$(printf '\r')
# Include ignored files too, since go:embed reads the working tree.
find templates ! -type d -print > "$tmp/templates"
while IFS= read -r file; do
    case "$file" in
        templates/embed.go|templates/embed_test.go|templates/dot.gitattributes|templates/dot.gitignore|templates/harness.yaml|templates/local.env.example|templates/personas/curator.md|templates/personas/coder.md|templates/personas/reviewer.md|templates/skills/harness-meta/SKILL.md|templates/teams/starter-pair.yaml) ;;
        *) echo "Unexpected public template: $file" >&2; exit 1 ;;
    esac
done < "$tmp/templates"

git -c core.quotePath=false ls-files --deleted > "$tmp/deleted"
git -c core.quotePath=false ls-files --cached --others --exclude-standard > "$tmp/files"
while IFS= read -r file; do
    if grep -Fxq -e "$file" "$tmp/deleted"; then continue; fi
    case "${file##*/}" in
        .env*|local.env|local.yaml|session.token|*.pem|*.key|*.p12|*.pfx|id_rsa|id_ed25519)
            echo "Forbidden release file: $file" >&2
            exit 1 ;;
    esac
    src="./$file"
    if [ ! -f "$src" ] || [ -L "$src" ]; then
        echo "Unsupported release file: $file" >&2
        exit 1
    fi
    case "$file" in
        # Compressed WOFF2 has no line endings. Keep every credential/path scan.
        web/static/vendor/katex/fonts/KaTeX_*.woff2)
            [ "$(head -c 4 "$src")" = wOF2 ] || exit 1
            reject "$secret" "$src" 'credential' ;;
        *) reject "$cr|$secret" "$src" 'CR or credential' ;;
    esac
    # Exclude synthetic data only in its fixture.
    filter=''
    case "$file" in
        internal/adapter/adapter_test.go) filter='s/BROWSER_SECRET_VAL_42//g' ;;
        internal/engine/engine_test.go) filter='s/test@example[.]com//g' ;;
        internal/config/config_test.go|internal/server/server_test.go) filter='s|/home/[a]lice||g' ;;
        docs/AGY_PROTOCOL_SPIKE.md) filter='s|/home/[u]ser/|/|g' ;;
    esac
    sed -e "$filter" -e 's|37236031+kazalika@users[.]noreply[.]github[.]com||g' "$src" > "$tmp/content"
    if ! (reject "$home|$email|$assignment" "$tmp/content" 'home, email or credential'); then
        echo "Check $file" >&2
        exit 1
    fi
done < "$tmp/files"

make test
make build
make cross
sh tests/install.sh
export HARNESS_HOME="$tmp/home"
./bin/harness init
./bin/harness validate
for binary in bin/harness dist/harness-*; do
    reject "$home" "$binary" 'home path'
done
