package api_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atom-virt/internal/api"
	"atom-virt/internal/auth"
	"atom-virt/internal/metrics"
	"atom-virt/internal/netcfg"
	"atom-virt/internal/storage"
	"atom-virt/internal/store"
	"atom-virt/internal/update"
	"atom-virt/internal/virt"
	"atom-virt/internal/virt/fake"
	"atom-virt/web"
)

type harness struct {
	server *httptest.Server
	dir    string
	hub    *metrics.Hub
	hv     *fake.Backend
	api    *api.Server
}

// ipRunner answers the two read-only ip commands and accepts everything else,
// so host networking can be exercised without root or a real kernel.
type ipRunner struct{ log []string }

func (r *ipRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.log = append(r.log, name+" "+strings.Join(args, " "))
	if name == "ip" && len(args) >= 2 && args[0] == "-j" && args[1] == "addr" {
		return []byte(`[
		 {"ifname":"eno1","operstate":"UP","address":"aa:bb:cc:00:00:01","addr_info":[{"family":"inet","local":"10.0.0.10","prefixlen":24}]},
		 {"ifname":"eno2","operstate":"UP","address":"aa:bb:cc:00:00:02"},
		 {"ifname":"eno3","operstate":"UP","address":"aa:bb:cc:00:00:03"}
		]`), nil
	}
	if name == "ip" && len(args) >= 3 && args[0] == "-j" && args[1] == "route" {
		return []byte(`[{"dst":"default","gateway":"10.0.0.1","dev":"eno1"}]`), nil
	}
	return nil, nil
}

// copyRunner stands in for qemu-img on a machine that has none: it copies the
// source file to the destination the same way a flattening convert would.
type copyRunner struct{}

func (copyRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, errTestRunner
	}
	// qemu-img check <path>: our fake images are bytes, but the call has to be
	// answered or verification would always fail.
	if args[0] == "check" {
		return nil, nil
	}
	// qemu-img resize <path> <size>: the fake keeps the file as is.
	if args[0] == "resize" {
		return nil, nil
	}
	// qemu-img create -f qcow2 <path> <size>: creating a data disk.
	if args[0] == "create" && len(args) >= 2 {
		path := args[len(args)-2]
		return nil, os.WriteFile(path, []byte("fake-disk\n"), 0o644)
	}
	if len(args) < 2 {
		return nil, errTestRunner
	}
	src, dst := args[len(args)-2], args[len(args)-1]
	raw, err := os.ReadFile(src)
	if err != nil {
		return nil, err
	}
	return nil, os.WriteFile(dst, raw, 0o644)
}

var errTestRunner = errors.New("copy runner: unexpected command")

// ldapTestRunner answers ldapsearch and ldapwhoami for the login tests.
type ldapTestRunner struct{ password string }

func (r *ldapTestRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	switch name {
	case "ldapsearch":
		return []byte("dn: CN=Ivan Petrov,OU=People,DC=example,DC=ru\n" +
			"memberOf: CN=atom-virt-admins,OU=Groups,DC=example,DC=ru\n"), nil
	case "ldapwhoami":
		file := ""
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-y" {
				file = args[i+1]
			}
		}
		if file == "" {
			return nil, errTestRunner
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(raw)) != r.password {
			return nil, errors.New("invalid credentials")
		}
		return []byte("u:dn"), nil
	}
	return nil, errTestRunner
}

func newHarness(t *testing.T, token string) *harness {
	return newHarnessOpts(t, token, nil, nil)
}

type harnessOption func(*api.Deps)

func withTicketTTL(ttl time.Duration) harnessOption {
	return func(d *api.Deps) { d.TicketTTL = ttl }
}

func newHarnessOpts(t *testing.T, token string, directory *auth.LDAP, updater *update.Client, opts ...harnessOption) *harness {
	t.Helper()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "disks"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	base := filepath.Join(dir, "base.qcow2")
	if err := os.WriteFile(base, []byte("not a real image"), 0o644); err != nil {
		t.Fatalf("write base image: %v", err)
	}
	if err := st.PutTemplate(store.Template{
		Name: "debian-12", BaseImage: base, Format: "qcow2",
		MemoryMiB: 1024, VCPUs: 2, DiskGiB: 5,
	}); err != nil {
		t.Fatalf("put template: %v", err)
	}

	hub := metrics.NewHub()
	hub.Publish(metrics.Sample{
		Time:       time.Now().UTC(),
		CPUPercent: 12.5,
		MemTotal:   1 << 30,
		MemUsed:    1 << 29,
		VMs:        []metrics.VMSample{{Name: "demo", State: "running"}},
	})

	dsm := storage.New(nil)
	local := storage.Config{Name: "local", Kind: storage.KindDir, Path: filepath.Join(dir, "disks")}
	if _, err := dsm.Attach(context.Background(), local); err != nil {
		t.Fatalf("local datastore: %v", err)
	}
	if err := st.PutDatastore(local); err != nil {
		t.Fatalf("record datastore: %v", err)
	}

	netmgr := netcfg.New(&ipRunner{}, dir, filepath.Join(dir, "interfaces.atom-virt"), time.Minute)

	hv := fake.New()

	deps := api.Deps{
		Hypervisor:     hv,
		Store:          st,
		Hub:            hub,
		Storage:        dsm,
		Net:            netmgr,
		Backup:         copyRunner{},
		Directory:      directory,
		Update:         updater,
		VerifyBootWait: time.Millisecond,
		DatastoreWait:  10 * time.Millisecond,
		Web:            web.Assets,
	}
	for _, opt := range opts {
		opt(&deps)
	}

	srv := api.New(api.Config{
		NodeName:        "test-node",
		DataDir:         dir,
		Token:           token,
		ShutdownTimeout: 2 * time.Second,
		Version:         "test",
		Privileged:      true,
	}, deps)

	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &harness{server: ts, dir: dir, hub: hub, hv: hv, api: srv}
}

func (h *harness) do(t *testing.T, method, path string, body interface{}) (int, map[string]interface{}) {
	return h.doAs(t, "", method, path, body)
}

func (h *harness) doAs(t *testing.T, token, method, path string, body interface{}) (int, map[string]interface{}) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.server.URL+path, reader)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	defer res.Body.Close()

	raw, _ := io.ReadAll(res.Body)
	out := map[string]interface{}{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return res.StatusCode, out
}

func TestVMLifecycle(t *testing.T) {
	h := newHarness(t, "")

	code, created := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name":     "web-01",
		"template": "debian-12",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, created)
	}
	if created["state"] != "shutoff" {
		t.Fatalf("a new vm must be shut off, got %v", created["state"])
	}
	if created["memory_mib"] != float64(1024) || created["vcpus"] != float64(2) {
		t.Fatalf("template defaults were not applied: %v", created)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "disks", "web-01.qcow2")); err != nil {
		t.Fatalf("disk was not created: %v", err)
	}

	code, list := h.do(t, http.MethodGet, "/api/v1/vms", nil)
	if code != http.StatusOK {
		t.Fatalf("list: want 200, got %d", code)
	}
	if vms, _ := list["vms"].([]interface{}); len(vms) != 1 {
		t.Fatalf("want one vm, got %v", list["vms"])
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/web-01/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	code, console := h.do(t, http.MethodGet, "/api/v1/vms/web-01/console", nil)
	if code != http.StatusOK {
		t.Fatalf("console: want 200, got %d (%v)", code, console)
	}

	// A running VM can be snapshotted now: disk-only by default, memory if asked.
	if code, body := h.do(t, http.MethodPost, "/api/v1/vms/web-01/snapshots", map[string]interface{}{
		"name": "s-live",
	}); code != http.StatusCreated {
		t.Fatalf("snapshot of a running vm: want 201, got %d (%v)", code, body)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/web-01/shutdown", nil); code != http.StatusOK {
		t.Fatalf("shutdown: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/web-01/snapshots", map[string]interface{}{"name": "s1"}); code != http.StatusCreated {
		t.Fatalf("snapshot of a stopped vm: want 201, got %d", code)
	}
	code, snaps := h.do(t, http.MethodGet, "/api/v1/vms/web-01/snapshots", nil)
	if code != http.StatusOK {
		t.Fatalf("list snapshots: want 200, got %d", code)
	}
	if got, _ := snaps["snapshots"].([]interface{}); len(got) != 2 {
		t.Fatalf("want two snapshots, got %v", snaps["snapshots"])
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/web-01", nil); code != http.StatusNoContent {
		t.Fatalf("delete: want 204, got %d", code)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "disks", "web-01.qcow2")); !os.IsNotExist(err) {
		t.Fatalf("disk should be gone, stat error: %v", err)
	}

	_, tasks := h.do(t, http.MethodGet, "/api/v1/tasks", nil)
	taskList, _ := tasks["tasks"].([]interface{})
	if len(taskList) == 0 {
		t.Fatal("no tasks were recorded")
	}
}

func TestCreateValidation(t *testing.T) {
	h := newHarness(t, "")

	code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{"name": "Bad_Name", "template": "debian-12"})
	if code != http.StatusBadRequest {
		t.Fatalf("bad name: want 400, got %d", code)
	}
	code, _ = h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{"name": "ok-name", "template": "missing"})
	if code != http.StatusNotFound {
		t.Fatalf("missing template: want 404, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{"name": "ok-name", "template": "debian-12"}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{"name": "ok-name", "template": "debian-12"}); code != http.StatusConflict {
		t.Fatalf("duplicate: want 409, got %d", code)
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, "s3cret")

	res, err := http.Get(h.server.URL + "/api/v1/vms")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: want 401, got %d", res.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/api/v1/vms", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("with a token: want 200, got %d", res.StatusCode)
	}
}

func TestIndexAndMetrics(t *testing.T) {
	h := newHarness(t, "")

	res, err := http.Get(h.server.URL + "/")
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("atom-virt")) {
		t.Fatalf("index: status %d, body %q", res.StatusCode, raw[:min(len(raw), 60)])
	}

	res, err = http.Get(h.server.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	raw, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if !bytes.Contains(raw, []byte("atom-virt_vms{state=\"shutoff\"}")) {
		t.Fatalf("metrics do not contain the vm gauge:\n%s", raw)
	}
}

func TestLiveMetrics(t *testing.T) {
	h := newHarness(t, "")

	code, body := h.do(t, http.MethodGet, "/api/v1/metrics/live", nil)
	if code != http.StatusOK {
		t.Fatalf("live metrics: want 200, got %d", code)
	}
	if body["cpu_percent"] != 12.5 {
		t.Fatalf("unexpected sample: %v", body)
	}
}

func TestMetricsStream(t *testing.T) {
	h := newHarness(t, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+"/api/v1/stream", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer res.Body.Close()

	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type: %v", ct)
	}

	reader := bufio.NewReader(res.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read event: %v", err)
	}
	if strings.TrimSpace(line) != "event: metrics" {
		t.Fatalf("want a metrics event, got %q", line)
	}
	line, err = reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read data: %v", err)
	}
	data := strings.TrimPrefix(strings.TrimSpace(line), "data: ")

	var sample metrics.Sample
	if err := json.Unmarshal([]byte(data), &sample); err != nil {
		t.Fatalf("decode %q: %v", data, err)
	}
	if sample.CPUPercent != 12.5 || len(sample.VMs) != 1 {
		t.Fatalf("unexpected sample: %+v", sample)
	}
}

func TestNetworks(t *testing.T) {
	h := newHarness(t, "")

	code, created := h.do(t, http.MethodPost, "/api/v1/networks", map[string]interface{}{
		"name": "lab-net", "type": "nat", "subnet": "10.100.0.0/24",
	})
	if code != http.StatusCreated {
		t.Fatalf("create network: want 201, got %d (%v)", code, created)
	}
	if created["gateway"] != "10.100.0.1" {
		t.Fatalf("gateway was not derived from the subnet: %v", created["gateway"])
	}
	if created["type"] != "nat" || created["active"] != true {
		t.Fatalf("unexpected network: %v", created)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "net-vm", "template": "debian-12", "network": "lab-net",
	})
	if code != http.StatusCreated {
		t.Fatalf("create vm on the network: want 201, got %d (%v)", code, vm)
	}
	ifaces, _ := vm["interfaces"].([]interface{})
	if len(ifaces) != 1 {
		t.Fatalf("want one interface, got %v", vm["interfaces"])
	}
	if got := ifaces[0].(map[string]interface{})["network"]; got != "lab-net" {
		t.Fatalf("vm is on %v, want lab-net", got)
	}

	// A network in use must not be removed from under a live VM.
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/networks/lab-net", nil); code != http.StatusConflict {
		t.Fatalf("delete a network in use: want 409, got %d", code)
	}

	_, list := h.do(t, http.MethodGet, "/api/v1/networks", nil)
	nets, _ := list["networks"].([]interface{})
	var attached float64
	for _, raw := range nets {
		n := raw.(map[string]interface{})
		if n["name"] == "lab-net" {
			attached, _ = n["vms"].(float64)
		}
	}
	if attached != 1 {
		t.Fatalf("attachment count = %v, want 1", attached)
	}

	// A bridge network needs a bridge name and may carry a VLAN tag.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/networks", map[string]interface{}{
		"name": "broken", "type": "bridge",
	}); code != http.StatusBadRequest {
		t.Fatalf("bridge without a name: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/networks", map[string]interface{}{
		"name": "vlan100", "type": "bridge", "bridge": "vmbr0", "vlan": 100,
	}); code != http.StatusCreated {
		t.Fatalf("vlan bridge: want 201, got %d", code)
	}

	// A VM pointing at a network that does not exist must fail early.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "ghost", "template": "debian-12", "network": "nope",
	}); code != http.StatusNotFound {
		t.Fatalf("unknown network: want 404, got %d", code)
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/net-vm", nil); code != http.StatusNoContent {
		t.Fatalf("delete vm: want 204, got %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/networks/lab-net", nil); code != http.StatusNoContent {
		t.Fatalf("delete unused network: want 204, got %d", code)
	}
}

func TestDatastores(t *testing.T) {
	h := newHarness(t, "")

	code, list := h.do(t, http.MethodGet, "/api/v1/datastores", nil)
	if code != http.StatusOK {
		t.Fatalf("list datastores: want 200, got %d", code)
	}
	stores, _ := list["datastores"].([]interface{})
	if len(stores) != 1 || stores[0].(map[string]interface{})["name"] != "local" {
		t.Fatalf("the built-in local datastore is missing: %v", list["datastores"])
	}

	// iSCSI without a portal is rejected before any command runs.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/datastores", map[string]interface{}{
		"name": "san", "kind": "iscsi",
	}); code != http.StatusBadRequest {
		t.Fatalf("iscsi without a portal: want 400, got %d", code)
	}

	// A directory datastore can be added and used for VM disks.
	extra := filepath.Join(h.dir, "san", "disks")
	code, created := h.do(t, http.MethodPost, "/api/v1/datastores", map[string]interface{}{
		"name": "san", "kind": "dir", "path": extra,
	})
	if code != http.StatusCreated {
		t.Fatalf("create datastore: want 201, got %d (%v)", code, created)
	}
	if created["active"] != true {
		t.Fatalf("a directory datastore must be active: %v", created)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "ds-vm", "template": "debian-12", "datastore": "san",
	})
	if code != http.StatusCreated {
		t.Fatalf("create vm on datastore: want 201, got %d (%v)", code, vm)
	}
	if vm["datastore"] != "san" {
		t.Fatalf("vm datastore = %v, want san", vm["datastore"])
	}
	if _, err := os.Stat(filepath.Join(extra, "ds-vm.qcow2")); err != nil {
		t.Fatalf("the disk did not land in the datastore: %v", err)
	}

	// A datastore holding a VM must not disappear; neither does the built-in one.
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/datastores/san", nil); code != http.StatusConflict {
		t.Fatalf("delete a datastore in use: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/datastores/local", nil); code != http.StatusConflict {
		t.Fatalf("delete the built-in datastore: want 409, got %d", code)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "ghost-ds", "template": "debian-12", "datastore": "nope",
	}); code != http.StatusNotFound {
		t.Fatalf("unknown datastore: want 404, got %d", code)
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/ds-vm", nil); code != http.StatusNoContent {
		t.Fatalf("delete vm: want 204, got %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/datastores/san", nil); code != http.StatusNoContent {
		t.Fatalf("delete unused datastore: want 204, got %d", code)
	}
}

func TestHostNetwork(t *testing.T) {
	h := newHarness(t, "")

	code, body := h.do(t, http.MethodGet, "/api/v1/host/interfaces", nil)
	if code != http.StatusOK {
		t.Fatalf("interfaces: want 200, got %d (%v)", code, body)
	}
	ifaces, _ := body["interfaces"].([]interface{})
	// The fixture describes eno1 (with an address), eno2 and eno3 (both free).
	if len(ifaces) != 3 {
		t.Fatalf("want 3 interfaces, got %v", body["interfaces"])
	}

	// Planning is read-only and must show the exact commands and a warning.
	code, plan := h.do(t, http.MethodPost, "/api/v1/host/network/plan", map[string]interface{}{
		"kind": "vlan", "parent": "eno1", "vlan_id": 100,
	})
	if code != http.StatusOK {
		t.Fatalf("plan: want 200, got %d (%v)", code, plan)
	}
	preview, _ := plan["preview"].([]interface{})
	if len(preview) == 0 {
		t.Fatal("the plan has no preview")
	}
	if warnings, _ := plan["warnings"].([]interface{}); len(warnings) == 0 {
		t.Fatal("a host network change must carry a warning")
	}

	// Invalid requests are rejected before anything runs.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/host/network/plan", map[string]interface{}{
		"kind": "vlan", "parent": "eno9", "vlan_id": 100,
	}); code != http.StatusBadRequest {
		t.Fatalf("plan with a missing parent: want 400, got %d", code)
	}

	code, applied := h.do(t, http.MethodPost, "/api/v1/host/network/apply", map[string]interface{}{
		"kind": "vlan", "parent": "eno1", "vlan_id": 100,
	})
	if code != http.StatusCreated {
		t.Fatalf("apply: want 201, got %d (%v)", code, applied)
	}
	id, _ := applied["id"].(string)
	if id == "" || applied["state"] != "pending" {
		t.Fatalf("unexpected transaction: %v", applied)
	}

	// Only one change may wait for confirmation at a time.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/host/network/apply", map[string]interface{}{
		"kind": "vlan", "parent": "eno1", "vlan_id": 101,
	}); code != http.StatusConflict {
		t.Fatalf("second apply: want 409, got %d", code)
	}

	_, pending := h.do(t, http.MethodGet, "/api/v1/host/network/pending", nil)
	if pending["pending"] == nil {
		t.Fatal("the pending change is not reported")
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/host/network/"+id+"/confirm", nil); code != http.StatusOK {
		t.Fatalf("confirm: want 200, got %d", code)
	}
	_, after := h.do(t, http.MethodGet, "/api/v1/host/network/pending", nil)
	if after["pending"] != nil {
		t.Fatal("the window did not close after confirmation")
	}
}

func TestGuestAgent(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "agent-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/agent-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}

	code, info := h.do(t, http.MethodGet, "/api/v1/vms/agent-vm/agent", nil)
	if code != http.StatusOK {
		t.Fatalf("agent: want 200, got %d (%v)", code, info)
	}
	if info["reachable"] != true {
		t.Fatalf("the agent must be reachable on a running vm: %v", info)
	}
	if info["hostname"] != "agent-vm" {
		t.Fatalf("hostname = %v", info["hostname"])
	}
	if ips, _ := info["ips"].([]interface{}); len(ips) != 1 {
		t.Fatalf("ips = %v", info["ips"])
	}

	// The address from the metrics sample is merged into the VM view.
	h.hub.Publish(metrics.Sample{
		Time: time.Now().UTC(),
		VMs:  []metrics.VMSample{{Name: "agent-vm", State: "running", IP: "10.100.0.42"}},
	})
	_, vm := h.do(t, http.MethodGet, "/api/v1/vms/agent-vm", nil)
	if vm["ip"] != "10.100.0.42" {
		t.Fatalf("vm ip = %v, want the address from the metrics sample", vm["ip"])
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/agent-vm/agent/fsfreeze", map[string]interface{}{
		"action": "freeze",
	}); code != http.StatusOK {
		t.Fatalf("freeze: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/agent-vm/agent/fsfreeze", map[string]interface{}{
		"action": "thaw",
	}); code != http.StatusOK {
		t.Fatalf("thaw: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/agent-vm/agent/fsfreeze", map[string]interface{}{
		"action": "explode",
	}); code != http.StatusBadRequest {
		t.Fatalf("unknown action: want 400, got %d", code)
	}

	// A console request without a reachable VNC port fails cleanly.
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms/agent-vm/console/ws", nil); code != http.StatusBadGateway {
		t.Fatalf("console ws without vnc: want 502, got %d", code)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/agent-vm/shutdown", nil); code != http.StatusOK {
		t.Fatalf("shutdown: want 200, got %d", code)
	}
	_, stopped := h.do(t, http.MethodGet, "/api/v1/vms/agent-vm/agent", nil)
	if stopped["reachable"] != false {
		t.Fatalf("a stopped vm must report the agent as unreachable: %v", stopped)
	}
}

func TestSnapshots(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "snap-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	// Quiescing needs a running guest.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/snapshots", map[string]interface{}{
		"name": "q", "quiesce": true,
	}); code != http.StatusConflict {
		t.Fatalf("quiesce on a stopped vm: want 409, got %d", code)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}

	if code, body := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/snapshots", map[string]interface{}{
		"name": "first",
	}); code != http.StatusCreated {
		t.Fatalf("disk-only snapshot: want 201, got %d (%v)", code, body)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/snapshots", map[string]interface{}{
		"name": "second", "memory": true,
	}); code != http.StatusCreated {
		t.Fatalf("memory snapshot: want 201, got %d", code)
	}

	_, list := h.do(t, http.MethodGet, "/api/v1/vms/snap-vm/snapshots", nil)
	snaps, _ := list["snapshots"].([]interface{})
	if len(snaps) != 2 {
		t.Fatalf("want two snapshots, got %v", list["snapshots"])
	}
	var withMemory float64
	for _, raw := range snaps {
		s := raw.(map[string]interface{})
		if s["name"] == "second" && s["memory"] == true {
			withMemory = 1
		}
	}
	if withMemory != 1 {
		t.Fatalf("the memory flag was not reported: %v", snaps)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/snapshots/first/revert", nil); code != http.StatusOK {
		t.Fatalf("revert: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/snap-vm/snapshots/ghost/revert", nil); code != http.StatusNotFound {
		t.Fatalf("revert to a missing snapshot: want 404, got %d", code)
	}

	// Deleting a snapshot that has newer children is refused, not merged.
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/snap-vm/snapshots/first", nil); code != http.StatusConflict {
		t.Fatalf("delete a parent snapshot: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/snap-vm/snapshots/second", nil); code != http.StatusNoContent {
		t.Fatalf("delete the newest snapshot: want 204, got %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/vms/snap-vm/snapshots/first", nil); code != http.StatusNoContent {
		t.Fatalf("delete the last snapshot: want 204, got %d", code)
	}
}

func TestCloneAndTemplate(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "src-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	// Cloning and templating read the disk, so a running VM is refused.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/clone", map[string]interface{}{
		"name": "dst-vm",
	}); code != http.StatusConflict {
		t.Fatalf("clone of a running vm: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/template", map[string]interface{}{
		"name": "golden",
	}); code != http.StatusConflict {
		t.Fatalf("template from a running vm: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/shutdown", nil); code != http.StatusOK {
		t.Fatalf("shutdown: want 200, got %d", code)
	}

	code, clone := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/clone", map[string]interface{}{
		"name": "dst-vm",
	})
	if code != http.StatusCreated {
		t.Fatalf("clone: want 201, got %d (%v)", code, clone)
	}
	if clone["name"] != "dst-vm" || clone["cloned_from"] != "src-vm" {
		t.Fatalf("unexpected clone: %v", clone)
	}
	if clone["state"] != "shutoff" {
		t.Fatalf("a clone must start shut off: %v", clone["state"])
	}
	disk, _ := clone["disk_path"].(string)
	if !strings.HasSuffix(disk, "dst-vm.qcow2") {
		t.Fatalf("clone disk = %q", disk)
	}
	if _, err := os.Stat(disk); err != nil {
		t.Fatalf("the cloned disk does not exist: %v", err)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/clone", map[string]interface{}{
		"name": "dst-vm",
	}); code != http.StatusConflict {
		t.Fatalf("cloning onto an existing name: want 409, got %d", code)
	}

	code, tpl := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/template", map[string]interface{}{
		"name": "golden",
	})
	if code != http.StatusCreated {
		t.Fatalf("template: want 201, got %d (%v)", code, tpl)
	}
	base, _ := tpl["base_image"].(string)
	if !strings.HasSuffix(base, filepath.Join("templates", "golden.qcow2")) {
		t.Fatalf("template image = %q", base)
	}
	if _, err := os.Stat(base); err != nil {
		t.Fatalf("the template image does not exist: %v", err)
	}

	// The new template is immediately usable.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "from-golden", "template": "golden",
	}); code != http.StatusCreated {
		t.Fatalf("create from the new template: want 201, got %d", code)
	}
}

func TestUsersAndRoles(t *testing.T) {
	h := newHarness(t, "")

	// With no accounts the API is open (the bootstrap creates the first admin).
	if code, me := h.do(t, http.MethodGet, "/api/v1/auth/me", nil); code != http.StatusOK {
		t.Fatalf("me without accounts: want 200, got %d (%v)", code, me)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "root", "role": "admin", "password": "correct-horse",
	}); code != http.StatusCreated {
		t.Fatalf("create admin: want 201, got %d", code)
	}

	// From now on the API is closed.
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous access after an account exists: want 401, got %d", code)
	}

	// Wrong password is rejected.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "root", "password": "wrong",
	}); code != http.StatusUnauthorized {
		t.Fatalf("bad password: want 401, got %d", code)
	}

	code, login := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "root", "password": "correct-horse",
	})
	if code != http.StatusOK {
		t.Fatalf("login: want 200, got %d (%v)", code, login)
	}
	adminToken, _ := login["token"].(string)
	if adminToken == "" {
		t.Fatal("no session token")
	}
	if code, _ := h.doAs(t, adminToken, http.MethodGet, "/api/v1/vms", nil); code != http.StatusOK {
		t.Fatalf("admin GET: want 200, got %d", code)
	}

	// A viewer may read but not write, and may not look at accounts.
	if code, _ := h.doAs(t, adminToken, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "guest", "role": "viewer", "password": "read-only-pass",
	}); code != http.StatusCreated {
		t.Fatalf("create viewer: want 201, got %d", code)
	}
	_, viewerLogin := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "guest", "password": "read-only-pass",
	})
	viewerToken, _ := viewerLogin["token"].(string)
	if viewerToken == "" {
		t.Fatal("no viewer token")
	}
	if code, _ := h.doAs(t, viewerToken, http.MethodGet, "/api/v1/vms", nil); code != http.StatusOK {
		t.Fatalf("viewer GET: want 200, got %d", code)
	}
	if code, _ := h.doAs(t, viewerToken, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "nope", "template": "debian-12",
	}); code != http.StatusForbidden {
		t.Fatalf("viewer POST: want 403, got %d", code)
	}
	if code, _ := h.doAs(t, viewerToken, http.MethodGet, "/api/v1/users", nil); code != http.StatusForbidden {
		t.Fatalf("viewer users list: want 403, got %d", code)
	}

	// An operator may run machines but not reshape the host.
	if code, _ := h.doAs(t, adminToken, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "op", "role": "operator", "password": "operator-pass",
	}); code != http.StatusCreated {
		t.Fatalf("create operator: want 201, got %d", code)
	}
	_, opLogin := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "op", "password": "operator-pass",
	})
	opToken, _ := opLogin["token"].(string)
	if code, _ := h.doAs(t, opToken, http.MethodPost, "/api/v1/networks", map[string]interface{}{
		"name": "x", "type": "nat", "subnet": "10.9.0.0/24",
	}); code != http.StatusForbidden {
		t.Fatalf("operator network write: want 403, got %d", code)
	}

	// The last administrator cannot be deleted or demoted.
	if code, _ := h.doAs(t, adminToken, http.MethodDelete, "/api/v1/users/root", nil); code != http.StatusConflict {
		t.Fatalf("delete the last admin: want 409, got %d", code)
	}
	if code, _ := h.doAs(t, adminToken, http.MethodPut, "/api/v1/users/root", map[string]interface{}{
		"role": "viewer",
	}); code != http.StatusConflict {
		t.Fatalf("demote the last admin: want 409, got %d", code)
	}

	// Logout invalidates the session.
	if code, _ := h.doAs(t, viewerToken, http.MethodPost, "/api/v1/auth/logout", nil); code != http.StatusNoContent {
		t.Fatalf("logout: want 204, got %d", code)
	}
	if code, _ := h.doAs(t, viewerToken, http.MethodGet, "/api/v1/vms", nil); code != http.StatusUnauthorized {
		t.Fatalf("after logout: want 401, got %d", code)
	}

	// The task log records who did what.
	if code, _ := h.doAs(t, adminToken, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "t1", "base_image": filepath.Join(h.dir, "base.qcow2"),
	}); code != http.StatusCreated {
		t.Fatalf("create template: want 201, got %d", code)
	}
	_, tasks := h.doAs(t, adminToken, http.MethodGet, "/api/v1/tasks", nil)
	list, _ := tasks["tasks"].([]interface{})
	if len(list) == 0 {
		t.Fatal("no tasks")
	}
	if actor := list[0].(map[string]interface{})["actor"]; actor != "root" {
		t.Fatalf("task actor = %v, want root", actor)
	}
}

func TestBackupAndRestore(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "bk-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	// A running VM must not be archived.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/bk-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/bk-vm/backup", nil); code != http.StatusConflict {
		t.Fatalf("backup of a running vm: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/bk-vm/shutdown", nil); code != http.StatusOK {
		t.Fatalf("shutdown: want 200, got %d", code)
	}

	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/bk-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d (%v)", code, archive)
	}
	file, _ := archive["file"].(string)
	if !strings.HasSuffix(file, ".tar") || archive["vm"] != "bk-vm" {
		t.Fatalf("unexpected archive: %v", archive)
	}
	if size, _ := archive["size_bytes"].(float64); size <= 0 {
		t.Fatalf("empty archive: %v", archive)
	}

	_, list := h.do(t, http.MethodGet, "/api/v1/backups", nil)
	backups, _ := list["backups"].([]interface{})
	if len(backups) != 1 {
		t.Fatalf("want one archive, got %v", list["backups"])
	}
	target, _ := list["target"].(map[string]interface{})
	if target == nil {
		t.Fatal("the list does not report where archives are written")
	}
	if target["writable"] != true {
		t.Fatalf("the backup target is not writable: %v", target)
	}
	if path, _ := target["path"].(string); !strings.Contains(path, "backups") {
		t.Fatalf("unexpected backup target path: %q", path)
	}

	// Restore under a new name.
	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "bk-restored",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}
	if restored["name"] != "bk-restored" || restored["state"] != "shutoff" {
		t.Fatalf("unexpected restored vm: %v", restored)
	}
	disk, _ := restored["disk_path"].(string)
	if _, err := os.Stat(disk); err != nil {
		t.Fatalf("the restored disk is missing: %v", err)
	}

	// The same name twice is a conflict, and the default name is derived.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "bk-restored",
	}); code != http.StatusConflict {
		t.Fatalf("restore onto an existing vm: want 409, got %d", code)
	}
	if code, auto := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", nil); code != http.StatusCreated {
		t.Fatalf("restore with a derived name: want 201, got %d (%v)", code, auto)
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/backups/"+file, nil); code != http.StatusNoContent {
		t.Fatalf("delete archive: want 204, got %d", code)
	}
	_, list = h.do(t, http.MethodGet, "/api/v1/backups", nil)
	if backups, _ := list["backups"].([]interface{}); len(backups) != 0 {
		t.Fatalf("the archive is still listed: %v", list["backups"])
	}

	// A name that is not a plain archive file is refused.
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/backups/..%2Fstate.json", nil); code != http.StatusBadRequest && code != http.StatusNotFound {
		t.Fatalf("traversal attempt: want 400/404, got %d", code)
	}
}

func TestBackupSchedules(t *testing.T) {
	h := newHarness(t, "")

	for _, name := range []string{"sched-a", "sched-b"} {
		if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
			"name": name, "template": "debian-12",
		}); code != http.StatusCreated {
			t.Fatalf("create %s: want 201, got %d", name, code)
		}
	}

	// Intervals shorter than an hour are refused: this is not a high-frequency
	// scheduler and pretending otherwise would surprise the operator.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"vms": []string{"*"}, "every": "5m", "keep": 1,
	}); code != http.StatusBadRequest {
		t.Fatalf("short interval: want 400, got %d", code)
	}

	code, created := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"name": "nightly", "vms": []string{"*"}, "every": "24h", "keep": 1,
	})
	if code != http.StatusCreated {
		t.Fatalf("create schedule: want 201, got %d (%v)", code, created)
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatal("schedule has no id")
	}

	code, run := h.do(t, http.MethodPost, "/api/v1/schedules/"+id+"/run", nil)
	if code != http.StatusOK {
		t.Fatalf("run: want 200, got %d (%v)", code, run)
	}
	if run["ran"] != float64(2) || run["failed"] != float64(0) {
		t.Fatalf("first run: %v", run)
	}

	_, list := h.do(t, http.MethodGet, "/api/v1/backups", nil)
	if backups, _ := list["backups"].([]interface{}); len(backups) != 2 {
		t.Fatalf("want two archives after the first run, got %v", len(backups))
	}

	// keep=1: a second run replaces nothing but retention trims to one per VM.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/schedules/"+id+"/run", nil); code != http.StatusOK {
		t.Fatalf("second run: want 200, got %d", code)
	}
	_, list = h.do(t, http.MethodGet, "/api/v1/backups", nil)
	backups, _ := list["backups"].([]interface{})
	if len(backups) != 2 {
		t.Fatalf("retention did not trim to one per vm: %d archives", len(backups))
	}

	// The schedule reports when it last ran.
	_, listed := h.do(t, http.MethodGet, "/api/v1/schedules", nil)
	schedules, _ := listed["schedules"].([]interface{})
	if len(schedules) != 1 {
		t.Fatalf("want one schedule, got %v", listed["schedules"])
	}
	if lastRun := schedules[0].(map[string]interface{})["last_run"]; lastRun == nil {
		t.Fatal("last_run was not recorded")
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/schedules/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("delete schedule: want 204, got %d", code)
	}
}

func TestCronSchedules(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "cron-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create vm: want 201, got %d", code)
	}

	// Exactly one of the two modes.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"vms": []string{"*"}, "every": "24h", "at": "03:00",
	}); code != http.StatusBadRequest {
		t.Fatalf("both modes: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"vms": []string{"*"}, "at": "25:99",
	}); code != http.StatusBadRequest {
		t.Fatalf("bad clock: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"vms": []string{"*"}, "every": "24h", "days": []string{"mon"},
	}); code != http.StatusBadRequest {
		t.Fatalf("days with an interval: want 400, got %d", code)
	}

	code, created := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"name": "nightly", "vms": []string{"*"}, "at": "03:00", "keep": 1,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, created)
	}
	nextRaw, _ := created["next_run"].(string)
	next, err := time.Parse(time.RFC3339, nextRaw)
	if err != nil {
		t.Fatalf("next_run %q: %v", nextRaw, err)
	}
	if next.Hour() != 3 || next.Minute() != 0 {
		t.Fatalf("next_run is not at 03:00: %s", next)
	}
	if !next.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("next_run is in the past: %s", next)
	}

	// A weekday filter lands on that weekday.
	code, mondays := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"name": "mondays", "vms": []string{"*"}, "at": "04:30", "days": []string{"mon"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create with days: want 201, got %d (%v)", code, mondays)
	}
	mondayNext, err := time.Parse(time.RFC3339, mondays["next_run"].(string))
	if err != nil {
		t.Fatalf("next_run: %v", err)
	}
	if mondayNext.Weekday() != time.Monday {
		t.Fatalf("next_run is %s, want Monday", mondayNext.Weekday())
	}

	// Running now moves the next run forward and records the result.
	id, _ := created["id"].(string)
	if code, run := h.do(t, http.MethodPost, "/api/v1/schedules/"+id+"/run", nil); code != http.StatusOK {
		t.Fatalf("run: want 200, got %d (%v)", code, run)
	}
	_, listed := h.do(t, http.MethodGet, "/api/v1/schedules", nil)
	for _, raw := range listed["schedules"].([]interface{}) {
		sch := raw.(map[string]interface{})
		if sch["id"] != id {
			continue
		}
		if sch["last_run"] == nil {
			t.Fatal("last_run was not recorded")
		}
		after, err := time.Parse(time.RFC3339, sch["next_run"].(string))
		if err != nil {
			t.Fatalf("next_run: %v", err)
		}
		if !after.After(next.Add(-time.Second)) {
			t.Fatalf("next_run did not move forward: %s -> %s", next, after)
		}
	}
}

func TestBackupVerify(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "vb-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/vb-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d (%v)", code, archive)
	}
	file, _ := archive["file"].(string)

	code, result := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/verify", nil)
	if code != http.StatusOK {
		t.Fatalf("verify: want 200, got %d (%v)", code, result)
	}
	if result["ok"] != true {
		t.Fatalf("a fresh archive must verify, got %v", result)
	}

	// The result is remembered and reported with the archive.
	_, list := h.do(t, http.MethodGet, "/api/v1/backups", nil)
	for _, raw := range list["backups"].([]interface{}) {
		b := raw.(map[string]interface{})
		if b["file"] != file {
			continue
		}
		if b["verify_ok"] != true || b["verified_at"] == nil {
			t.Fatalf("verification was not recorded: %v", b)
		}
	}

	// The throwaway machine used for the test must not survive.
	_, vms := h.do(t, http.MethodGet, "/api/v1/vms", nil)
	for _, raw := range vms["vms"].([]interface{}) {
		if name, _ := raw.(map[string]interface{})["name"].(string); strings.HasPrefix(name, "verify-") {
			t.Fatalf("the verification vm was left behind: %s", name)
		}
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/backups/missing-20260101-000000.000000.tar/verify", nil); code != http.StatusNotFound {
		t.Fatalf("verify of a missing archive: want 404, got %d", code)
	}

	// A schedule can verify what it produced.
	code, sch := h.do(t, http.MethodPost, "/api/v1/schedules", map[string]interface{}{
		"name": "verified", "vms": []string{"vb-vm"}, "every": "24h", "keep": 1, "verify": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create schedule: want 201, got %d (%v)", code, sch)
	}
	id, _ := sch["id"].(string)
	if code, run := h.do(t, http.MethodPost, "/api/v1/schedules/"+id+"/run", nil); code != http.StatusOK {
		t.Fatalf("run: want 200, got %d (%v)", code, run)
	}
	_, listed := h.do(t, http.MethodGet, "/api/v1/schedules", nil)
	for _, raw := range listed["schedules"].([]interface{}) {
		s := raw.(map[string]interface{})
		if s["id"] != id {
			continue
		}
		result, _ := s["last_result"].(string)
		if !strings.Contains(result, "проверено: 1") {
			t.Fatalf("the schedule did not verify its archive: %q", result)
		}
	}
}

func TestLDAPLogin(t *testing.T) {
	directory := auth.NewLDAP(auth.LDAPConfig{
		URL:         "ldaps://dc1.example.ru",
		BaseDN:      "dc=example,dc=ru",
		AdminGroup:  "CN=atom-virt-admins,OU=Groups,DC=example,DC=ru",
		DefaultRole: auth.RoleViewer,
	}, &ldapTestRunner{password: "user-secret"})

	h := newHarnessOpts(t, "", directory, nil)

	// A configured directory alone closes the API.
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous access with a directory: want 401, got %d", code)
	}

	code, login := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "i.petrov", "password": "user-secret",
	})
	if code != http.StatusOK {
		t.Fatalf("directory login: want 200, got %d (%v)", code, login)
	}
	user, _ := login["user"].(map[string]interface{})
	if user["role"] != "admin" {
		t.Fatalf("role = %v, want admin from the group", user["role"])
	}
	token, _ := login["token"].(string)
	if code, _ := h.doAs(t, token, http.MethodGet, "/api/v1/vms", nil); code != http.StatusOK {
		t.Fatalf("authenticated read: want 200, got %d", code)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "i.petrov", "password": "wrong",
	}); code != http.StatusUnauthorized {
		t.Fatalf("wrong directory password: want 401, got %d", code)
	}
}

func TestFirmwareTemplates(t *testing.T) {
	h := newHarness(t, "")
	base := filepath.Join(h.dir, "base.qcow2")

	// Secure Boot without EFI is rejected instead of silently downgraded.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "bad", "base_image": base, "firmware": "bios", "secure_boot": true,
	}); code != http.StatusBadRequest {
		t.Fatalf("secure boot on BIOS: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "weird", "base_image": base, "firmware": "coreboot",
	}); code != http.StatusBadRequest {
		t.Fatalf("unknown firmware: want 400, got %d", code)
	}

	code, tpl := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "efi-tpl", "base_image": base, "firmware": "efi", "secure_boot": true, "tpm": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create template: want 201, got %d (%v)", code, tpl)
	}
	if tpl["firmware"] != "efi" || tpl["secure_boot"] != true || tpl["tpm"] != true {
		t.Fatalf("unexpected template: %v", tpl)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "efi-vm", "template": "efi-tpl",
	})
	if code != http.StatusCreated {
		t.Fatalf("create vm: want 201, got %d (%v)", code, vm)
	}
	if vm["firmware"] != "efi" || vm["secure_boot"] != true || vm["tpm"] != true {
		t.Fatalf("the firmware settings did not reach the vm: %v", vm)
	}

	// A template created the old way still yields a BIOS machine.
	code, plain := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "plain-vm", "template": "debian-12",
	})
	if code != http.StatusCreated {
		t.Fatalf("create plain vm: want 201, got %d", code)
	}
	if plain["firmware"] != "bios" {
		t.Fatalf("the default firmware is %v, want bios", plain["firmware"])
	}
}

func TestPerformanceTemplates(t *testing.T) {
	h := newHarness(t, "")
	base := filepath.Join(h.dir, "base.qcow2")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "bad-pin", "base_image": base, "pin_cpus": "5-2",
	}); code != http.StatusBadRequest {
		t.Fatalf("reversed cpu range: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "odd-huge", "base_image": base, "hugepages": true, "memory_mib": 1001,
	}); code != http.StatusBadRequest {
		t.Fatalf("odd memory with hugepages: want 400, got %d", code)
	}

	code, tpl := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "perf", "base_image": base,
		"memory_mib": 2048, "pin_cpus": "2-5", "hugepages": true, "numa_node": "0",
	})
	if code != http.StatusCreated {
		t.Fatalf("create template: want 201, got %d (%v)", code, tpl)
	}
	if tpl["pin_cpus"] != "2-5" || tpl["hugepages"] != true || tpl["numa_node"] != "0" {
		t.Fatalf("unexpected template: %v", tpl)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "perf-vm", "template": "perf",
	})
	if code != http.StatusCreated {
		t.Fatalf("create vm: want 201, got %d (%v)", code, vm)
	}
	if vm["pin_cpus"] != "2-5" || vm["hugepages"] != true || vm["numa_node"] != "0" {
		t.Fatalf("performance settings did not reach the vm: %v", vm)
	}
}

// TestRestoreNeverClobbers covers the two ways a restore could destroy data:
// a domain that exists in libvirt but not in state.json, and a disk file that
// exists with no domain at all.
func TestRestoreNeverClobbers(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	disks := filepath.Join(h.dir, "disks")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "src-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/src-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	// A domain defined outside the panel: metadata knows nothing about it.
	orphanDisk := filepath.Join(disks, "orphan.qcow2")
	if _, err := h.hv.Create(ctx, virt.Spec{
		Name: "orphan", MemoryMiB: 512, VCPUs: 1,
		DiskPath: orphanDisk, DiskFormat: "qcow2", Network: "default",
	}); err != nil {
		t.Fatalf("create orphan domain: %v", err)
	}
	// The fake backend writes its own content on create; put a marker there so
	// an overwrite is visible.
	if err := os.WriteFile(orphanDisk, []byte("ORIGINAL-DISK"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "orphan",
	})
	if code != http.StatusConflict {
		t.Fatalf("restore over a libvirt domain: want 409, got %d (%v)", code, body)
	}
	if got, err := os.ReadFile(orphanDisk); err != nil || string(got) != "ORIGINAL-DISK" {
		t.Fatalf("the orphan disk was touched: %q err=%v", got, err)
	}

	// A stray disk file with no domain and no metadata.
	stray := filepath.Join(disks, "stray.qcow2")
	if err := os.WriteFile(stray, []byte("STRAY-DISK"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _ = h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "stray",
	})
	if code != http.StatusConflict {
		t.Fatalf("restore over an existing file: want 409, got %d", code)
	}
	if got, err := os.ReadFile(stray); err != nil || string(got) != "STRAY-DISK" {
		t.Fatalf("the stray disk was touched: %q err=%v", got, err)
	}

	// The happy path still works and leaves no temporary files behind.
	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "restored-vm",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}
	if _, err := os.Stat(filepath.Join(disks, "restored-vm.qcow2")); err != nil {
		t.Fatalf("the restored disk is missing: %v", err)
	}
	entries, err := os.ReadDir(disks)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".restore-") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}

// TestConsoleNeedsCapability pins the rule that looking is not driving: a
// viewer can read the inventory but must not open the VNC console.
func TestConsoleNeedsCapability(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "cx-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create vm: want 201, got %d", code)
	}

	// The first account can be created while authentication is still off; after
	// that everything needs a token.
	if code, body := h.do(t, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "root", "role": "admin", "password": "admin-pass123",
	}); code != http.StatusCreated {
		t.Fatalf("create admin: want 201, got %d (%v)", code, body)
	}

	login := func(name, password string) string {
		code, body := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
			"username": name, "password": password,
		})
		if code != http.StatusOK {
			t.Fatalf("login %s: want 200, got %d (%v)", name, code, body)
		}
		token, _ := body["token"].(string)
		return token
	}

	admin := login("root", "admin-pass123")
	for _, u := range []map[string]interface{}{
		{"name": "looker", "role": "viewer", "password": "viewer-pass1"},
		{"name": "oper", "role": "operator", "password": "operator-pass1"},
	} {
		if code, body := h.doAs(t, admin, http.MethodPost, "/api/v1/users", u); code != http.StatusCreated {
			t.Fatalf("create %v: want 201, got %d (%v)", u["name"], code, body)
		}
	}

	viewer := login("looker", "viewer-pass1")
	if code, _ := h.doAs(t, viewer, http.MethodGet, "/api/v1/vms", nil); code != http.StatusOK {
		t.Fatalf("viewer must read the inventory: got %d", code)
	}
	if code, _ := h.doAs(t, viewer, http.MethodGet, "/api/v1/vms/cx-vm/console", nil); code != http.StatusForbidden {
		t.Fatalf("viewer opening a console: want 403, got %d", code)
	}
	if code, _ := h.doAs(t, viewer, http.MethodGet, "/api/v1/vms/cx-vm/console/ws", nil); code != http.StatusForbidden {
		t.Fatalf("viewer opening the console websocket: want 403, got %d", code)
	}

	operator := login("oper", "operator-pass1")
	// The machine is shut off, so the handler answers with a conflict; what
	// matters is that the operator got past the permission check.
	if code, _ := h.doAs(t, operator, http.MethodGet, "/api/v1/vms/cx-vm/console", nil); code == http.StatusForbidden {
		t.Fatalf("operator must be allowed to open a console")
	}
}

// TestRestoreKeepsFirmware guards the case where a backup of a UEFI machine
// came back as a BIOS machine: the disk then simply does not boot.
func TestRestoreKeepsFirmware(t *testing.T) {
	h := newHarness(t, "")
	base := filepath.Join(h.dir, "base.qcow2")

	if code, body := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "uefi-tpl", "base_image": base,
		"firmware": "efi", "secure_boot": true, "tpm": true, "memory_mib": 1024,
	}); code != http.StatusCreated {
		t.Fatalf("template: want 201, got %d (%v)", code, body)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "uefi-src", "template": "uefi-tpl",
	}); code != http.StatusCreated {
		t.Fatalf("vm: want 201, got %d", code)
	}

	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/uefi-src/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "uefi-copy",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}
	if restored["firmware"] != "efi" || restored["secure_boot"] != true || restored["tpm"] != true {
		t.Fatalf("firmware settings were lost in the round trip: %v", restored)
	}
}

// TestDatastoreRequireMount covers the silent data-loss path: an NFS or SAN
// mount disappears, the directory stays, and images would be written to the
// local disk. On this test host nothing is mounted at the new path, which is
// exactly the situation the flag exists for.
func TestDatastoreRequireMount(t *testing.T) {
	h := newHarness(t, "")
	path := filepath.Join(h.dir, "san")

	code, body := h.do(t, http.MethodPost, "/api/v1/datastores", map[string]interface{}{
		"name": "san", "kind": "dir", "path": path, "require_mount": true,
	})
	if code == http.StatusCreated {
		t.Fatalf("an unmounted target must be refused: %v", body)
	}

	// Without the flag a plain directory is still a valid datastore.
	if code, body := h.do(t, http.MethodPost, "/api/v1/datastores", map[string]interface{}{
		"name": "plain", "kind": "dir", "path": filepath.Join(h.dir, "plain"),
	}); code != http.StatusCreated {
		t.Fatalf("plain directory datastore: want 201, got %d (%v)", code, body)
	}
}

func TestAlertsEndpoint(t *testing.T) {
	h := newHarness(t, "")

	code, body := h.do(t, http.MethodGet, "/api/v1/alerts", nil)
	if code != http.StatusOK {
		t.Fatalf("alerts: want 200, got %d", code)
	}
	if _, ok := body["alerts"]; !ok {
		t.Fatalf("the response has no alerts list: %v", body)
	}
}

// TestUpdateVMConfig covers the daily operation an ESXi analog cannot live
// without: change CPU and memory, add a data disk and a second network card,
// attach and detach an ISO - all on a stopped machine.
func TestUpdateVMConfig(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "cfg-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create vm: want 201, got %d", code)
	}

	code, vm := h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{
		"memory_mib": 2048, "vcpus": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("update: want 200, got %d (%v)", code, vm)
	}
	if vm["memory_mib"] != float64(2048) || vm["vcpus"] != float64(4) {
		t.Fatalf("cpu/memory were not applied: %v", vm)
	}

	// A data disk with a generated name plus a second NIC.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{
		"memory_mib":       2048,
		"vcpus":            4,
		"extra_disks":      []map[string]interface{}{{"size_gib": 5}},
		"extra_interfaces": []map[string]interface{}{{"network": "default"}},
	})
	if code != http.StatusOK {
		t.Fatalf("add devices: want 200, got %d (%v)", code, vm)
	}
	if disks, _ := vm["disks"].([]interface{}); len(disks) != 2 {
		t.Fatalf("expected two disks, got %v", vm["disks"])
	}
	if nics, _ := vm["interfaces"].([]interface{}); len(nics) != 2 {
		t.Fatalf("expected two interfaces, got %v", vm["interfaces"])
	}

	// Changing only memory must not detach the disk and the card added above:
	// an absent list means "keep what is there", not "remove everything".
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{
		"memory_mib": 3072,
	})
	if code != http.StatusOK {
		t.Fatalf("memory-only update: want 200, got %d (%v)", code, vm)
	}
	if disks, _ := vm["disks"].([]interface{}); len(disks) != 2 {
		t.Fatalf("the data disk was dropped by a memory change: %v", vm["disks"])
	}
	if nics, _ := vm["interfaces"].([]interface{}); len(nics) != 2 {
		t.Fatalf("the extra card was dropped by a memory change: %v", vm["interfaces"])
	}

	// A missing ISO is refused instead of silently attached.
	if code, _ := h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{
		"iso": "/nonexistent/install.iso",
	}); code != http.StatusBadRequest {
		t.Fatalf("missing iso: want 400, got %d", code)
	}

	// A real ISO attaches and can be detached again.
	iso := filepath.Join(h.dir, "install.iso")
	if err := os.WriteFile(iso, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{"iso": iso})
	if code != http.StatusOK || vm["iso"] != iso {
		t.Fatalf("iso attach: want 200 with iso set, got %d (%v)", code, vm)
	}
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{"iso": ""})
	if code != http.StatusOK {
		t.Fatalf("iso detach: got %d (%v)", code, vm)
	}
	// The field is omitted when empty, so absence is the detached state.
	if got, ok := vm["iso"]; ok && got != "" {
		t.Fatalf("iso was not detached: %v", got)
	}

	// Hardware of a running machine is not changed behind its back.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/cfg-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPut, "/api/v1/vms/cfg-vm", map[string]interface{}{
		"vcpus": 8,
	}); code != http.StatusConflict {
		t.Fatalf("update while running: want 409, got %d", code)
	}
}

// TestUpdateCheck covers the "is there a newer release" question the panel
// asks on every load. The release feed is a local server, so the test never
// touches GitHub.
func TestUpdateCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"tag_name":"v9.9.9",
			"html_url":"https://example/rel",
			"body":"release notes",
			"published_at":"2026-11-28T10:00:00Z",
			"assets":[{"name":"atom-virt_9.9.9_amd64.deb","browser_download_url":"http://x/deb","size":123}]
		}`)
	}))
	defer srv.Close()

	client := update.New("owner/repo")
	client.BaseURL = srv.URL
	client.HTTP = srv.Client()

	h := newHarnessOpts(t, "", nil, client)

	code, body := h.do(t, http.MethodGet, "/api/v1/update", nil)
	if code != http.StatusOK {
		t.Fatalf("update check: want 200, got %d", code)
	}
	if body["available"] != true {
		t.Fatalf("a newer tag must be reported as available: %v", body)
	}
	if body["latest"] != "9.9.9" {
		t.Fatalf("latest = %v", body["latest"])
	}
	if body["asset"] != "atom-virt_9.9.9_amd64.deb" {
		t.Fatalf("asset = %v", body["asset"])
	}
}

// TestAutostartAndGuestShutdown covers the reboot story: the policy is stored,
// libvirt's own flag is switched off, the machines start in the configured
// order and are asked to power off when the host goes down.
func TestAutostartAndGuestShutdown(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()

	for _, name := range []string{"order-a", "order-b", "manual"} {
		if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
			"name": name, "template": "debian-12",
		}); code != http.StatusCreated {
			t.Fatalf("create %s: want 201, got %d", name, code)
		}
	}

	// b starts before a; manual has no autostart at all.
	for _, p := range []map[string]interface{}{
		{"name": "order-a", "body": map[string]interface{}{"enabled": true, "order": 20}},
		{"name": "order-b", "body": map[string]interface{}{"enabled": true, "order": 10, "delay_seconds": 0}},
	} {
		code, vm := h.do(t, http.MethodPost, "/api/v1/vms/"+p["name"].(string)+"/autostart", p["body"])
		if code != http.StatusOK {
			t.Fatalf("autostart %v: want 200, got %d (%v)", p["name"], code, vm)
		}
		if vm["autostart"] != true {
			t.Fatalf("policy not stored: %v", vm)
		}
	}

	// libvirt must not start the same machine again on its own.
	d, err := h.hv.Get(ctx, "order-a")
	if err != nil {
		t.Fatal(err)
	}
	if d.Autostart {
		t.Fatal("libvirt autostart must be off when the panel owns the boot order")
	}

	h.api.RunBootSequence(ctx)
	for _, name := range []string{"order-a", "order-b"} {
		d, err := h.hv.Get(ctx, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d.State != virt.StateRunning {
			t.Fatalf("%s did not start: %s", name, d.State)
		}
	}
	if d, _ := h.hv.Get(ctx, "manual"); d.State == virt.StateRunning {
		t.Fatal("a machine without the policy must not be started")
	}

	h.api.ShutdownGuests(ctx)
	for _, name := range []string{"order-a", "order-b"} {
		d, err := h.hv.Get(ctx, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d.State != virt.StateShutoff {
			t.Fatalf("%s was not shut down: %s", name, d.State)
		}
	}
}

// TestAutostartValidation checks the bounds of the policy fields.
func TestAutostartValidation(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "pol-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/pol-vm/autostart", map[string]interface{}{
		"enabled": true, "delay_seconds": 7200,
	}); code != http.StatusBadRequest {
		t.Fatalf("huge delay: want 400, got %d", code)
	}
}

// TestImportVMDK covers the VMware migration path: an existing disk becomes a
// machine without the panel ever overwriting anything.
func TestImportVMDK(t *testing.T) {
	h := newHarness(t, "")
	src := filepath.Join(h.dir, "legacy-server.vmdk")
	if err := os.WriteFile(src, []byte("vmdk-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms/import", map[string]interface{}{
		"name": "legacy", "source": src, "memory_mib": 4096, "vcpus": 4,
	})
	if code != http.StatusCreated {
		t.Fatalf("import: want 201, got %d (%v)", code, vm)
	}
	if vm["name"] != "legacy" || vm["memory_mib"] != float64(4096) {
		t.Fatalf("unexpected vm: %v", vm)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "disks", "legacy.qcow2")); err != nil {
		t.Fatalf("the converted disk is missing: %v", err)
	}

	// The same name twice must not touch the existing machine.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/import", map[string]interface{}{
		"name": "legacy", "source": src,
	}); code != http.StatusConflict {
		t.Fatalf("duplicate import: want 409, got %d", code)
	}

	// An unrelated file is not a disk image.
	txt := filepath.Join(h.dir, "notes.txt")
	if err := os.WriteFile(txt, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/import", map[string]interface{}{
		"name": "other", "source": txt,
	}); code != http.StatusBadRequest {
		t.Fatalf("unsupported format: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/import", map[string]interface{}{
		"name": "ghost", "source": filepath.Join(h.dir, "nope.vmdk"),
	}); code != http.StatusBadRequest {
		t.Fatalf("missing source: want 400, got %d", code)
	}
}

// TestImportWithVerification boots the imported machine once in isolation and
// leaves it shut off with the real network attached.
func TestImportWithVerification(t *testing.T) {
	h := newHarness(t, "")
	src := filepath.Join(h.dir, "appliance.vmdk")
	if err := os.WriteFile(src, []byte("vmdk"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms/import", map[string]interface{}{
		"name": "checked", "source": src, "verify": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("import with verify: want 201, got %d (%v)", code, vm)
	}
	if vm["state"] != "shutoff" {
		t.Fatalf("the machine must be left shut off after verification: %v", vm["state"])
	}
	d, err := h.hv.Get(context.Background(), "checked")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Interfaces) != 1 {
		t.Fatalf("the real network card was not attached back: %v", d.Interfaces)
	}
}

func TestResizeDisk(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "grow-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	code, body := h.do(t, http.MethodPost, "/api/v1/vms/grow-vm/resize", map[string]interface{}{
		"size_gib": 40,
	})
	if code != http.StatusOK {
		t.Fatalf("resize: want 200, got %d (%v)", code, body)
	}

	// Growing a running machine's disk is not something we do behind its back.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/grow-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/grow-vm/resize", map[string]interface{}{
		"size_gib": 60,
	}); code != http.StatusConflict {
		t.Fatalf("resize while running: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/grow-vm/resize", map[string]interface{}{
		"size_gib": 0,
	}); code != http.StatusConflict && code != http.StatusBadRequest {
		t.Fatalf("bad size: got %d", code)
	}
}

// TestBackupKeepsAllDisksAndNICs covers the archive shape: every disk and every
// network card, not just the first of each.
func TestBackupKeepsAllDisksAndNICs(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "multi-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	if code, body := h.do(t, http.MethodPut, "/api/v1/vms/multi-vm", map[string]interface{}{
		"extra_disks":      []map[string]interface{}{{"size_gib": 2}},
		"extra_interfaces": []map[string]interface{}{{"network": "default"}},
	}); code != http.StatusOK {
		t.Fatalf("add devices: want 200, got %d (%v)", code, body)
	}

	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/multi-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "multi-copy",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}
	view := restored
	if inner, ok := restored["vm"].(map[string]interface{}); ok {
		view = inner
	}
	if disks, _ := view["disks"].([]interface{}); len(disks) != 2 {
		t.Fatalf("both disks must come back, got %v", view["disks"])
	}
	if nics, _ := view["interfaces"].([]interface{}); len(nics) != 2 {
		t.Fatalf("both network cards must come back, got %v", view["interfaces"])
	}
	for _, name := range []string{"multi-copy.qcow2", "multi-copy-data1.qcow2"} {
		if _, err := os.Stat(filepath.Join(h.dir, "disks", name)); err != nil {
			t.Fatalf("%s is missing: %v", name, err)
		}
	}
}

// TestMaintenanceMode covers the hour when the host is being worked on: no new
// starts, and the mode survives a restart because it lives in the metadata.
func TestMaintenanceMode(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "maint-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	code, body := h.do(t, http.MethodPost, "/api/v1/host/maintenance", map[string]interface{}{
		"enabled": true, "reason": "замена памяти",
	})
	if code != http.StatusOK {
		t.Fatalf("enable maintenance: want 200, got %d (%v)", code, body)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/maint-vm/start", nil); code != http.StatusConflict {
		t.Fatalf("start during maintenance: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "blocked-vm", "template": "debian-12",
	}); code != http.StatusConflict {
		t.Fatalf("create during maintenance: want 409, got %d", code)
	}

	_, status := h.do(t, http.MethodGet, "/api/v1/host/maintenance", nil)
	if status["enabled"] != true || status["reason"] != "замена памяти" {
		t.Fatalf("maintenance state: %v", status)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/host/maintenance", map[string]interface{}{
		"enabled": false,
	}); code != http.StatusOK {
		t.Fatalf("disable: want 200, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/maint-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start after maintenance: want 200, got %d", code)
	}
}

// TestPermissionsSplit pins the delegated roles: power but not delete, and no
// storage operations.
func TestPermissionsSplit(t *testing.T) {
	h := newHarness(t, "")

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "perm-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	if code, body := h.do(t, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "root2", "role": "admin", "password": "admin-pass123",
	}); code != http.StatusCreated {
		t.Fatalf("admin: want 201, got %d (%v)", code, body)
	}
	login := func(name, password string) string {
		_, body := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
			"username": name, "password": password,
		})
		token, _ := body["token"].(string)
		return token
	}
	admin := login("root2", "admin-pass123")
	for _, u := range []map[string]interface{}{
		{"name": "oper2", "role": "operator", "password": "operator-pass1"},
		{"name": "view2", "role": "viewer", "password": "viewer-pass1"},
	} {
		if code, body := h.doAs(t, admin, http.MethodPost, "/api/v1/users", u); code != http.StatusCreated {
			t.Fatalf("create %v: want 201, got %d (%v)", u["name"], code, body)
		}
	}
	oper := login("oper2", "operator-pass1")
	viewer := login("view2", "viewer-pass1")

	// Power is delegated.
	if code, _ := h.doAs(t, oper, http.MethodPost, "/api/v1/vms/perm-vm/start", nil); code != http.StatusOK {
		t.Fatalf("operator start: want 200, got %d", code)
	}
	// Deleting is not.
	if code, _ := h.doAs(t, oper, http.MethodDelete, "/api/v1/vms/perm-vm", nil); code != http.StatusForbidden {
		t.Fatalf("operator delete: want 403, got %d", code)
	}
	// Storage operations are not, but reading them is.
	if code, _ := h.doAs(t, oper, http.MethodGet, "/api/v1/datastores", nil); code != http.StatusOK {
		t.Fatalf("operator read datastores: want 200, got %d", code)
	}
	if code, _ := h.doAs(t, oper, http.MethodPost, "/api/v1/backups/whatever.tar/restore", nil); code != http.StatusForbidden {
		t.Fatalf("operator restore: want 403, got %d", code)
	}
	// A viewer cannot even power a machine on.
	if code, _ := h.doAs(t, viewer, http.MethodPost, "/api/v1/vms/perm-vm/reboot", nil); code != http.StatusForbidden {
		t.Fatalf("viewer reboot: want 403, got %d", code)
	}
}

// TestAsyncBackup runs the same handler as a background job and follows it
// through the task journal.
func TestAsyncBackup(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "async-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	code, body := h.do(t, http.MethodPost, "/api/v1/vms/async-vm/backup?async=1", nil)
	if code != http.StatusAccepted {
		t.Fatalf("async backup: want 202, got %d (%v)", code, body)
	}
	task, _ := body["task"].(map[string]interface{})
	id, _ := task["id"].(string)
	if id == "" {
		t.Fatalf("no task id in %v", body)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, got := h.do(t, http.MethodGet, "/api/v1/tasks/"+id, nil)
		state, _ := got["state"].(string)
		if state == "done" {
			// Let the worker finish its final write before the temp directory
			// disappears with the test.
			h.api.WaitJobs(5 * time.Second)
			return
		}
		if state == "failed" || state == "interrupted" {
			t.Fatalf("job ended as %s: %v", state, got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the background job did not finish in time")
}

func TestTaskCancelUnknown(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/tasks/does-not-exist/cancel", nil); code != http.StatusConflict {
		t.Fatalf("cancel of an unknown task: want 409, got %d", code)
	}
	if code, _ := h.do(t, http.MethodGet, "/api/v1/tasks/does-not-exist", nil); code != http.StatusNotFound {
		t.Fatalf("unknown task: want 404, got %d", code)
	}
}

// TestRestoreKeepsBridge pins the topology: a machine attached to a host bridge
// must come back on that bridge, not on the default libvirt network.
func TestRestoreKeepsBridge(t *testing.T) {
	h := newHarness(t, "")
	if code, body := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "br-vm", "template": "debian-12", "bridge": "br0",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, body)
	}
	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/br-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "br-copy",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}
	view := restored
	if inner, ok := restored["vm"].(map[string]interface{}); ok {
		view = inner
	}
	nics, _ := view["interfaces"].([]interface{})
	if len(nics) != 1 {
		t.Fatalf("expected one NIC, got %v", view["interfaces"])
	}
	nic := nics[0].(map[string]interface{})
	if nic["bridge"] != "br0" {
		t.Fatalf("the bridge was lost in the round trip: %v", nic)
	}
	if network, _ := nic["network"].(string); network != "" {
		t.Fatalf("the machine came back on network %q instead of the bridge", network)
	}
}

// TestPCIPassthrough covers handing a host device to a guest: the address is
// validated, it reaches the domain, and the same device cannot be given twice.
func TestPCIPassthrough(t *testing.T) {
	h := newHarness(t, "")

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "gpu-vm", "template": "debian-12",
		"pci": []string{"0000:01:00.0"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create with passthrough: want 201, got %d (%v)", code, vm)
	}
	devices, _ := vm["hostdevices"].([]interface{})
	if len(devices) != 1 || devices[0] != "0000:01:00.0" {
		t.Fatalf("passthrough did not reach the domain: %v", vm["hostdevices"])
	}

	// A malformed address is refused before anything is created.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "bad-pci", "template": "debian-12", "pci": []string{"nonsense"},
	}); code != http.StatusBadRequest {
		t.Fatalf("bad address: want 400, got %d", code)
	}

	// The same device cannot live in two guests.
	if code, body := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "second-vm", "template": "debian-12", "pci": []string{"0000:01:00.0"},
	}); code != http.StatusConflict {
		t.Fatalf("device already in use: want 409, got %d (%v)", code, body)
	}

	// Detaching: an explicit empty list removes the device.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/gpu-vm", map[string]interface{}{
		"pci": []string{},
	})
	if code != http.StatusOK {
		t.Fatalf("detach: want 200, got %d (%v)", code, vm)
	}
	// The field is omitted when empty, so absence is the detached state.
	if devices, ok := vm["hostdevices"].([]interface{}); ok && len(devices) != 0 {
		t.Fatalf("the device was not detached: %v", devices)
	}
}

func TestHostPCIEndpoint(t *testing.T) {
	h := newHarness(t, "")
	code, body := h.do(t, http.MethodGet, "/api/v1/host/pci", nil)
	if code != http.StatusOK {
		t.Fatalf("pci inventory: want 200, got %d", code)
	}
	if _, ok := body["devices"]; !ok {
		t.Fatalf("no devices key: %v", body)
	}
}

// TestHotplug covers growing a running machine: only upwards, only within the
// headroom declared at creation.
func TestHotplug(t *testing.T) {
	h := newHarness(t, "")
	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "hot-vm", "template": "debian-12",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	// The template is 1024 MiB / 2 vCPU, so the headroom is 2048 MiB / 4 vCPU.
	if vm["max_vcpus"] != float64(4) || vm["max_memory_mib"] != float64(2048) {
		t.Fatalf("unexpected headroom: %v", vm)
	}

	// A stopped machine is changed through PUT, not here.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/hotplug", map[string]interface{}{
		"vcpus": 3,
	}); code != http.StatusConflict {
		t.Fatalf("hotplug of a stopped machine: want 409, got %d", code)
	}

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}
	code, result := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/hotplug", map[string]interface{}{
		"vcpus": 4, "memory_mib": 2048,
	})
	if code != http.StatusOK {
		t.Fatalf("hotplug: want 200, got %d (%v)", code, result)
	}
	view := result["vm"].(map[string]interface{})
	if view["vcpus"] != float64(4) || view["memory_mib"] != float64(2048) {
		t.Fatalf("the machine did not grow: %v", view)
	}

	// Beyond the ceiling, or downwards, is refused with a reason.
	if code, body := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/hotplug", map[string]interface{}{
		"vcpus": 8,
	}); code != http.StatusBadRequest {
		t.Fatalf("above the ceiling: want 400, got %d (%v)", code, body)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/hotplug", map[string]interface{}{
		"vcpus": 1,
	}); code != http.StatusBadRequest {
		t.Fatalf("shrinking vCPU: want 400, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/hot-vm/hotplug", map[string]interface{}{
		"memory_mib": 512,
	}); code != http.StatusBadRequest {
		t.Fatalf("shrinking memory: want 400, got %d", code)
	}
}

// TestSocketTickets covers the security reason tickets exist: the token must
// never travel in a URL, and a ticket must work exactly once.
func TestSocketTickets(t *testing.T) {
	const token = "static-token-for-tickets"
	h := newHarness(t, token)

	// The old way - a token in the query - is gone.
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms?token="+token, nil); code != http.StatusUnauthorized {
		t.Fatalf("token in query: want 401, got %d", code)
	}

	code, body := h.doAs(t, token, http.MethodPost, "/api/v1/auth/ticket", nil)
	if code != http.StatusOK {
		t.Fatalf("issue ticket: want 200, got %d (%v)", code, body)
	}
	ticket, _ := body["ticket"].(string)
	if ticket == "" {
		t.Fatalf("no ticket in %v", body)
	}

	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms?ticket="+ticket, nil); code != http.StatusOK {
		t.Fatalf("first use of a ticket: want 200, got %d", code)
	}
	// A leaked ticket is worthless after one use.
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms?ticket="+ticket, nil); code != http.StatusUnauthorized {
		t.Fatalf("second use of a ticket: want 401, got %d", code)
	}
}

// TestTicketExpires checks the lifetime: a ticket left in a log is useless
// after the window.
func TestTicketExpires(t *testing.T) {
	const token = "static-token-expiry"
	h := newHarnessOpts(t, token, nil, nil, withTicketTTL(time.Millisecond))

	_, body := h.doAs(t, token, http.MethodPost, "/api/v1/auth/ticket", nil)
	ticket, _ := body["ticket"].(string)
	if ticket == "" {
		t.Fatalf("no ticket in %v", body)
	}
	time.Sleep(5 * time.Millisecond)
	if code, _ := h.do(t, http.MethodGet, "/api/v1/vms?ticket="+ticket, nil); code != http.StatusUnauthorized {
		t.Fatalf("expired ticket: want 401, got %d", code)
	}
}

// TestUpdateApplyIsRefusedFromThePanel pins the deliberate limit: a process
// cannot verify the version that replaces it, so the checked path is the CLI.
func TestUpdateApplyIsRefusedFromThePanel(t *testing.T) {
	client := update.New("owner/repo")
	client.BaseURL = "http://127.0.0.1:1" // never reached: the answer comes first
	h := newHarnessOpts(t, "", nil, client)

	code, body := h.do(t, http.MethodPost, "/api/v1/update", nil)
	if code != http.StatusConflict {
		t.Fatalf("panel-side install: want 409, got %d (%v)", code, body)
	}
}

// TestBackupKeepsUEFIAndTPMState is the BitLocker scenario: the machine's own
// UEFI variables and vTPM state must come back byte for byte, without a
// privileged helper.
func TestBackupKeepsUEFIAndTPMState(t *testing.T) {
	h := newHarness(t, "")

	base := filepath.Join(h.dir, "base.qcow2")
	if err := os.WriteFile(base, []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "efi-tpl", "base_image": base, "firmware": "efi", "secure_boot": true, "tpm": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("template: want 201, got %d", code)
	}
	if code, body := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "win-vm", "template": "efi-tpl",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, body)
	}

	// Simulate the firmware and swtpm writing their state.
	nvram := filepath.Join(h.dir, "vmstate", "win-vm", "nvram.fd")
	if err := os.MkdirAll(filepath.Dir(nvram), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nvram, []byte("efi-variables-before-backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpmDir := filepath.Join(h.dir, "vmstate", "win-vm", "tpm")
	if err := os.MkdirAll(tpmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tpmDir, "tpm2-00.permall"), []byte("tpm-state"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/win-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	code, restored := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore", map[string]interface{}{
		"name": "win-copy",
	})
	if code != http.StatusCreated {
		t.Fatalf("restore: want 201, got %d (%v)", code, restored)
	}

	raw, err := os.ReadFile(filepath.Join(h.dir, "vmstate", "win-copy", "nvram.fd"))
	if err != nil {
		t.Fatalf("the restored machine has no NVRAM: %v", err)
	}
	if string(raw) != "efi-variables-before-backup" {
		t.Fatalf("NVRAM came back changed: %q", raw)
	}
	tpmRaw, err := os.ReadFile(filepath.Join(h.dir, "vmstate", "win-copy", "tpm", "tpm2-00.permall"))
	if err != nil {
		t.Fatalf("the restored machine has no vTPM state: %v", err)
	}
	if string(tpmRaw) != "tpm-state" {
		t.Fatalf("vTPM state came back changed: %q", tpmRaw)
	}
}

// TestRunStrategy covers the vocabulary and the two behaviours that matter: a
// halted machine is not started by the boot sequence, and a machine that asked
// to be restarted after a crash is.
func TestRunStrategy(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "db-01", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}

	code, body := h.do(t, http.MethodPut, "/api/v1/vms/db-01/runstrategy", map[string]interface{}{
		"strategy": "rerun-on-failure",
	})
	if code != http.StatusOK {
		t.Fatalf("set strategy: want 200, got %d (%v)", code, body)
	}
	if body["run_strategy"] != "rerun-on-failure" {
		t.Fatalf("strategy not stored: %v", body["run_strategy"])
	}
	// The old flag follows, so nothing that still reads it disagrees.
	if body["autostart"] != true {
		t.Fatalf("autostart did not follow the strategy: %v", body["autostart"])
	}

	if code, _ := h.do(t, http.MethodPut, "/api/v1/vms/db-01/runstrategy", map[string]interface{}{
		"strategy": "nonsense",
	}); code != http.StatusBadRequest {
		t.Fatalf("unknown strategy: want 400, got %d", code)
	}

	// Halted wins over the old autostart flag; the field is omitted when false.
	if code, body := h.do(t, http.MethodPut, "/api/v1/vms/db-01/runstrategy", map[string]interface{}{
		"strategy": "halted",
	}); code != http.StatusOK {
		t.Fatalf("halted: want 200, got %d (%v)", code, body)
	} else if on, _ := body["autostart"].(bool); on {
		t.Fatalf("halted must clear autostart: %v", body["autostart"])
	}
}

// TestWatchdogRestartsCrashedMachine is the point of rerun-on-failure: a guest
// that crashes comes back, a guest that was shut down stays down.
func TestWatchdogRestartsCrashedMachine(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "app-01", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d", code)
	}
	h.do(t, http.MethodPut, "/api/v1/vms/app-01/runstrategy", map[string]interface{}{
		"strategy": "rerun-on-failure",
	})
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/app-01/start", nil); code != http.StatusOK {
		t.Fatalf("start: want 200, got %d", code)
	}

	// Simulate a crash, then let the watchdog look.
	if err := h.hv.SetState("app-01", virt.StateCrashed); err != nil {
		t.Fatalf("simulate crash: %v", err)
	}
	h.api.WatchOnce(context.Background())
	if d, err := h.hv.Get(context.Background(), "app-01"); err != nil || d.State != virt.StateRunning {
		t.Fatalf("the watchdog did not restart the machine: %v %v", d.State, err)
	}

	// A clean shutdown is a decision, not a failure.
	h.do(t, http.MethodPost, "/api/v1/vms/app-01/stop", nil)
	h.api.WatchOnce(context.Background())
	if d, err := h.hv.Get(context.Background(), "app-01"); err != nil || d.State == virt.StateRunning {
		t.Fatalf("the watchdog restarted a deliberately stopped machine: %v %v", d.State, err)
	}
}

// TestMemoryStatusShowsBootAndCurrent pins the three numbers: configured, booted
// and current. After a hot-add the guest has more than it booted with.
func TestMemoryStatusShowsBootAndCurrent(t *testing.T) {
	h := newHarness(t, "")
	h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "mem-01", "template": "debian-12",
	})
	h.do(t, http.MethodPost, "/api/v1/vms/mem-01/start", nil)

	_, vm := h.do(t, http.MethodGet, "/api/v1/vms/mem-01", nil)
	if vm["memory_at_boot_mib"] != float64(1024) {
		t.Fatalf("boot memory not recorded: %v", vm["memory_at_boot_mib"])
	}

	h.do(t, http.MethodPost, "/api/v1/vms/mem-01/hotplug", map[string]interface{}{
		"memory_mib": 2048,
	})
	_, vm = h.do(t, http.MethodGet, "/api/v1/vms/mem-01", nil)
	if vm["memory_current_mib"] != float64(2048) {
		t.Fatalf("current memory not shown: %v", vm["memory_current_mib"])
	}
	if vm["memory_at_boot_mib"] != float64(1024) {
		t.Fatalf("boot memory changed by a hot-add: %v", vm["memory_at_boot_mib"])
	}
}

// TestQuotas covers the caps an operator sets to stop one guest from eating the
// host: a share of a core and a memory hard limit.
func TestQuotas(t *testing.T) {
	h := newHarness(t, "")
	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "capped", "template": "debian-12",
		"cpu_quota_percent": 50, "mem_hard_limit_mib": 512,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, vm)
	}
	if vm["cpu_quota_percent"] != float64(50) || vm["mem_hard_limit_mib"] != float64(512) {
		t.Fatalf("caps not stored: %v", vm)
	}
}

// TestMemoryDump checks the forensic path: a running machine can be dumped, a
// stopped one cannot.
func TestMemoryDump(t *testing.T) {
	h := newHarness(t, "")
	h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "dump-me", "template": "debian-12",
	})

	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms/dump-me/dump", nil); code != http.StatusConflict {
		t.Fatalf("dump of a stopped machine: want 409, got %d", code)
	}

	h.do(t, http.MethodPost, "/api/v1/vms/dump-me/start", nil)
	code, body := h.do(t, http.MethodPost, "/api/v1/vms/dump-me/dump", nil)
	if code != http.StatusCreated {
		t.Fatalf("dump: want 201, got %d (%v)", code, body)
	}
	path, _ := body["path"].(string)
	if path == "" {
		t.Fatalf("no path in %v", body)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("dump file missing: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("dump file is empty")
	}
}

// TestInstanceTypes covers the size catalog: a named shape, used when a machine
// is created, with explicit numbers still winning.
func TestInstanceTypes(t *testing.T) {
	h := newHarness(t, "")

	code, created := h.do(t, http.MethodPost, "/api/v1/instancetypes", map[string]interface{}{
		"name": "small", "vcpus": 1, "memory_mib": 512,
	})
	if code != http.StatusCreated {
		t.Fatalf("create type: want 201, got %d (%v)", code, created)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/instancetypes", map[string]interface{}{
		"name": "Small!", "vcpus": 1, "memory_mib": 512,
	}); code != http.StatusBadRequest {
		t.Fatalf("bad name: want 400, got %d", code)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "from-class", "template": "debian-12", "instance_type": "small",
	})
	if code != http.StatusCreated {
		t.Fatalf("create from class: want 201, got %d (%v)", code, vm)
	}
	if vm["vcpus"] != float64(1) || vm["memory_mib"] != float64(512) {
		t.Fatalf("the class was not applied: %v", vm)
	}

	// Explicit numbers win over the class.
	code, vm = h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "override", "template": "debian-12", "instance_type": "small",
		"vcpus": 4, "memory_mib": 4096,
	})
	if code != http.StatusCreated {
		t.Fatalf("override: want 201, got %d", code)
	}
	if vm["vcpus"] != float64(4) || vm["memory_mib"] != float64(4096) {
		t.Fatalf("explicit numbers were overridden by the class: %v", vm)
	}

	code, list := h.do(t, http.MethodGet, "/api/v1/instancetypes", nil)
	if code != http.StatusOK {
		t.Fatalf("list: want 200, got %d", code)
	}
	if types, _ := list["instance_types"].([]interface{}); len(types) != 1 {
		t.Fatalf("unexpected catalog: %v", list)
	}

	if code, _ := h.do(t, http.MethodDelete, "/api/v1/instancetypes/small", nil); code != http.StatusNoContent {
		t.Fatalf("delete: want 204, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "unknown-class", "template": "debian-12", "instance_type": "small",
	}); code != http.StatusBadRequest {
		t.Fatalf("deleted class: want 400, got %d", code)
	}
}

// TestCreateWithoutTemplate covers installing from scratch: a blank disk plus an
// ISO, no template involved.
func TestCreateWithoutTemplate(t *testing.T) {
	h := newHarness(t, "")
	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "blank-01", "disk_gib": 8, "vcpus": 4, "memory_mib": 4096,
		"iso": "/srv/iso/debian-12.iso",
	})
	if code != http.StatusCreated {
		t.Fatalf("blank create: want 201, got %d (%v)", code, vm)
	}
	if vm["vcpus"] != float64(4) || vm["memory_mib"] != float64(4096) {
		t.Fatalf("requested sizes lost: %v", vm)
	}
	disks, _ := vm["disks"].([]interface{})
	if len(disks) != 1 {
		t.Fatalf("expected one disk: %v", vm["disks"])
	}
	disk := disks[0].(map[string]interface{})
	if path, _ := disk["path"].(string); !strings.HasSuffix(path, "blank-01.qcow2") {
		t.Fatalf("unexpected disk path: %v", path)
	}

	// Defaults apply when the request says nothing.
	_, vm = h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{"name": "blank-02"})
	if vm["vcpus"] != float64(2) || vm["memory_mib"] != float64(2048) {
		t.Fatalf("blank defaults are wrong: %v", vm)
	}

	// A template that does not exist is still an error, not a blank machine.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "typo-01", "template": "no-such-template",
	}); code != http.StatusNotFound {
		t.Fatalf("missing template: want 404, got %d", code)
	}
}

// TestEditPrimaryNIC is the VLAN move an operator actually does: change the
// primary card's network, keep its MAC, leave the second card alone.
func TestEditPrimaryNIC(t *testing.T) {
	h := newHarness(t, "")
	for i, name := range []string{"vlan-a", "vlan-b", "vlan-c"} {
		code, body := h.do(t, http.MethodPost, "/api/v1/networks", map[string]interface{}{
			"name": name, "type": "nat", "subnet": fmt.Sprintf("10.90.%d.0/24", i+1),
		})
		if code != http.StatusCreated {
			t.Fatalf("network %s: want 201, got %d (%v)", name, code, body)
		}
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "nic-01", "template": "debian-12", "network": "vlan-a",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: want 201, got %d (%v)", code, vm)
	}
	nics, _ := vm["interfaces"].([]interface{})
	if len(nics) != 1 {
		t.Fatalf("expected one NIC: %v", vm["interfaces"])
	}
	mac := nics[0].(map[string]interface{})["mac"]

	// Move the primary card to vlan-b and add a second one on vlan-c.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/nic-01", map[string]interface{}{
		"nics": []map[string]interface{}{
			{"network": "vlan-b"},
			{"network": "vlan-c"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("update NICs: want 200, got %d (%v)", code, vm)
	}
	nics, _ = vm["interfaces"].([]interface{})
	if len(nics) != 2 {
		t.Fatalf("expected two NICs: %v", vm["interfaces"])
	}
	primary := nics[0].(map[string]interface{})
	if primary["network"] != "vlan-b" {
		t.Fatalf("the primary card did not move: %v", primary)
	}
	if primary["mac"] != mac {
		t.Fatalf("the MAC changed on a VLAN move: %v vs %v", primary["mac"], mac)
	}
	if second := nics[1].(map[string]interface{}); second["network"] != "vlan-c" {
		t.Fatalf("the second card is wrong: %v", second)
	}

	// An unknown network is refused instead of silently detaching the card.
	if code, _ := h.do(t, http.MethodPut, "/api/v1/vms/nic-01", map[string]interface{}{
		"nics": []map[string]interface{}{{"network": "no-such-net"}},
	}); code != http.StatusBadRequest {
		t.Fatalf("unknown network: want 400, got %d", code)
	}

	// A bridge instead of a libvirt network is allowed, and keeps the MAC too.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/nic-01", map[string]interface{}{
		"nics": []map[string]interface{}{{"bridge": "br-vlan"}},
	})
	if code != http.StatusOK {
		t.Fatalf("bridge NIC: want 200, got %d", code)
	}
	nics, _ = vm["interfaces"].([]interface{})
	if len(nics) != 1 {
		t.Fatalf("expected one NIC: %v", vm["interfaces"])
	}
	primary = nics[0].(map[string]interface{})
	if primary["bridge"] != "br-vlan" || primary["mac"] != mac {
		t.Fatalf("bridge move lost data: %v", primary)
	}
}

// TestRestoreWarningsReachTheTask covers the gap the review found: a restore
// that succeeded with warnings reported a clean success in the background task.
func TestRestoreWarningsReachTheTask(t *testing.T) {
	h := newHarness(t, "")

	base := filepath.Join(h.dir, "base.qcow2")
	if err := os.WriteFile(base, []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name": "efi-tpl", "base_image": base, "firmware": "efi", "tpm": true,
	})
	h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "warn-vm", "template": "efi-tpl",
	})
	nvram := filepath.Join(h.dir, "vmstate", "warn-vm", "nvram.fd")
	if err := os.MkdirAll(filepath.Dir(nvram), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nvram, []byte("vars"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/warn-vm/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: want 201, got %d", code)
	}
	file, _ := archive["file"].(string)

	// Block the NVRAM destination with a directory: the restore still succeeds,
	// but the NVRAM cannot be written and that must show up as a warning.
	blocker := filepath.Join(h.dir, "vmstate", "warn-copy", "nvram.fd")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}

	code, body := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/restore?async=1",
		map[string]interface{}{"name": "warn-copy"})
	if code != http.StatusAccepted {
		t.Fatalf("async restore: want 202, got %d (%v)", code, body)
	}
	taskRaw, _ := body["task"].(map[string]interface{})
	taskID, _ := taskRaw["id"].(string)
	if taskID == "" {
		t.Fatalf("no task id in %v", body)
	}
	if !h.api.WaitJobs(5 * time.Second) {
		t.Fatal("the restore job did not finish")
	}

	code, task := h.do(t, http.MethodGet, "/api/v1/tasks/"+taskID, nil)
	if code != http.StatusOK {
		t.Fatalf("task: want 200, got %d", code)
	}
	warnings, _ := task["warnings"].([]interface{})
	if len(warnings) == 0 {
		t.Fatalf("the warning did not reach the task: %v", task)
	}
	found := false
	for _, w := range warnings {
		if text, _ := w.(string); strings.Contains(text, "NVRAM") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the NVRAM warning is not the one reported: %v", warnings)
	}
}

// TestVerifyAttachesEveryDisk pins the fix: a two-disk archive is verified with
// both disks attached and no network, inside the data directory.
func TestVerifyAttachesEveryDisk(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "two-disk", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	// A second disk exists in the machine before the backup is taken.
	if code, body := h.do(t, http.MethodPut, "/api/v1/vms/two-disk", map[string]interface{}{
		"extra_disks": []map[string]interface{}{{"size_gib": 2}},
	}); code != http.StatusOK {
		t.Fatalf("add disk: %d (%v)", code, body)
	}
	code, archive := h.do(t, http.MethodPost, "/api/v1/vms/two-disk/backup", nil)
	if code != http.StatusCreated {
		t.Fatalf("backup: %d", code)
	}
	file, _ := archive["file"].(string)

	if code, body := h.do(t, http.MethodPost, "/api/v1/backups/"+file+"/verify", nil); code != http.StatusOK {
		t.Fatalf("verify: want 200, got %d (%v)", code, body)
	}

	spec := h.hv.LastDefined()
	if len(spec.ExtraDisks) != 1 {
		t.Fatalf("the second disk was not attached during verification: %+v", spec)
	}
	if !spec.NoNetwork {
		t.Fatal("the verification machine must stay off the network")
	}
	if !strings.HasPrefix(spec.DiskPath, h.dir) {
		t.Fatalf("verification works outside the data directory: %s", spec.DiskPath)
	}
}

// TestChangePassword covers the endpoint that removes the "change it through the
// API by hand" step: a user proves the current password and sets a new one.
func TestChangePassword(t *testing.T) {
	h := newHarness(t, "")
	if code, body := h.do(t, http.MethodPost, "/api/v1/users", map[string]interface{}{
		"name": "olga", "password": "first-password", "role": "operator",
	}); code != http.StatusCreated {
		t.Fatalf("create user: want 201, got %d (%v)", code, body)
	}

	_, login := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "olga", "password": "first-password",
	})
	token, _ := login["token"].(string)
	if token == "" {
		t.Fatalf("no session: %v", login)
	}

	// The wrong current password changes nothing.
	if code, _ := h.doAs(t, token, http.MethodPost, "/api/v1/auth/password", map[string]interface{}{
		"old": "not-it", "new": "second-password",
	}); code != http.StatusForbidden {
		t.Fatalf("wrong current password: want 403, got %d", code)
	}

	if code, body := h.doAs(t, token, http.MethodPost, "/api/v1/auth/password", map[string]interface{}{
		"old": "first-password", "new": "second-password",
	}); code != http.StatusOK {
		t.Fatalf("change: want 200, got %d (%v)", code, body)
	}

	// The change closes every session, so the old token is dead.
	if code, _ := h.doAs(t, token, http.MethodGet, "/api/v1/vms", nil); code != http.StatusUnauthorized {
		t.Fatalf("old session survived the change: want 401, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "olga", "password": "first-password",
	}); code != http.StatusUnauthorized {
		t.Fatalf("old password still works: want 401, got %d", code)
	}
	if code, _ := h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]interface{}{
		"username": "olga", "password": "second-password",
	}); code != http.StatusOK {
		t.Fatalf("new password rejected: want 200, got %d", code)
	}
}

// uploadISO posts a multipart file the way a browser does.
func (h *harness) uploadISO(t *testing.T, filename string, content []byte, checksum string) (int, map[string]interface{}) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("multipart: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("multipart write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("multipart close: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/isos", &body)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if checksum != "" {
		req.Header.Set("X-Content-SHA256", checksum)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	out := map[string]interface{}{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestISOLibrary covers upload, listing, checksum verification and removal.
func TestISOLibrary(t *testing.T) {
	h := newHarness(t, "")
	content := []byte("fake iso bytes")

	sum := sha256.Sum256(content)
	code, body := h.uploadISO(t, "debian-12.iso", content, hex.EncodeToString(sum[:]))
	if code != http.StatusCreated {
		t.Fatalf("upload: want 201, got %d (%v)", code, body)
	}
	if body["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("checksum not reported: %v", body)
	}
	path, _ := body["path"].(string)
	if !strings.HasSuffix(path, filepath.Join("isos", "debian-12.iso")) {
		t.Fatalf("unexpected path: %v", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file was not written: %v", err)
	}

	code, list := h.do(t, http.MethodGet, "/api/v1/isos", nil)
	if code != http.StatusOK {
		t.Fatalf("list: want 200, got %d", code)
	}
	if isos, _ := list["isos"].([]interface{}); len(isos) != 1 {
		t.Fatalf("unexpected library: %v", list)
	}

	// No silent overwrite: a second upload with the same name is refused.
	if code, _ := h.uploadISO(t, "debian-12.iso", content, ""); code != http.StatusConflict {
		t.Fatalf("duplicate upload: want 409, got %d", code)
	}

	// A checksum mismatch must not leave a file behind.
	if code, _ := h.uploadISO(t, "broken.iso", content, strings.Repeat("0", 64)); code != http.StatusBadRequest {
		t.Fatalf("bad checksum: want 400, got %d", code)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "isos", "broken.iso")); !os.IsNotExist(err) {
		t.Fatalf("a rejected upload left a file: %v", err)
	}

	// A library name is resolved when a machine is created.
	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "from-iso", "disk_gib": 4, "iso": "debian-12.iso",
	})
	if code != http.StatusCreated {
		t.Fatalf("create with library ISO: want 201, got %d (%v)", code, vm)
	}
	if vm["iso"] != path {
		t.Fatalf("the library name was not resolved: %v", vm["iso"])
	}

	// While the image is attached, deleting it is refused.
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/isos/debian-12.iso", nil); code != http.StatusConflict {
		t.Fatalf("delete of an attached ISO: want 409, got %d", code)
	}

	// Detach it, then the library entry goes away.
	if code, _ := h.do(t, http.MethodPut, "/api/v1/vms/from-iso", map[string]interface{}{
		"iso": "",
	}); code != http.StatusOK {
		t.Fatalf("detach: %d", code)
	}
	if code, _ := h.do(t, http.MethodDelete, "/api/v1/isos/debian-12.iso", nil); code != http.StatusNoContent {
		t.Fatalf("delete: want 204, got %d", code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the file survived deletion: %v", err)
	}
}

// TestPortGroupIsOneOperation is the ESXi shape: an uplink plus a VLAN tag
// becomes one network a VM can attach to, without the operator creating bridges
// or VLAN interfaces by hand.
func TestPortGroupIsOneOperation(t *testing.T) {
	h := newHarness(t, "")

	code, body := h.do(t, http.MethodPost, "/api/v1/portgroups", map[string]interface{}{
		"name": "app", "uplink": "eno2", "vlan": 100,
	})
	if code != http.StatusCreated {
		t.Fatalf("port group: want 201, got %d (%v)", code, body)
	}
	if body["bridge"] != "pg-app" {
		t.Fatalf("unexpected bridge: %v", body["bridge"])
	}

	// It is a normal libvirt network, so the VM wizard and the VM itself use it
	// by name - that is the whole point.
	if _, err := h.hv.GetNetwork(context.Background(), "app"); err != nil {
		t.Fatalf("the network was not defined: %v", err)
	}
	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "web", "template": "debian-12", "network": "app",
	})
	if code != http.StatusCreated {
		t.Fatalf("create on a port group: want 201, got %d (%v)", code, vm)
	}
	nics, _ := vm["interfaces"].([]interface{})
	if len(nics) != 1 || nics[0].(map[string]interface{})["network"] != "app" {
		t.Fatalf("the machine is not on the port group: %v", vm["interfaces"])
	}

	// The management uplink is refused: the panel must not cut its own path.
	if code, _ := h.do(t, http.MethodPost, "/api/v1/portgroups", map[string]interface{}{
		"name": "oops", "uplink": "eno1", "vlan": 0,
	}); code != http.StatusConflict {
		t.Fatalf("management uplink: want 409, got %d", code)
	}

	// Untagged network on a free uplink works too, and the port group list shows it.
	code, flat := h.do(t, http.MethodPost, "/api/v1/portgroups", map[string]interface{}{
		"name": "flat", "uplink": "eno3", "vlan": 0,
	})
	if code != http.StatusCreated {
		t.Fatalf("untagged port group: want 201, got %d (%v)", code, flat)
	}
	code, list := h.do(t, http.MethodGet, "/api/v1/portgroups", nil)
	if code != http.StatusOK {
		t.Fatalf("list: want 200, got %d", code)
	}
	if pgs, _ := list["portgroups"].([]interface{}); len(pgs) < 2 {
		t.Fatalf("port groups missing from the list: %v", list)
	}
}

// TestAddDataDiskIsAdditive pins what the editor promises: adding a disk keeps
// the existing data disks, and the next free name is used.
func TestAddDataDiskIsAdditive(t *testing.T) {
	h := newHarness(t, "")
	if code, _ := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name": "data-vm", "template": "debian-12",
	}); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}

	code, vm := h.do(t, http.MethodPut, "/api/v1/vms/data-vm", map[string]interface{}{
		"extra_disks": []map[string]interface{}{{"size_gib": 1}},
	})
	if code != http.StatusOK {
		t.Fatalf("add disk: want 200, got %d (%v)", code, vm)
	}
	disks, _ := vm["disks"].([]interface{})
	if len(disks) != 2 {
		t.Fatalf("expected two disks: %v", vm["disks"])
	}
	first := disks[1].(map[string]interface{})["path"].(string)

	// The editor sends the full list: the existing disk by path plus a new one.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/data-vm", map[string]interface{}{
		"extra_disks": []map[string]interface{}{
			{"path": first},
			{"size_gib": 2},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("second add: want 200, got %d (%v)", code, vm)
	}
	disks, _ = vm["disks"].([]interface{})
	if len(disks) != 3 {
		t.Fatalf("expected three disks: %v", vm["disks"])
	}
	if disks[1].(map[string]interface{})["path"] != first {
		t.Fatalf("the existing data disk was replaced: %v", vm["disks"])
	}
	second := disks[2].(map[string]interface{})["path"].(string)
	if second == first {
		t.Fatalf("the new disk reused the old name: %v", second)
	}

	// Removing an extra disk is honest: it disappears from the machine.
	code, vm = h.do(t, http.MethodPut, "/api/v1/vms/data-vm", map[string]interface{}{
		"extra_disks": []map[string]interface{}{},
	})
	if code != http.StatusOK {
		t.Fatalf("remove disks: want 200, got %d (%v)", code, vm)
	}
	if disks, _ := vm["disks"].([]interface{}); len(disks) != 1 {
		t.Fatalf("extra disks were not removed: %v", vm["disks"])
	}
}

func TestTemplateISO(t *testing.T) {
	h := newHarness(t, "")

	iso := filepath.Join(h.dir, "install.iso")
	if err := os.WriteFile(iso, []byte("iso"), 0o644); err != nil {
		t.Fatalf("write iso: %v", err)
	}

	code, _ := h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name":       "with-iso",
		"base_image": filepath.Join(h.dir, "base.qcow2"),
		"iso":        iso,
	})
	if code != http.StatusCreated {
		t.Fatalf("template with iso: want 201, got %d", code)
	}

	code, vm := h.do(t, http.MethodPost, "/api/v1/vms", map[string]interface{}{
		"name":     "iso-vm",
		"template": "with-iso",
	})
	if code != http.StatusCreated {
		t.Fatalf("create from iso template: want 201, got %d", code)
	}
	if vm["iso"] != iso {
		t.Fatalf("iso did not reach the vm: %v", vm["iso"])
	}

	code, _ = h.do(t, http.MethodPost, "/api/v1/templates", map[string]interface{}{
		"name":       "bad-iso",
		"base_image": filepath.Join(h.dir, "base.qcow2"),
		"iso":        filepath.Join(h.dir, "missing.iso"),
	})
	if code != http.StatusBadRequest {
		t.Fatalf("missing iso: want 400, got %d", code)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
