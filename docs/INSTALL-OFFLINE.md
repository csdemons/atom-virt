# Установка и офлайн-поставка

Документ отвечает на три вопроса: как поставить atom-virt из GitHub, как собрать
самодостаточный оффлайн-бандл и как привезти его на машину без сети (включая вариант с ISO).

## Коротко

| Что нужно | Откуда брать |
|---|---|
| Пакет `.deb` | GitHub Releases, собирается автоматически по тегу |
| Исходники с зависимостями | `vendor/` в репозитории — сборка без сети |
| Оффлайн-бандл | `make bundle` → `dist/atom-virt-<версия>.tar.gz` |
| ISO | собирается из бандла + локального apt-репозитория, см. ниже |

## 1. Из GitHub

```sh
git clone https://github.com/csdemons/atom-virt.git
cd atom-virt

sudo apt install build-essential pkg-config libvirt-dev qemu-utils \
     qemu-system-x86 libvirt-daemon-system ovmf swtpm open-iscsi ldap-utils

make test
make build          # bin/atom-virt
make deb            # dist/atom-virt_<версия>_amd64.deb
```

`make deb` требует [nfpm](https://nfpm.goreleaser.com):

```sh
go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest
export PATH="$PATH:$(go env GOPATH)/bin"
```

По тегу `v1.0.0` GitHub Actions (`.github/workflows/release.yml`) сам соберёт `.deb` и бандл и
приложит их к релизу — вручную ничего собирать не нужно.

## 1a. Сборка в WSL2 (рекомендуется, если вы на Windows)

`.deb` собирается только на Linux: backend на libvirt требует cgo и заголовков. WSL2 решает
это полностью — там обычный Debian/Ubuntu с `dpkg-deb`.

```powershell
wsl --install -d Ubuntu-24.04    # если ещё не стоит
wsl
```

```sh
# ВАЖНО: работайте в ext4 (~), а не в /mnt/c
git clone https://github.com/csdemons/atom-virt.git ~/atom-virt
cd ~/atom-virt
sh ./scripts/dev-setup-wsl.sh       # apt: libvirt-dev, pkg-config, make; go install nfpm

make test
make build
make deb VERSION=1.0.0
make bundle VERSION=1.0.0
```

Готовые файлы лежат в `dist/`. Чтобы забрать их в Windows:

```sh
cp dist/*.deb dist/*.tar.gz /mnt/c/Users/<вы>/Downloads/
```

Три грабли, о которых стоит знать заранее:

1. **Не собирайте в `/mnt/c` (OneDrive).** Это медленно (в разы), а права и символические
   ссылки ведут себя иначе. Клонируйте в домашний каталог WSL; Windows-копию можно держать
   отдельно.
2. **CRLF.** Если репозиторий коммитили из Windows с `core.autocrlf=true`, скрипты приедут с
   `\r` и упадут с `bad interpreter: /bin/sh^M`. В репозитории уже есть `.gitattributes` с
   `eol=lf` для `*.sh`, `*.service` и Makefile — он это предотвращает. Разовая проверка:
   `file scripts/*.sh | grep CRLF`.
3. **`nfpm` не в PATH.** После `go install` бинарник лежит в `$(go env GOPATH)/bin`; добавьте
   `export PATH="$PATH:$(go env GOPATH)/bin"` в `~/.bashrc`.

Демон libvirt для сборки и тестов не нужен: тесты идут на fake-бэкенде и на рендерере XML.

## 2. Офлайн-сборка из исходников

Все Go-зависимости лежат в `vendor/` (сейчас это только `libvirt.org/go/libvirt`, ~2 МБ),
поэтому сборка не требует сети:

```sh
GOFLAGS=-mod=vendor make build
```

Системные пакеты (`libvirt-dev` и компилятор) всё равно нужны — они не Go-зависимости. Их
придётся положить в локальный репозиторий, см. раздел 4.

## 3. Оффлайн-бандл

На машине с сетью и тулчейном:

```sh
make bundle VERSION=1.0.0
# dist/atom-virt-1.0.0.tar.gz
```

Внутри:

```
atom-virt-1.0.0/
  atom-virt                     готовый бинарник (linux/amd64)
  pkg/atom-virt_1.0.0_amd64.deb
  atom-virt.service
  src/                         исходники вместе с vendor/
  docs/                        README, roadmap, тест-план, макеты
  scripts/install-offline.sh
  SHA256SUMS
```

На целевой машине (Astra Linux 1.8):

```sh
tar xzf atom-virt-1.0.0.tar.gz
cd atom-virt-1.0.0
sha256sum -c SHA256SUMS
sudo sh ./scripts/install-offline.sh            # или --token <токен>
```

Скрипт сначала проверяет системные пакеты и, если чего-то нет, перечисляет их и
останавливается — вместо полуустановленного пакета.

## 4. Системные зависимости без сети

Бинарник зависит не только от Go-модулей. Обязательный минимум — `libvirtd`, `qemu-system-x86`
и `qemu-utils`: без них сервис не запустится. Остальное — необязательные возможности:
`ovmf` (UEFI и Secure Boot), `swtpm` (TPM 2.0), `open-iscsi` (iSCSI-хранилища),
`ldap-utils` (вход через ALD/LDAP). В пакете они объявлены как `Recommends`, поэтому
`apt install` поставит их сам, а `dpkg -i` на офлайн-хосте не откажется ставиться из-за
возможности, которой вы не пользуетесь.

Три рабочих способа привезти пакеты:

1. **`apt-offline`** — на офлайн-машине создаётся запрос, на подключённой скачиваются ровно
   нужные `.deb`, потом ставятся локально. Самый точный по составу.
2. **`apt-get download`** — на машине с той же версией Astra:
   `apt-get download $(apt-cache depends --recurse --no-recommends --no-suggests \
     --no-conflicts --no-breaks --no-replaces --no-enhances atom-virt | grep '^\w' | sort -u)`
3. **Локальное зеркало** (`apt-mirror`, `aptly`) — если ставить придётся не один раз.
   Тяжелее, но дальше всё работает обычным `apt install`.

## 5. ISO

ISO сам по себе не нужен: это просто носитель. Если удобнее одним образом, соберите его из
бандла и локального репозитория:

```sh
# 1. каталог с содержимым
mkdir -p iso/atom-virt iso/repo
cp -r dist/atom-virt-1.0.0/* iso/atom-virt/
cp /var/repo/*.deb iso/repo/                       # системные пакеты из раздела 4
(cd iso/repo && apt-ftparchive packages . > Packages && gzip -k Packages)

# 2. образ
xorriso -as mkisofs -o dist/atom-virt-1.0.0.iso -V ATOM_VIRT iso/
```

На целевой машине:

```sh
mount -o loop atom-virt-1.0.0.iso /mnt
echo "deb [trusted=yes] file:///mnt/repo ./" > /etc/apt/sources.list.d/atom-virt-iso.list
apt update && apt install ./mnt/atom-virt/pkg/*.deb
umount /mnt
```

`[trusted=yes]` здесь потому, что локальный репозиторий не подписан. Для постоянной работы
лучше подписать его (`aptly publish` умеет) и положить ключ.

## 6. Как положить всё на GitHub

```sh
cd atom-virt
git init
git add .
git commit -m "atom-virt: control plane for KVM"

# создайте пустой репозиторий на github.com, затем:
git remote add origin git@github.com:OWNER/atom-virt.git
git branch -M main
git push -u origin main

# релиз: тег запускает сборку пакета и бандла
git tag v1.0.0
git push origin v1.0.0
```

Что попадает в репозиторий: исходники, `vendor/` (обязательно — ради офлайн-сборки),
`.github/workflows/`, `packaging/`, `scripts/`, `docs/`. Что не попадает: `bin/`, `dist/`,
`data/` — они в `.gitignore`.

Если репозиторий приватный, Release всё равно работает; для скачивания бандла понадобится
токен или `gh release download`.

## 7. Публикация панели: TLS и обратный прокси

Юнит слушает `127.0.0.1:8080`: пароль по открытому HTTP в сеть — плохая идея, поэтому
наружу панель выставляется осознанно. Два способа.

**A. nginx с сертификатом** (рекомендуется):

```nginx
server {
    listen 443 ssl http2;
    server_name virt.example.ru;

    ssl_certificate     /etc/ssl/certs/virt.example.ru.crt;
    ssl_certificate_key /etc/ssl/private/virt.example.ru.key;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        # Консоль и метрики живут на websocket и SSE.
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_read_timeout 3600s;
        proxy_buffering off;
    }
}
```

**B. TLS в самой панели:**

```ini
ExecStart=/usr/local/bin/atom-virt \
    -listen 0.0.0.0:8443 \
    -tls-cert /etc/atom-virt/tls.crt \
    -tls-key  /etc/atom-virt/tls.key \
    -data /var/lib/atom-virt -backend libvirt -libvirt-uri qemu:///system
```

Сертификат для стенда без домена:

```sh
openssl req -x509 -newkey rsa:2048 -days 825 -nodes \
  -keyout /etc/atom-virt/tls.key -out /etc/atom-virt/tls.crt \
  -subj "/CN=atom-virt.local" -addext "subjectAltName=IP:10.0.0.10"
chmod 600 /etc/atom-virt/tls.key && chown atom-virt:atom-virt /etc/atom-virt/tls.*
```

Проверка, что наружу не смотрит лишнее: `ss -lntp | grep atom-virt` — на хосте должен быть
только `127.0.0.1:8080` (или `:8443` при варианте B).

## 8. Обновление до нового релиза

Панель сама проверяет GitHub Releases и показывает в шапке значок «обновление X», когда
появился более новый тег. Установка — отдельное действие, потому что требует root и
перезапускает сервис:

```sh
sudo atom-virt -update-check   # только проверить, ничего не менять
sudo atom-virt -update         # скачать .deb, проверить sha256, установить, перезапустить
```

Что делает `-update`:

1. запрашивает последний опубликованный релиз репозитория `-update-repo`;
2. сравнивает версии по числам (`1.10.0` новее `1.9.0`);
3. скачивает `atom-virt_<версия>_amd64.deb` в `/var/cache/atom-virt`;
4. сверяет sha256 с тем, что сообщает GitHub, и **удаляет файл при расхождении**;
5. сохраняет текущий бинарник в `/var/cache/atom-virt/atom-virt.previous`;
6. ставит пакет (`dpkg -i`) и ждёт до `-update-health-timeout` (по умолчанию минута),
   пока `/api/v1/health` не ответит 200;
7. если новая версия не поднялась — возвращает предыдущий бинарник, перезапускает службу
   и завершается с ошибкой. То есть неудачное обновление не оставляет хост без панели.

Из панели обновление **не устанавливается**: `POST /api/v1/update` отвечает 409 и просит
выполнить `atom-virt -update` на хосте. Процесс, который заменяют, не может проверить сам
себя и откатить себя — поэтому проверенный путь только один.

Автоматическое обновление по таймеру — по желанию; пакет не включает его намеренно:

```ini
# /etc/systemd/system/atom-virt-update.service
[Unit]
Description=atom-virt update
[Service]
Type=oneshot
ExecStart=/usr/local/bin/atom-virt -update
```

```ini
# /etc/systemd/system/atom-virt-update.timer
[Unit]
Description=nightly atom-virt update check
[Timer]
OnCalendar=daily
Persistent=true
[Install]
WantedBy=timers.target
```

`systemctl enable --now atom-virt-update.timer`.

Откат: старые `.deb` лежат в релизах GitHub, поэтому `apt install ./atom-virt_<старая>.deb`
возвращает предыдущую версию. Данные в `/var/lib/atom-virt` обновление не трогает:
схема `state.json` мигрирует автоматически и только вперёд.

## 10. Проверка на WSL2 (без отдельного сервера)

WSL2 — обычный Linux с systemd, поэтому на нём можно проверить **настоящий** бэкенд libvirt,
а не только fake. Два условия: systemd и ускорение.

### Подготовка

```powershell
# C:\Users\<вы>\.wslconfig
[wsl2]
nestedVirtualization=true
```

```sh
# /etc/wsl.conf
[boot]
systemd=true
```

```powershell
wsl --shutdown
wsl
```

```sh
sudo apt update
sudo apt install -y build-essential pkg-config libvirt-dev libvirt-daemon-system \
     qemu-system-x86 qemu-utils ovmf swtpm ldap-utils
sudo systemctl enable --now libvirtd
sudo usermod -aG libvirt,kvm "$USER"    # затем заново войти в WSL
virt-host-validate qemu
ls -l /dev/kvm
```

**Если `/dev/kvm` есть** — ещё не значит, что KVM работает. Проверьте
`grep -o 'vmx\|svm' /proc/cpuinfo | head -1`: без флага виртуализации CPU ядро не сможет
запускать гостей, даже когда узел устройства существует. Именно так выглядит WSL2 без
проброшенной вложенной виртуализации, и `virt-host-validate` пишет про это
«Only emulated CPUs are available». Панель это распознаёт и пишет в журнал:

```
KVM недоступен (нет vmx/svm или /dev/kvm не отвечает): домены будут эмулироваться, это медленно
```

Type of domain follows: `kvm` when usable, `qemu` otherwise.

Если `/dev/kvm` нет вовсе или KVM не отвечает — QEMU умеет только эмуляцию:

```sh
atom-virt -backend libvirt -accel tcg ...
```

`-accel auto` (по умолчанию) проверяет и устройство, и `ioctl(KVM_GET_API_VERSION)`, и
наличие `vmx`/`svm`; принудительно — `-accel kvm` или `-accel tcg`.

### Что реально проверяется в WSL

- сборка и установка `.deb`, юнит, первый запуск, пароль администратора;
- **настоящий libvirt**: создание домена, старт, стоп, ACPI-shutdown, консоль через VNC
  в браузере, снапшоты, клон, импорт образа, горячее изменение CPU/памяти (если гость
  поддерживает), бэкап и восстановление;
- проверка копии: `qemu-img check`, загрузка без сети, ответ гостевого агента —
  `apt install qemu-guest-agent` внутри гостя;
- режим обслуживания, права, журнал задач, фоновые операции, обновление по релизам;
- UEFI/TPM (если поставить `ovmf`/`swtpm`) и помощник NVRAM — но без BitLocker-проверки.

Возьмите маленький образ, иначе TCG будет думать минутами:

```sh
wget https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/x86_64/alpine-virt-3.20.3-x86_64.iso
# или cloud-образ Ubuntu/Debian и qemu-img convert в qcow2
```

### Чего в WSL не проверить

- **PCI/GPU passthrough** — в WSL нет IOMMU-групп, `/sys/bus/pci/devices` не даст устройств;
- **SAN и MPIO** — модули iSCSI/multipath в ядре WSL обычно отсутствуют;
- **мосты, VLAN, агрегации на физических адаптерах** — сеть WSL устроена иначе, `ip link add
  type bridge` может пройти, но настоящего трафика через него не будет;
- **NVRAM/vTPM под BitLocker** — нечего шифровать, проверять нужно на настоящей Windows-VM;
- поведение при выключении хоста (`reboot`, гашение гостей) — WSL не перезагружает хост.

Эти пункты закрываются только на стенде с KVM и SAN.

## 11. Проверка после установки

```sh
systemctl status atom-virt
curl -s http://127.0.0.1:8080/api/v1/health
journalctl -u atom-virt | grep admin     # пароль первого администратора
```

Дальше — `http://<host>:8080`, вход, и первым делом `apt install qemu-guest-agent` внутри
гостя, чтобы появились адреса и заморозка ФС.
