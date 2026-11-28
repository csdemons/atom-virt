#!/bin/sh
# Package post-install: account, directories, service.
set -eu

if ! getent group atom-virt >/dev/null 2>&1; then
    addgroup --system atom-virt
fi
if ! getent passwd atom-virt >/dev/null 2>&1; then
    adduser --system --ingroup atom-virt --no-create-home \
        --home /var/lib/atom-virt --shell /usr/sbin/nologin atom-virt
fi

# The service talks to libvirtd through its socket, so the account has to be in
# the libvirt group.
if getent group libvirt >/dev/null 2>&1; then
    adduser atom-virt libvirt >/dev/null 2>&1 || true
fi

install -d -m 0750 -o atom-virt -g atom-virt /var/lib/atom-virt
install -d -m 0750 -o atom-virt -g atom-virt /var/lib/atom-virt/disks
install -d -m 0750 -o atom-virt -g atom-virt /var/lib/atom-virt/templates
install -d -m 0750 -o atom-virt -g atom-virt /var/lib/atom-virt/backups
install -d -m 0755 -o root -g root /etc/atom-virt

if [ -d /etc/systemd/system ]; then
    systemctl daemon-reload || true
fi

cat <<'EOF'
atom-virt установлен.

1. Задайте токен или создайте администратора при первом запуске:
   /etc/atom-virt/atom-virt.env  (ATOM_VIRT_TOKEN=...)
2. Запустите сервис:
   systemctl enable --now atom-virt
3. Откройте http://<host>:8080 и войдите.
   Пароль первого администратора печатается в журнал один раз:
   journalctl -u atom-virt | grep admin
EOF
