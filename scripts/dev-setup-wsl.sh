#!/bin/sh
# Prepares a WSL2 (or any Debian/Ubuntu) machine for building atom-virt.
#
#   ./scripts/dev-setup-wsl.sh
#
# Installs the toolchain, the libvirt headers (cgo needs them) and nfpm. No
# libvirt daemon is required: the tests run on the fake backend and on the
# XML renderer.
set -eu

if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
else
    SUDO="sudo"
fi

if ! command -v go >/dev/null 2>&1; then
    echo "== установка пакетов"
    $SUDO apt-get update
    $SUDO apt-get install -y \
        build-essential pkg-config libvirt-dev \
        qemu-utils ca-certificates curl git make
else
    echo "== go уже установлен: $(go version)"
    $SUDO apt-get update
    $SUDO apt-get install -y build-essential pkg-config libvirt-dev make
fi

if ! command -v go >/dev/null 2>&1; then
    echo "== go не найден, ставлю"
    $SUDO apt-get install -y golang-go
fi

echo "== nfpm (сборка .deb)"
if ! command -v nfpm >/dev/null 2>&1; then
    go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest
    GOBIN=$(go env GOPATH)/bin
    echo "nfpm установлен в $GOBIN"
    case ":$PATH:" in
        *":$GOBIN:"*) ;;
        *) echo "добавьте в PATH: export PATH=\"\$PATH:$GOBIN\"" ;;
    esac
fi

echo
echo "готово. Дальше:"
echo "  make test"
echo "  make build"
echo "  make deb"
echo "  make bundle VERSION=\$(git describe --tags --always | sed 's/^v//')"
