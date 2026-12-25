#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname -- "${BASH_SOURCE[0]}")/.."
# Decode the frames the codec writes with released versions of the public lz4 and zstd tools, which differ in
# what they accept: lz4 1.9.4 refuses frames that earlier and later versions read. Each tool is built from its
# pinned source in a temporary directory, and the tests that call the installed tools run with it.
versions="
lz4 1.9.4 0b0e3aa07c8c063ddf40b082bdf7e37a1562bda40a0ff5272957f3e987e0e54b
lz4 1.10.0 537512904744b35e232912055ccf8ec66d768639ff3abe5788d90d792ec5f48b
zstd 1.3.4 92e41b6e8dd26bbd46248e8aa1d86f1551bc221a796277ae9362954f26d605a9
zstd 1.3.8 90d902a1282cc4e197a8023b6d6e8d331c1fd1dfe60f7f8e4ee9da40da886dc3
zstd 1.4.0 63be339137d2b683c6d19a9e34f4fb684790e864fee13c7dd40e197a64c705c1
zstd 1.4.4 a364f5162c7d1a455cc915e8e3cf5f4bd8b75d09bc0f53965b0c9ca1383c52c8
zstd 1.4.9 acf714d98e3db7b876e5b540cbf6dee298f60eb3c0723104f6d3f065cd60d6a8
zstd 1.5.0 0d9ade222c64e912d6957b11c923e214e2e010a18f39bec102f572e693ba2867
zstd 1.5.2 f7de13462f7a82c29ab865820149e778cbfe01087b3a55b5332707abf9db4a6e
zstd 1.5.6 30f35f71c1203369dc979ecde0400ffea93c27391bfd2ac5a9715d2173d92ff7
"
temporary="$(mktemp -d "${TMPDIR:-/tmp}/yatm-decoders.XXXXXX")"
trap 'rm -rf -- "$temporary"' EXIT
log="$temporary/log"

while read -r tool version sum; do
  [[ -n "$tool" ]] || continue
  # A Tape's uncompressed files are stored in zstd frames, too.
  case "$tool" in
    lz4) project=lz4/lz4 formats=lz4 ;;
    zstd) project=facebook/zstd formats='(off|zstd)' ;;
  esac
  archive="$temporary/$tool.tar.gz"
  curl --fail --location --silent --show-error --retry 5 --retry-all-errors --retry-delay 5 --output "$archive" \
    "https://github.com/$project/archive/refs/tags/v$version.tar.gz"
  printf '%s  %s\n' "$sum" "$archive" | shasum -a 256 --check > /dev/null
  tar -xzf "$archive" -C "$temporary"
  programs="$temporary/$tool-$version/programs"
  make -s -j4 -C "$programs" "$tool" > "$log" 2>&1 || { cat "$log" >&2; exit 1; }

  passed=true
  PATH="$programs:$PATH" go test -count=1 -v -run "^(TestCLIRecovery|TestPublicTools)\$/^$formats\$" \
    ./internal/compression ./internal/transfer/framedtar > "$log" 2>&1 || passed=false
  # A test that does not find its tools skips, and has checked nothing.
  for test in TestCLIRecovery/ TestPublicTools/.*/; do
    grep -Eq -- "--- PASS: $test" "$log" || passed=false
  done
  if ! $passed; then
    cat "$log" >&2
    echo "$tool $version does not decode the frames" >&2
    exit 1
  fi
  echo "$tool $version decodes the frames"
done <<< "$versions"
