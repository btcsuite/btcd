#!/bin/bash

# Copyright (c) 2016 Company 0, LLC.
# Copyright (c) 2016-2020 The btcsuite developers
# Use of this source code is governed by an ISC
# license that can be found in the LICENSE file.

# Simple bash script to build basic btcd tools for all the platforms we support
# with the golang cross-compiler.

set -eo pipefail

# Release binaries must be built with the Go version CI uses (see the Go
# version policy in README.md), otherwise they can't be reproduced.
GO_VERSION=$(sed -n 's/^ *GO_VERSION: *//p' \
    "$(git rev-parse --show-toplevel)/.github/workflows/main.yml")
if [[ "$(go env GOVERSION)" != "go$GO_VERSION" ]]; then
    echo "release.sh: found $(go env GOVERSION), but releases are built" \
        "with go$GO_VERSION." >&2
    echo "Run it as: GOTOOLCHAIN=go$GO_VERSION $0 $*" >&2
    exit 1
fi

# Keep generated files outside the checkout while Go records the Git state.
PACKAGE=btcd
TAG=${1:-$(date +%Y%m%d)-01}
MAINDIR=$PACKAGE-$TAG
if [[ -e "$MAINDIR/manifest-$TAG.txt.sig" ]]; then
    echo "Move the signed release in $MAINDIR before rebuilding." >&2
    exit 1
fi

STAGE=$(mktemp -d "${TMPDIR:-/tmp}/btcd-release.XXXXXXXX")
trap 'rm -r "$STAGE"' EXIT
mkdir "$STAGE/out"

# Use the commit time and a fixed order for generated archive members.
export TZ=UTC LC_ALL=C COPYFILE_DISABLE=1
umask 022
STAMP=$(git show -s --format=%cd --date=format-local:%Y%m%d%H%M.%S HEAD)
if tar --version | grep -q bsdtar; then
    OWNER=(--uid 0 --gid 0 --uname root --gname root)
else
    OWNER=(--owner=0 --group=0 --numeric-owner)
fi

package_directory() (
    cd "$STAGE"
    find "$1" -exec touch -t "$STAMP" {} +
    if [[ $2 == zip ]]; then
        find "$1" | sort | zip -q -X "out/$1.zip" -@
    else
        find "$1" | sort | tar "${OWNER[@]}" --no-recursion -cf - -T - |
            gzip -n > "out/$1.tar.gz"
    fi
)

go mod vendor -o "$STAGE/vendor"
package_directory vendor tar
git archive --format=tar HEAD | gzip -n > "$STAGE/out/$PACKAGE-source-$TAG.tar.gz"

# If BTCDBUILDSYS is set the default list is ignored. Useful to release
# for a subset of systems/architectures.
SYS=${BTCDBUILDSYS:-"
        darwin-amd64
        darwin-arm64
        dragonfly-amd64
        freebsd-386
        freebsd-amd64
        freebsd-arm
        illumos-amd64
        linux-386
        linux-amd64
        linux-armv6
        linux-armv7
        linux-arm64
        linux-ppc64
        linux-ppc64le
        linux-mips
        linux-mipsle
        linux-mips64
        linux-mips64le
        linux-s390x
        netbsd-386
        netbsd-amd64
        netbsd-arm
        netbsd-arm64
        openbsd-386
        openbsd-amd64
        openbsd-arm
        openbsd-arm64
        solaris-amd64
        windows-386
        windows-amd64
"}

for i in $SYS; do
    OS=${i%-*}
    ARCH=${i#*-}
    ARM=

    if [[ $ARCH == armv6 || $ARCH == armv7 ]]; then
        ARM=${ARCH#armv}
        ARCH=arm
    fi

    echo "Building: $OS $ARCH $ARM"
    target=$PACKAGE-$i-$TAG
    env CGO_ENABLED=0 GOOS="$OS" GOARCH="$ARCH" GOARM="$ARM" \
        go build -mod=readonly -v -trimpath -ldflags="-s -w -buildid=" \
        -o "$STAGE/$target/" . ./cmd/btcctl

    if [[ $OS == windows ]]; then
        package_directory "$target" zip
    else
        package_directory "$target" tar
    fi
    rm -r "${STAGE:?}/${target:?}"
done

(cd "$STAGE/out" && shasum -a 256 -- * > "manifest-$TAG.txt")

# A narrower rebuild must not leave old archives beside the new manifest.
for archive in "$MAINDIR"/*.tar.gz "$MAINDIR"/*.zip; do
    if [[ -e "$archive" && ! -e "$STAGE/out/${archive##*/}" ]]; then
        echo "Move $archive before rebuilding a different set of targets." >&2
        exit 1
    fi
done
mkdir -p "$MAINDIR"
mv "$STAGE/out/"* "$MAINDIR/"
