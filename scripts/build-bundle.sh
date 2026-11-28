#!/bin/sh
# Assembles the offline bundle: a directory (and a tarball) that can be copied
# to a machine without network and installed there.
#
#   ./scripts/build-bundle.sh 1.0.0
#
# Run it after `make deb` on a machine that has the toolchain (or in CI, where
# it runs automatically on a tag).
set -eu

VERSION="${1:-0.1.0}"
NAME="atom-virt-${VERSION}"
OUT="dist/${NAME}"

rm -rf "${OUT}"
mkdir -p "${OUT}/pkg" "${OUT}/scripts" "${OUT}/src" "${OUT}/docs"

# The binary and the package.
cp bin/atom-virt "${OUT}/atom-virt"
cp dist/atom-virt_*_amd64.deb "${OUT}/pkg/" 2>/dev/null || cp dist/*.deb "${OUT}/pkg/"
cp deploy/atom-virt.service "${OUT}/"

# Full sources with vendored dependencies: the bundle stays useful for further
# development, not only for installation.
tar -cf - \
    --exclude=bin --exclude=dist --exclude=data --exclude=.git \
    . | tar -xf - -C "${OUT}/src"

cp README.md LICENSE "${OUT}/"
cp -r docs/* "${OUT}/docs/"
cp scripts/install-offline.sh "${OUT}/scripts/"
# The bundle travels to Linux machines; make sure the script arrives runnable
# even if the repository was checked out on a filesystem without exec bits.
chmod +x "${OUT}/scripts/install-offline.sh"

# Checksums so the bundle can be verified after a transfer through a USB stick.
( cd "${OUT}" && find . -type f ! -name SHA256SUMS -print0 | xargs -0 sha256sum > SHA256SUMS )

tar -czf "dist/${NAME}.tar.gz" -C dist "${NAME}"
echo "готово: dist/${NAME}.tar.gz"
