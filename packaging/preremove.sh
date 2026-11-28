#!/bin/sh
# Package pre-remove: stop the service and make the removal explicit.
set -eu

if [ -d /etc/systemd/system ]; then
    systemctl stop atom-virt.service 2>/dev/null || true
    systemctl disable atom-virt.service 2>/dev/null || true
fi

cat <<'EOF'
Сервис остановлен. Данные в /var/lib/atom-virt НЕ удалены:
виртуальные машины, шаблоны и резервные копии остаются на месте.
Удалить их можно вручную: rm -rf /var/lib/atom-virt
EOF
