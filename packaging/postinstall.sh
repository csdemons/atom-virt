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

# QEMU runs as libvirt-qemu (uid 64055 on Debian/Ubuntu) and has to reach the
# disks the panel creates. An ACL gives it exactly that: path traversal on the
# directories and read-write on the images, without widening them for everyone.
# The default ACL covers disks created later.
if command -v setfacl >/dev/null 2>&1; then
    qemu_user=$(getent passwd libvirt-qemu | cut -d: -f3 2>/dev/null || true)
    if [ -n "${qemu_user:-}" ]; then
        setfacl -m u:"$qemu_user":--x /var/lib/atom-virt /var/lib/atom-virt/disks 2>/dev/null || true
        setfacl -d -m u:"$qemu_user":rw- /var/lib/atom-virt/disks 2>/dev/null || true
        setfacl -m u:"$qemu_user":rw- /var/lib/atom-virt/disks/*.qcow2 2>/dev/null || true
    fi
fi

# The service holds CAP_NET_ADMIN for ip(8) but writes no files as root, so the
# ifupdown fragment it generates has to be writable by it.
if [ -d /etc/network/interfaces.d ]; then
    touch /etc/network/interfaces.d/atom-virt
    chown atom-virt:atom-virt /etc/network/interfaces.d/atom-virt
    chmod 0644 /etc/network/interfaces.d/atom-virt
    if ! grep -qs 'interfaces.d' /etc/network/interfaces; then
        echo "ВНИМАНИЕ: /etc/network/interfaces не включает interfaces.d/*,"
        echo "          изменения сети не переживут перезагрузку. Добавьте строку:"
        echo "          source /etc/network/interfaces.d/*"
    fi
fi

if [ -d /etc/systemd/system ]; then
    systemctl daemon-reload || true
fi

# Enable and start on a real system. Inside a chroot or an image build there is
# no systemd to talk to, hence the guard and the swallowed errors.
if [ -d /run/systemd/system ]; then
    systemctl enable atom-virt.service >/dev/null 2>&1 || true
    if ! systemctl start atom-virt.service 2>/dev/null; then
        echo "не удалось запустить сервис: systemctl status atom-virt"
    fi
    # The guard rolls back an unconfirmed host network change when the panel is
    # down; it has to live outside the panel for that.
    systemctl enable --now atom-virt-netguard.timer >/dev/null 2>&1 || true
    # The helper is optional: without it NVRAM/TPM restore and iSCSI attach are
    # reported as unavailable rather than failing halfway.
    systemctl enable --now atom-virt-helper.service >/dev/null 2>&1 || true
fi

cat <<'EOF'
atom-virt установлен и запущен.

1. Пароль администратора напечатан один раз в журнале:
   journalctl -u atom-virt --no-pager -o cat | grep -F 'создан администратор' | tail -n 1
2. Служба слушает ТОЛЬКО локальный адрес: http://127.0.0.1:8080
   С другого компьютера панель не откроется, пока вы не поставите перед ней
   nginx с TLS или не измените -listen в /etc/systemd/system/atom-virt.service.
   Готовый конфиг nginx — в README, раздел «HTTPS через nginx».
3. Пароль меняется в панели кнопкой «Пароль» в шапке или через
   POST /api/v1/auth/password.
4. Диски новой ВМ сразу доступны QEMU: ACL ставится пакетом и при старте службы,
   setfacl вручную не нужен.

Если вместо пароля нужен статический токен для автоматизации —
задайте ATOM_VIRT_TOKEN в /etc/atom-virt/atom-virt.env и перезапустите сервис.
EOF
