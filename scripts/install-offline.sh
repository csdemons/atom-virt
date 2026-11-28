#!/bin/sh
# Offline installation of atom-virt from a bundle directory.
#
#   sudo ./scripts/install-offline.sh [--token TOKEN]
#
# The bundle is expected to contain pkg/*.deb next to this script, which is how
# scripts/build-bundle.sh lays it out.
set -eu

TOKEN=""
while [ $# -gt 0 ]; do
    case "$1" in
        --token) TOKEN="${2:-}"; shift 2 ;;
        *) echo "неизвестный аргумент: $1" >&2; exit 2 ;;
    esac
done

if [ "$(id -u)" -ne 0 ]; then
    echo "запускать нужно от root (sudo)" >&2
    exit 1
fi

HERE=$(cd "$(dirname "$0")" && pwd)
DEB=$(ls "$HERE"/pkg/*.deb 2>/dev/null | head -n1 || true)
if [ -z "$DEB" ]; then
    echo "в $HERE/pkg нет .deb — бандл собран не полностью" >&2
    exit 1
fi

# Hard requirements: the service cannot start without them.
MISSING=""
for pkg in libvirt-daemon-system qemu-system-x86 qemu-utils; do
    if ! dpkg -s "$pkg" >/dev/null 2>&1; then
        MISSING="$MISSING $pkg"
    fi
done
if [ -n "$MISSING" ]; then
    cat <<EOF
Не установлены пакеты:$MISSING

На офлайн-машине их нужно принести с собой. Варианты:
  * локальный apt-репозиторий (aptly / apt-mirror) на том же носителе;
  * apt-offline: собрать запрос на машине без сети, скачать на подключённой;
  * скачать .deb заранее: apt-get download <пакет> (с зависимостями).

Без них atom-virt установится, но не запустится: ему нужен libvirtd и qemu.
EOF
    exit 1
fi

# Optional: the service runs without these, the features do not.
OPTIONAL=""
for pkg in ovmf swtpm open-iscsi ldap-utils; do
    if ! dpkg -s "$pkg" >/dev/null 2>&1; then
        OPTIONAL="$OPTIONAL $pkg"
    fi
done
if [ -n "$OPTIONAL" ]; then
    cat <<EOF
Замечание: нет пакетов$OPTIONAL

Сервис запустится, но недоступны: UEFI и Secure Boot (ovmf), TPM 2.0 (swtpm),
iSCSI-хранилища (open-iscsi), вход через ALD/LDAP (ldap-utils).
EOF
fi

echo "== установка пакета"
DEBIAN_FRONTEND=noninteractive dpkg -i "$DEB"

if [ -n "$TOKEN" ]; then
    echo "== запись токена в /etc/atom-virt/atom-virt.env"
    printf 'ATOM_VIRT_TOKEN=%s\n' "$TOKEN" > /etc/atom-virt/atom-virt.env
    chmod 0600 /etc/atom-virt/atom-virt.env
fi

echo "== включение сервиса"
systemctl daemon-reload
systemctl enable --now atom-virt

echo "== состояние"
sleep 2
systemctl --no-pager --lines=5 status atom-virt || true

cat <<'EOF'

Готово. Если токен не задавался, пароль администратора напечатан один раз:
  journalctl -u atom-virt | grep admin

Проверка: curl -s http://127.0.0.1:8080/api/v1/health
EOF
