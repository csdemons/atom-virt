// Command atom-virt is a small control plane for KVM: one binary that serves a
// web UI, a REST API and Prometheus metrics on top of libvirt.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"atom-virt/internal/api"
	"atom-virt/internal/auth"
	"atom-virt/internal/helper"
	"atom-virt/internal/metrics"
	"atom-virt/internal/netcfg"
	"atom-virt/internal/storage"
	"atom-virt/internal/store"
	"atom-virt/internal/sysinfo"
	"atom-virt/internal/update"
	"atom-virt/internal/virt"
	"atom-virt/internal/virt/fake"
	"atom-virt/internal/virt/libvirt"
	"atom-virt/web"
)

// version is overridden at build time:
// go build -ldflags "-X main.version=$(git describe --tags --always)"
var version = "0.1.0-dev"

func main() {
	var (
		listenAddr = flag.String("listen", "127.0.0.1:8080", "address to listen on")
		dataDir    = flag.String("data", "./data", "directory for metadata and disk images")
		backend    = flag.String("backend", "auto", "hypervisor backend: auto, fake or libvirt")
		libvirtURI = flag.String("libvirt-uri", "qemu:///system", "libvirt connection URI")
		accel      = flag.String("accel", "auto", "domain acceleration: auto (KVM when /dev/kvm exists), kvm, tcg")
		token      = flag.String("token", os.Getenv("ATOM_VIRT_TOKEN"), "bearer token the API requires; empty disables authentication")
		shutdownTO = flag.Duration("shutdown-timeout", 60*time.Second, "how long to wait for a guest to power off")
		netWindow  = flag.Duration("net-window", 2*time.Minute, "how long a host network change waits for confirmation before rolling back")
		netConf    = flag.String("net-config", "/etc/network/interfaces.d/atom-virt", "ifupdown fragment generated for confirmed host networks")
		backupDir  = flag.String("backup-dir", "", "where VM archives are written; empty means <data>/backups, point it at an NFS mount to keep them elsewhere")
		tlsCert    = flag.String("tls-cert", "", "TLS certificate; with -tls-key the panel is served over HTTPS")
		tlsKey     = flag.String("tls-key", "", "TLS private key for -tls-cert")
		netRecover = flag.Bool("net-recover", false, "roll back an unconfirmed host network change and exit")

		updateRepo     = flag.String("update-repo", "csdemons/atom-virt", "GitHub repository to check for releases")
		updateCheck    = flag.Bool("update-check", false, "print whether a newer release exists and exit")
		updateApply    = flag.Bool("update", false, "install the newest release and exit (needs root)")
		updateHealthTO = flag.Duration("update-health-timeout", time.Minute, "how long to wait for the new version to answer /health before rolling back")
		stopGuests     = flag.String("stop-guests", "auto", "stop guests on shutdown: auto (only on host shutdown), always, never")
		helperSocket   = flag.String("helper-socket", "/run/atom-virt/helper.sock", "unix socket of the privileged helper")
		helperMode     = flag.Bool("helper", false, "run as the privileged helper (root) and exit")

		ldapURL     = flag.String("ldap-url", "", "LDAP/ALD URL, e.g. ldaps://dc1.example.ru:636; empty disables directory login")
		ldapBase    = flag.String("ldap-base", "", "base DN for the user search, e.g. dc=example,dc=ru")
		ldapBindDN  = flag.String("ldap-bind-dn", "", "service account DN used for the search")
		ldapBindPwd = flag.String("ldap-bind-password", os.Getenv("ATOM_VIRT_LDAP_PASSWORD"), "service account password (prefer the environment variable)")
		ldapFilter  = flag.String("ldap-user-filter", "(sAMAccountName=%s)", "user filter; %s is replaced with the escaped login")
		ldapAdmin   = flag.String("ldap-admin-group", "", "group DN that grants the admin role")
		ldapOper    = flag.String("ldap-operator-group", "", "group DN that grants the operator role")
		ldapDefault = flag.String("ldap-default-role", "viewer", "role of an authenticated user with no mapped group")
	)
	flag.Parse()

	if *helperMode {
		os.Exit(runHelper(*helperSocket))
	}
	if *updateCheck || *updateApply {
		os.Exit(runUpdate(*updateApply, *updateRepo, version, *listenAddr, *tlsCert != "" || *tlsKey != "", *updateHealthTO))
	}

	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("atom-virt: ")

	hv, err := selectBackend(*backend, *libvirtURI, *accel)
	if err != nil {
		log.Fatalf("hypervisor: %v", err)
	}
	defer closeBackend(hv)

	if err := os.MkdirAll(filepath.Join(*dataDir, "disks"), 0o755); err != nil {
		log.Fatalf("create data directory: %v", err)
	}
	st, err := store.Open(*dataDir)
	if err != nil {
		log.Fatalf("metadata: %v", err)
	}
	// A background job cannot outlive the process that ran it. At startup the
	// ones still marked "running" become "interrupted", so the journal tells the
	// truth instead of showing work that is not happening.
	if n, err := st.InterruptRunningTasks(); err != nil {
		log.Printf("журнал задач: %v", err)
	} else if n > 0 {
		log.Printf("прервано незавершённых задач: %d", n)
	}
	node, err := os.Hostname()
	if err != nil || node == "" {
		node = "atom-virt"
	}

	// One collector, one hub: every connected dashboard sees the same samples.
	hub := metrics.NewHub()
	collector := metrics.NewCollector(hv)
	collectCtx, stopCollector := context.WithCancel(context.Background())
	defer stopCollector()
	go hub.Run(collectCtx, time.Second, collector.Sample)
	// Disks always live in a datastore. "local" is the built-in one; iSCSI
	// datastores are attached at startup and re-attached by the operator if the
	// array was not reachable yet.
	dsm := storage.New(storage.ExecHost{})
	local, ok := st.GetDatastore("local")
	if !ok {
		local = storage.Config{Name: "local", Kind: storage.KindDir, Path: filepath.Join(*dataDir, "disks")}
	}
	if _, err := dsm.Attach(context.Background(), local); err != nil {
		log.Fatalf("local datastore: %v", err)
	}
	if err := st.PutDatastore(local); err != nil {
		log.Fatalf("record local datastore: %v", err)
	}
	go attachDatastores(st, dsm)

	netmgr := netcfg.New(netcfg.ExecRunner{}, *dataDir, *netConf, *netWindow)

	// -net-recover is what the root guard timer runs: it undoes a change whose
	// confirmation window closed while the panel was down.
	if *netRecover {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		tx, rolled, err := netmgr.RecoverPending(ctx, false)
		if err != nil {
			log.Fatalf("network recovery: %v", err)
		}
		if rolled {
			log.Printf("сети: откатано неподтверждённое изменение %s", tx.ID)
		}
		return
	}
	// On a normal start any pending change is undone at once: the operator lost
	// the confirmation screen, so the previous state is the safe default.
	if tx, rolled, err := netmgr.RecoverPending(context.Background(), true); err != nil {
		log.Printf("сети: восстановление после перезапуска: %v", err)
	} else if rolled {
		log.Printf("сети: откатано изменение %s, не подтверждённое до перезапуска", tx.ID)
	}

	// Directory login is optional and additive: local accounts keep working,
	// and a local account always wins over a directory user with the same name.
	var directory *auth.LDAP
	if *ldapURL != "" {
		directory = auth.NewLDAP(auth.LDAPConfig{
			URL:           *ldapURL,
			BaseDN:        *ldapBase,
			BindDN:        *ldapBindDN,
			BindPassword:  *ldapBindPwd,
			UserFilter:    *ldapFilter,
			AdminGroup:    *ldapAdmin,
			OperatorGroup: *ldapOper,
			DefaultRole:   auth.Role(*ldapDefault),
		}, auth.ExecRunner{})
		log.Printf("LDAP включён: %s, база %s, роль по умолчанию %s", *ldapURL, *ldapBase, *ldapDefault)
	}

	handler := api.New(api.Config{
		NodeName:        node,
		DataDir:         *dataDir,
		BackupDir:       *backupDir,
		Token:           *token,
		ShutdownTimeout: *shutdownTO,
		Version:         version,
		UpdateRepo:      *updateRepo,
		// Host network changes need CAP_NET_ADMIN; the packaged unit runs as an
		// ordinary user on purpose, so the panel reports the limitation instead
		// of failing with a raw ip(8) error.
		Privileged: sysinfo.NetAdmin(),
	}, api.Deps{
		Hypervisor: hv,
		Store:      st,
		Hub:        hub,
		Storage:    dsm,
		Net:        netmgr,
		Directory:  directory,
		Helper:     helper.NewClient(*helperSocket),
		Web:        web.Assets,
	})

	// Disks created by the panel must be reachable by the QEMU user; the ACL is
	// applied here so an operator never runs setfacl by hand after a new VM.
	aclCtx, stopACL := context.WithTimeout(context.Background(), 30*time.Second)
	handler.EnsureDiskAccess(aclCtx)
	stopACL()

	// The first start creates an administrator and prints the password once.
	if name, password, err := handler.EnsureAdmin(); err != nil {
		log.Fatalf("bootstrap administrator: %v", err)
	} else if password != "" {
		log.Printf("создан администратор %q с паролем %q", name, password)
		log.Printf("пароль показан один раз: войдите и смените его")
	}

	schedCtx, stopScheduler := context.WithCancel(context.Background())
	defer stopScheduler()
	go handler.RunBackupSchedules(schedCtx)

	// Ordered autostart: the panel runs the sequence itself so that a database
	// comes up before the application server that needs it.
	bootCtx, stopBoot := context.WithCancel(context.Background())
	defer stopBoot()
	go handler.RunBootSequence(bootCtx)

	// Watchdog for machines that asked to be restarted after a crash. A clean
	// shutdown is a decision, so only the crashed state is picked up.
	go handler.RunWatchdog(bootCtx, 20*time.Second)

	if *token == "" && !isLoopback(*listenAddr) && handler.AuthEnabled() {
		log.Printf("WARNING: API доступен не только с localhost; вход по паролю и токену включён")
	}

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	useTLS := *tlsCert != "" || *tlsKey != ""
	if useTLS && (*tlsCert == "" || *tlsKey == "") {
		log.Fatalf("нужны оба флага: -tls-cert и -tls-key")
	}

	serveErr := make(chan error, 1)
	log.Printf("listening on %s://%s (backend %s, data %s)", scheme(useTLS), *listenAddr, hv.Name(), *dataDir)
	go func() {
		if useTLS {
			serveErr <- httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
			return
		}
		serveErr <- httpSrv.ListenAndServe()
	}()

	// Shutdown runs on the main goroutine on purpose: the process must not exit
	// while the guests are still being asked to power off. A signal that only
	// restarts the panel must not stop the machines at all.
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	case sig := <-sigCh:
		log.Printf("получен %s, останавливаюсь", sig)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = httpSrv.Shutdown(ctx)
		cancel()

		// Background jobs get a moment to land their final write; a job killed
		// mid-save would leave the metadata half-written.
		handler.CancelJobs()
		if !handler.WaitJobs(30 * time.Second) {
			log.Printf("фоновые задачи не завершились за 30 секунд")
		}

		if stopsGuests(*stopGuests) {
			gctx, gcancel := context.WithTimeout(context.Background(), *shutdownTO+30*time.Second)
			handler.ShutdownGuests(gctx)
			gcancel()
		} else {
			log.Printf("остановка только панели: гости продолжают работать")
		}
	}
	log.Printf("stopped")
}

// runHelper is the privileged half: a narrow service on a unix socket that does
// only the two things the panel cannot do as an ordinary user.
func runHelper(socket string) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	gid := -1
	if g, err := user.LookupGroup("atom-virt"); err == nil {
		if n, err := strconv.Atoi(g.Gid); err == nil {
			gid = n
		}
	}

	srv := &helper.Server{Run: storage.ExecHost{}}
	log.Printf("helper: слушаю %s", socket)
	if err := helper.Serve(ctx, socket, srv, gid); err != nil {
		log.Printf("helper: %v", err)
		return 1
	}
	return 0
}

// stopsGuests decides whether SIGTERM means "the host is going down" or "the
// panel is being restarted". An update of Atom Virt must not stop the machines;
// a host shutdown must.
func stopsGuests(mode string) bool {
	switch mode {
	case "always":
		return true
	case "never":
		return false
	}
	return sysinfo.HostShuttingDown(context.Background(), func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	})
}

func scheme(tls bool) string {
	if tls {
		return "https"
	}
	return "http"
}

// runUpdate is the command-line half of the updater: it works without libvirt,
// without the data directory and without the panel, which is what lets a root
// systemd timer call it.
func runUpdate(apply bool, repo, current, listen string, useTLS bool, healthTimeout time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	client := update.New(repo)
	rel, err := client.Latest(ctx)
	if err != nil {
		log.Printf("проверка обновлений: %v", err)
		return 1
	}

	if update.Compare(rel.Tag, current) <= 0 {
		log.Printf("установлена последняя версия %s", current)
		return 0
	}
	log.Printf("доступна версия %s (сейчас %s): %s", update.Version(rel.Tag), current, rel.URL)

	if !apply {
		return 0
	}

	asset, err := update.PickDeb(rel)
	if err != nil {
		log.Printf("обновление: %v", err)
		return 1
	}
	dir := "/var/cache/atom-virt"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("каталог для загрузки: %v", err)
		return 1
	}
	path, err := client.Download(ctx, asset, dir)
	if err != nil {
		log.Printf("скачивание: %v", err)
		return 1
	}

	// dpkg returning zero only means the files were unpacked: whether the new
	// version actually serves is a different question, and a broken release used
	// to leave the panel dead with no way back.
	binary, err := os.Executable()
	if err != nil {
		log.Printf("не удалось определить путь к исполняемому файлу: %v", err)
		return 1
	}
	health := healthChecker(listenURL(listen, useTLS))
	if err := update.InstallChecked(ctx, storage.ExecHost{}, path, binary,
		filepath.Join(dir, "atom-virt.previous"), health, healthTimeout); err != nil {
		log.Printf("обновление: %v", err)
		return 1
	}
	log.Printf("обновление до %s установлено и проверено", update.Version(rel.Tag))
	return 0
}

// listenURL turns the listen address into a URL the health check can call.
func listenURL(addr string, tls bool) string {
	scheme := "http"
	if tls {
		scheme = "https"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return scheme + "://" + addr + "/api/v1/health"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + "/api/v1/health"
}

// healthChecker polls the running service. A 200 from /api/v1/health means the
// process is up and has its metadata loaded.
func healthChecker(url string) update.HealthChecker {
	client := &http.Client{Timeout: 3 * time.Second}
	return func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("health вернул %d", resp.StatusCode)
		}
		return nil
	}
}

// attachDatastores reconnects iSCSI datastores after a restart. It runs in the
// background: a SAN that is unreachable must not stop the control plane.
func attachDatastores(st *store.Store, dsm *storage.Manager) {
	for _, cfg := range st.ListDatastores() {
		if cfg.Kind != storage.KindISCSI {
			continue
		}
		if dsm.Status(context.Background(), cfg).Active {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		status, err := dsm.Attach(ctx, cfg)
		cancel()
		if err != nil {
			log.Printf("WARNING: datastore %s is not attached: %v", cfg.Name, err)
			continue
		}
		log.Printf("datastore %s attached at %s", status.Name, status.Path)
	}
}

func selectBackend(name, uri, accel string) (virt.Backend, error) {
	switch name {
	case "fake":
		log.Printf("using the in-memory fake backend")
		return fake.New(), nil
	case "libvirt":
		return libvirt.New(uri, accel)
	case "auto":
		b, err := libvirt.New(uri, accel)
		if err == nil {
			log.Printf("using libvirt at %s", uri)
			return b, nil
		}
		log.Printf("libvirt is not available (%v); falling back to the fake backend", err)
		return fake.New(), nil
	default:
		return nil, fmt.Errorf("unknown backend %q: want auto, fake or libvirt", name)
	}
}

func closeBackend(hv virt.Backend) {
	if c, ok := hv.(io.Closer); ok {
		if err := c.Close(); err != nil {
			log.Printf("close hypervisor: %v", err)
		}
	}
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	switch host {
	case "127.0.0.1", "::1", "localhost", "":
		return true
	}
	return false
}
