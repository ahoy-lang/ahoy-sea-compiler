#!/usr/bin/env bash
# Build the sea C compiler, selecting the newest GOAMD64 microarchitecture
# the host actually supports. GOAMD64=v1 is the portable 2003 x86-64 baseline;
# v3 enables AVX2 instructions for bulk copy/zero and stdlib assembly, which
# measurably speeds up bell's 12MB unity compile (~3-5% wall here).
set -euo pipefail
cd "$(dirname "$0")"

level=v1
if [ "$(go env GOARCH)" = amd64 ] && [ -z "${GOAMD64:-}" ]; then
    flags=$(grep -m1 '^flags' /proc/cpuinfo 2>/dev/null || true)
    case " $flags " in
        *avx512f*avx512bw*avx512dq*avx512vl*) level=v4 ;;
        *avx2*) level=v3 ;;
    esac
fi

echo "building ccompiler with GOAMD64=${GOAMD64:-$level}"
GOAMD64="${GOAMD64:-$level}" go build -o ccompiler ./cmd/ccompiler

# Optionally install Bell's shared precompiled header next to the compiler.
# This stores only preprocessed preamble/macro state; every program body and
# executable is still compiled cold. Set SEA_SKIP_BELL_PCH=1 to opt out.
if [ "${SEA_SKIP_BELL_PCH:-0}" != 1 ] && { [ -f ../bell/output/bell_unity.c ] || [ -x ../ahoy/ahoy-bin ]; }; then
    sea="$PWD/ccompiler"
    raylib_dir="$PWD/../ahoy/repos/raylib/src"
    raylib="$raylib_dir/libraylib.a"
    ahoy="$PWD/../ahoy/ahoy-bin"
    rm -rf header-cache
    prefill() {
        local define="$1"
        local def_args=()
        if [ "$define" = DEMO_SHOT ]; then
            def_args=(-D DEMO_SHOT)
        fi
        (
            cd ../bell
            SEA_HEADER_CACHE_BUILD=1 SEA_HEADER_CACHE_PREFILL=1 \
                "$sea" output/bell_unity.c -single-pass "${def_args[@]}" \
                -I repos -I "$raylib_dir" -I repos/box2d/include -I repos/box3d/include \
                -I repos/SDL3/include \
                "$raylib" >/dev/null
        )
    }
    if [ -x "$ahoy" ] && [ -f ../bell/editor/main.ahoy ]; then
        (
            cd ../bell
            BELLS_BACKEND=gl "$ahoy" -f editor/main.ahoy -o bell -quiet \
                -emit-c -emit-c-out output/bell_unity.c \
                -emit-manifest output/bell_sea_manifest.json >/dev/null
        )
        prefill editor
        (
            cd ../bell
            BELLS_BACKEND=gl "$ahoy" -f editor/main.ahoy -o bell -D DEMO_SHOT -quiet \
                -emit-c -emit-c-out output/bell_unity.c \
                -emit-manifest output/bell_sea_manifest.json >/dev/null
        )
        prefill DEMO_SHOT
    else
        prefill editor
        prefill DEMO_SHOT
    fi
    echo "prefilled Bell header cache (DEMO_SHOT and editor)"
elif [ "${SEA_SKIP_BELL_PCH:-0}" != 1 ]; then
    echo "Bell unity source not present; skipped header-cache prefill"
fi
