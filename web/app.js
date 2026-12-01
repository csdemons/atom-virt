"use strict";

let token = localStorage.getItem("atom-virt-token") || "";
let session = localStorage.getItem("atom-virt-session") || "";
let editing = null; // the vm currently open in the edit form
let currentUser = null;
let authRequired = false;

function authToken() {
  return session || token;
}

// --- transport -------------------------------------------------------------

async function api(path, opts) {
  opts = opts || {};
  const headers = Object.assign({}, opts.headers || {});
  // FormData must carry the browser's own multipart boundary: setting
  // Content-Type by hand breaks the upload.
  const isForm = typeof FormData !== "undefined" && opts.body instanceof FormData;
  if (!isForm) headers["Content-Type"] = "application/json";
  if (authToken()) headers.Authorization = "Bearer " + authToken();

  const res = await fetch("/api/v1" + path, Object.assign({}, opts, { headers }));
  if (res.status === 401) {
    if (path !== "/auth/login") showLogin("нужно войти заново");
    throw new Error("требуется вход");
  }
  if (res.status === 204) return null;

  const text = await res.text();
  let body = null;
  try { body = text ? JSON.parse(text) : null; } catch (_) { body = { error: { message: text } }; }
  if (!res.ok) {
    const msg = body && body.error ? body.error.message : res.statusText;
    throw new Error(msg);
  }
  return body;
}

// --- dom helpers -----------------------------------------------------------

function el(tag, props) {
  const node = document.createElement(tag);
  props = props || {};
  for (const k of Object.keys(props)) {
    const v = props[k];
    if (v === undefined || v === null) continue;
    if (k === "class") node.className = v;
    else if (k === "text") node.textContent = v;
    else if (k.slice(0, 2) === "on") node.addEventListener(k.slice(2), v);
    else node.setAttribute(k, v);
  }
  for (let i = 2; i < arguments.length; i++) {
    const child = arguments[i];
    if (child === null || child === undefined) continue;
    node.append(child);
  }
  return node;
}

let toastTimer = null;
function toast(message, isError) {
  const box = document.getElementById("toast");
  box.textContent = message;
  box.className = "toast" + (isError ? " err" : "");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => box.classList.add("hidden"), 4000);
}

const state = {
  vms: [], templates: [], networks: [], datastores: [], isos: [],
  hostBridges: [], hostInterfaces: [], managementPorts: [],
};

// --- render ----------------------------------------------------------------

function stateBadge(s) {
  const labels = {
    running: "работает",
    shutoff: "выключена",
    paused: "пауза",
    crashed: "авария",
    unknown: "нет данных",
  };
  return el("span", { class: "badge " + s, text: labels[s] || s });
}

function renderVMs() {
  const body = document.getElementById("vms-body");
  body.replaceChildren();
  document.getElementById("vms-empty").classList.toggle("hidden", state.vms.length > 0);

  for (const vm of state.vms) {
    const actions = el("td", { class: "actions" });
    const running = vm.state === "running";
    const write = can("vms");

    if (running) {
      if (write) {
        actions.append(
          el("button", { class: "small ghost", text: "Выключить", onclick: () => vmAction(vm.name, "shutdown") }),
          el("button", { class: "small ghost", text: "Стоп", onclick: () => vmAction(vm.name, "stop") }),
          el("button", { class: "small ghost", text: "Перезагрузка", onclick: () => vmAction(vm.name, "reboot") })
        );
      }
      if (can("console")) {
        actions.append(el("button", { class: "small ghost", text: "Консоль", onclick: () => openConsole(vm.name) }));
        actions.append(el("button", { class: "small ghost", text: "Дамп", title: "снять дамп памяти", onclick: () => dumpVM(vm) }));
      }
      if (write) {
        actions.append(el("button", { class: "small ghost", text: "Ресурсы", onclick: () => hotplugVM(vm) }));
        actions.append(runStrategySelect(vm));
      }
      if (write) {
        actions.append(el("button", { class: "small ghost", text: "Изменить", onclick: () => openEditVM(vm) }));
        if (vm.state !== "running") {
          actions.append(el("button", { class: "small ghost", text: "Диск", onclick: () => resizeDisk(vm) }));
        }
      }
      actions.append(el("button", { class: "small ghost", text: "Снапшоты", onclick: () => openSnapshots(vm.name) }));
    } else {
      if (write) {
        actions.append(
          el("button", { class: "small", text: "Запустить", onclick: () => vmAction(vm.name, "start") }),
          el("button", { class: "small ghost", text: "Клонировать", onclick: () => cloneVM(vm.name) }),
          el("button", { class: "small ghost", text: "В шаблон", onclick: () => makeTemplate(vm.name) }),
          el("button", { class: "small ghost", text: "Бэкап", onclick: () => backupVM(vm.name) })
        );
      }
      actions.append(el("button", { class: "small ghost", text: "Снапшоты", onclick: () => openSnapshots(vm.name) }));
    }
    if (write) {
      actions.append(el("button", { class: "small danger", text: "Удалить", onclick: () => removeVM(vm.name) }));
    }

    body.append(el("tr", {},
      el("td", {},
        el("div", { text: vm.name }),
        el("div", { class: "mono", text: vm.uuid || (vm.managed ? "" : "не из atom-virt") })
      ),
      el("td", {}, stateBadge(vm.state)),
      el("td", { class: "mono", text: vm.ip || "—" }),
      el("td", { text: String(vm.vcpus || "—") }),
      el("td", { text: vm.memory_mib ? vm.memory_mib + " МиБ" : "—" }),
      el("td", { class: "mono", text: vm.template || "—" }),
      actions
    ));
  }
}

function renderTemplates() {
  const body = document.getElementById("tpl-body");
  body.replaceChildren();
  document.getElementById("tpl-empty").classList.toggle("hidden", state.templates.length > 0);

  for (const t of state.templates) {
    const perf = [];
    if (t.pin_cpus) perf.push("pin " + t.pin_cpus);
    if (t.numa_node) perf.push("numa " + t.numa_node);
    if (t.hugepages) perf.push("huge");
    const firmware = (t.firmware || "bios") +
      (t.secure_boot ? " · SB" : "") +
      (t.tpm ? " · TPM" : "") +
      (perf.length ? " · " + perf.join(", ") : "");
    body.append(el("tr", {},
      el("td", { text: t.name }),
      el("td", { class: "mono", text: t.base_image }),
      el("td", { text: firmware }),
      el("td", { text: String(t.vcpus) }),
      el("td", { text: t.memory_mib + " МиБ" }),
      el("td", { text: t.disk_gib + " ГиБ" }),
      el("td", {}, el("button", {
        class: "small danger", text: "Удалить",
        onclick: () => removeTemplate(t.name),
      }))
    ));
    // keep the select in sync with the store
  }

  const select = document.getElementById("template-select");
  const previous = select.value;
  select.replaceChildren(el("option", { value: "", text: "— без шаблона: чистый диск —" }));
  for (const t of state.templates) {
    select.append(el("option", { value: t.name, text: t.name }));
  }
  if (previous) select.value = previous;

  // The size catalog is optional: an empty option means "take the template's".
  const types = document.getElementById("instancetype-select");
  if (types) {
    const chosen = types.value;
    types.replaceChildren(el("option", { value: "", text: "из шаблона" }));
    for (const it of state.instanceTypes || []) {
      types.append(el("option", {
        value: it.name,
        text: it.name + " · " + it.vcpus + " vCPU / " + it.memory_mib + " МиБ",
      }));
    }
    if (chosen) types.value = chosen;
  }
}

function renderNetworks() {
  const body = document.getElementById("net-body");
  body.replaceChildren();
  document.getElementById("net-empty").classList.toggle("hidden", state.networks.length > 0);

  for (const n of state.networks) {
    const kind = n.type === "bridge" && n.vlan ? "bridge · VLAN " + n.vlan : n.type;
    body.append(el("tr", {},
      el("td", {},
        el("div", { text: n.name }),
        el("div", { class: "mono", text: n.bridge || "" })
      ),
      el("td", {}, el("span", { class: "badge " + (n.active ? "running" : "shutoff"), text: kind })),
      el("td", { class: "mono", text: n.subnet || "—" }),
      el("td", { class: "mono", text: n.gateway || "—" }),
      el("td", { text: n.vlan ? String(n.vlan) : "—" }),
      el("td", { text: String(n.vms || 0) }),
      el("td", {}, el("button", {
        class: "small danger", text: "Удалить",
        onclick: () => removeNetwork(n.name),
      }))
    ));
  }

  // The VM form offers exactly the networks that exist.
  const select = document.getElementById("network-select");
  const previous = select.value;
  select.replaceChildren();
  for (const n of state.networks) {
    const label = n.name + (n.subnet ? " · " + n.subnet : "");
    select.append(el("option", { value: n.name, text: label }));
  }
  if (previous) select.value = previous;

  // The size catalog is optional: an empty option means "take the template's".
  const types = document.getElementById("instancetype-select");
  if (types) {
    const chosen = types.value;
    types.replaceChildren(el("option", { value: "", text: "из шаблона" }));
    for (const it of state.instanceTypes || []) {
      types.append(el("option", {
        value: it.name,
        text: it.name + " · " + it.vcpus + " vCPU / " + it.memory_mib + " МиБ",
      }));
    }
    if (chosen) types.value = chosen;
  }
}

function renderDatastores() {
  const body = document.getElementById("ds-body");
  body.replaceChildren();
  document.getElementById("ds-empty").classList.toggle("hidden", state.datastores.length > 0);

  for (const d of state.datastores) {
    const where = d.kind === "iscsi" ? (d.portal || "") + " → " + (d.path || "") : (d.path || "");
    const free = d.total_bytes
      ? (d.free_bytes / 1024 ** 3).toFixed(0) + " из " + (d.total_bytes / 1024 ** 3).toFixed(0) + " ГиБ"
      : "—";

    const actions = el("td", { class: "actions" });
    if (!d.active) {
      actions.append(el("button", {
        class: "small", text: "Подключить",
        onclick: () => attachDatastore(d.name),
      }));
    }
    actions.append(el("button", {
      class: "small danger", text: "Удалить",
      onclick: () => removeDatastore(d.name),
    }));

    body.append(el("tr", {},
      el("td", {}, el("div", { text: d.name }), el("div", { class: "mono", text: d.kind })),
      el("td", {}, el("span", {
        class: "badge " + (d.active ? "running" : "paused"),
        text: d.active ? "подключено" : "не подключено",
      })),
      el("td", { class: "mono", text: where + (d.paths && d.paths.length ? "  · путей: " + d.paths.length : "") }),
      el("td", { text: free }),
      el("td", { text: String(d.vms || 0) }),
      actions
    ));
  }

  // Only attached datastores can take new disks.
  const select = document.getElementById("datastore-select");
  const previous = select.value;
  select.replaceChildren();
  for (const d of state.datastores) {
    if (!d.active) continue;
    select.append(el("option", {
      value: d.name,
      text: d.name + (d.kind === "iscsi" ? " · iSCSI" : ""),
    }));
  }
  if (previous) select.value = previous;

  // The size catalog is optional: an empty option means "take the template's".
  const types = document.getElementById("instancetype-select");
  if (types) {
    const chosen = types.value;
    types.replaceChildren(el("option", { value: "", text: "из шаблона" }));
    for (const it of state.instanceTypes || []) {
      types.append(el("option", {
        value: it.name,
        text: it.name + " · " + it.vcpus + " vCPU / " + it.memory_mib + " МиБ",
      }));
    }
    if (chosen) types.value = chosen;
  }
}

function renderTasks(tasks) {
  const body = document.getElementById("tasks-body");
  body.replaceChildren();
  document.getElementById("tasks-empty").classList.toggle("hidden", tasks.length > 0);

  for (const t of tasks) {
    const when = new Date(t.started_at).toLocaleString();
    const dur = t.duration_ms ? t.duration_ms + " мс" : "—";
    const stage = t.stage ? t.stage + (t.progress ? " · " + t.progress + "%" : "") : "";
    const cell = el("td", { class: "mono", text: stage || t.message || "" });
    if (t.cancellable && t.state === "running") {
      cell.append(" ", el("button", {
        class: "small danger", text: "Отменить",
        onclick: () => cancelTask(t.id),
      }));
    }
    body.append(el("tr", {},
      el("td", { class: "mono", text: when }),
      el("td", { text: t.kind }),
      el("td", { text: t.target }),
      el("td", {}, stateBadge(t.state === "done" ? "running" : t.state === "failed" ? "crashed" : "paused")),
      el("td", { text: dur }),
      cell
    ));
  }
}

// cancelTask asks the server to stop a running job. The job notices at its next
// checkpoint and lands in the journal as "cancelled".
async function cancelTask(id) {
  try {
    await api("/tasks/" + encodeURIComponent(id) + "/cancel", { method: "POST" });
    toast("отмена запрошена");
    await loadTasks();
  } catch (e) {
    toast(e.message, true);
  }
}

// --- live dashboard --------------------------------------------------------

function rgba(hex, alpha) {
  const h = hex.replace("#", "");
  const r = parseInt(h.slice(0, 2), 16);
  const g = parseInt(h.slice(2, 4), 16);
  const b = parseInt(h.slice(4, 6), 16);
  return "rgba(" + r + "," + g + "," + b + "," + alpha + ")";
}

// Chart is a minimal canvas line chart: a fixed-size ring of points, a grid and
// an optional filled area. No dependency, ~90 lines, and it survives a hidden
// tab (nothing is measured until the canvas has a width).
class Chart {
  constructor(canvas, opts) {
    opts = opts || {};
    this.canvas = canvas;
    this.ctx = canvas.getContext("2d");
    this.capacity = opts.capacity || 120;
    this.fixedMax = opts.fixedMax || null;
    this.series = (opts.series || [{ color: "#4f8cff" }]).map((s) => ({
      color: s.color || "#4f8cff",
      fill: !!s.fill,
      data: [],
    }));
    this.w = 0;
    this.h = 0;
    this.resize();
  }

  resize() {
    const rect = this.canvas.getBoundingClientRect();
    this.w = Math.floor(rect.width);
    this.h = Math.floor(rect.height);
    if (this.w <= 0 || this.h <= 0) return;
    const dpr = window.devicePixelRatio || 1;
    this.canvas.width = Math.round(this.w * dpr);
    this.canvas.height = Math.round(this.h * dpr);
    this.ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  }

  push() {
    for (let i = 0; i < this.series.length; i++) {
      const s = this.series[i];
      s.data.push(Math.max(0, Number(arguments[i]) || 0));
      if (s.data.length > this.capacity) s.data.shift();
    }
    this.draw();
  }

  draw() {
    if (this.w <= 0 || this.h <= 0) return;
    const ctx = this.ctx;
    const w = this.w;
    const h = this.h;
    ctx.clearRect(0, 0, w, h);

    ctx.strokeStyle = "rgba(255,255,255,0.06)";
    ctx.lineWidth = 1;
    for (let i = 1; i < 4; i++) {
      const y = Math.round((h * i) / 4) + 0.5;
      ctx.beginPath();
      ctx.moveTo(0, y);
      ctx.lineTo(w, y);
      ctx.stroke();
    }

    let peak = this.fixedMax;
    if (!peak) {
      peak = 1;
      for (const s of this.series) for (const v of s.data) peak = Math.max(peak, v);
      peak *= 1.2;
    }

    const step = w / Math.max(1, this.capacity - 1);
    const offset = this.capacity - this.series[0].data.length;

    for (const s of this.series) {
      const n = s.data.length;
      if (n === 0) continue;
      const x = (i) => (offset + i) * step;
      const y = (v) => h - 2 - (v / peak) * (h - 6);

      ctx.beginPath();
      ctx.moveTo(x(0), y(s.data[0]));
      for (let i = 1; i < n; i++) ctx.lineTo(x(i), y(s.data[i]));
      ctx.strokeStyle = s.color;
      ctx.lineWidth = 1.6;
      ctx.lineJoin = "round";
      ctx.stroke();

      if (s.fill) {
        ctx.lineTo(x(n - 1), h);
        ctx.lineTo(x(0), h);
        ctx.closePath();
        const grad = ctx.createLinearGradient(0, 0, 0, h);
        grad.addColorStop(0, rgba(s.color, 0.3));
        grad.addColorStop(1, rgba(s.color, 0.02));
        ctx.fillStyle = grad;
        ctx.fill();
      }
    }
  }
}

const charts = {};

function initCharts() {
  charts.cpu = new Chart(document.getElementById("chart-cpu"), {
    fixedMax: 100,
    series: [{ color: "#4f8cff", fill: true }],
  });
  charts.mem = new Chart(document.getElementById("chart-mem"), {
    fixedMax: 100,
    series: [{ color: "#3fb950", fill: true }],
  });
  charts.disk = new Chart(document.getElementById("chart-disk"), {
    series: [{ color: "#4f8cff" }, { color: "#d29922" }],
  });
  charts.net = new Chart(document.getElementById("chart-net"), {
    series: [{ color: "#3fb950" }, { color: "#f85149" }],
  });
}

window.addEventListener("resize", () => {
  for (const key of Object.keys(charts)) {
    charts[key].resize();
    charts[key].draw();
  }
});

function gib(bytes) {
  return (Number(bytes || 0) / 1024 ** 3).toFixed(1);
}

function mbps(bps) {
  return (Number(bps || 0) / 1024 ** 2).toFixed(1);
}

function mbit(bps) {
  return ((Number(bps || 0) * 8) / 1e6).toFixed(1);
}

function humanUptime(seconds) {
  let s = Math.floor(Number(seconds) || 0);
  const d = Math.floor(s / 86400);
  s -= d * 86400;
  const h = Math.floor(s / 3600);
  s -= h * 3600;
  const m = Math.floor(s / 60);
  const parts = [];
  if (d) parts.push(d + " д");
  if (h) parts.push(h + " ч");
  if (m) parts.push(m + " мин");
  return parts.length ? "uptime " + parts.join(" ") : "";
}

function updateDashboard(sample) {
  const cpu = Number(sample.cpu_percent) || 0;
  document.getElementById("tile-cpu").textContent = cpu.toFixed(1) + "%";
  document.getElementById("tile-load").textContent = "load " + (Number(sample.load1) || 0).toFixed(2);

  const memPct = sample.mem_total_bytes ? (100 * sample.mem_used_bytes) / sample.mem_total_bytes : 0;
  document.getElementById("tile-mem").textContent = memPct.toFixed(1) + "%";
  document.getElementById("tile-swap").textContent =
    gib(sample.mem_used_bytes) + " из " + gib(sample.mem_total_bytes) + " ГиБ";

  document.getElementById("tile-disk").textContent = mbps(sample.disk_read_bps) + " МБ/с";
  document.getElementById("tile-disk-sub").textContent = "запись " + mbps(sample.disk_write_bps) + " МБ/с";

  document.getElementById("tile-net").textContent = mbit(sample.net_rx_bps) + " Мбит/с";
  document.getElementById("tile-net-sub").textContent = "исходящий " + mbit(sample.net_tx_bps) + " Мбит/с";

  document.getElementById("host-uptime").textContent = humanUptime(sample.uptime_sec);

  if (charts.cpu) {
    charts.cpu.push(cpu);
    charts.mem.push(memPct);
    charts.disk.push(Number(sample.disk_read_bps) / 1024 ** 2, Number(sample.disk_write_bps) / 1024 ** 2);
    charts.net.push((Number(sample.net_rx_bps) * 8) / 1e6, (Number(sample.net_tx_bps) * 8) / 1e6);
  }

  renderLiveVMs(sample.vms || []);
}

function renderLiveVMs(vms) {
  const body = document.getElementById("live-vms");
  body.replaceChildren();
  document.getElementById("live-vms-empty").classList.toggle("hidden", vms.length > 0);

  for (const vm of vms) {
    const mem = vm.mem_max_mib ? vm.mem_used_mib + " / " + vm.mem_max_mib + " МиБ" : "—";
    body.append(el("tr", {},
      el("td", { text: vm.name }),
      el("td", {}, stateBadge(vm.state)),
      el("td", { class: "mono", text: vm.ip || "—" }),
      el("td", { text: String(vm.vcpus || "—") }),
      el("td", { text: vm.state === "running" ? Number(vm.cpu_percent || 0).toFixed(1) : "—" }),
      el("td", { text: vm.state === "running" ? mem : "—" })
    ));
  }
}

let stream = null;

// ticket fetches a one-time credential for a socket. The token never goes into
// a URL: a query string ends up in proxy logs and browser history, and it keeps
// working long after the socket is closed.
async function socketTicket() {
  if (!authToken()) return "";
  try {
    const data = await api("/auth/ticket", { method: "POST" });
    return data.ticket || "";
  } catch (e) {
    return "";
  }
}

async function connectStream() {
  if (stream) return stream;
  const badge = document.getElementById("stream-state");
  if (!badge) return null;

  const ticket = await socketTicket();
  const url = "/api/v1/stream" + (ticket ? "?ticket=" + encodeURIComponent(ticket) : "");
  const source = new EventSource(url);
  stream = source;

  source.addEventListener("open", () => {
    badge.textContent = "live";
    badge.className = "badge running";
  });
  source.addEventListener("error", () => {
    badge.textContent = "переподключение…";
    badge.className = "badge paused";
  });
  source.addEventListener("metrics", (event) => {
    try {
      updateDashboard(JSON.parse(event.data));
    } catch (e) {
      /* a malformed frame must not kill the dashboard */
    }
  });
  return source;
}

// --- host networking -------------------------------------------------------

let pendingTx = null;
let txTimer = null;

function netField(name) {
  const form = document.getElementById("net-form");
  const input = form.querySelector('[name="' + name + '"]');
  return input ? input.value.trim() : "";
}

function netRequestPayload() {
  return {
    kind: netField("kind"),
    name: netField("name"),
    parent: netField("parent"),
    vlan_id: Number(netField("vlan_id")) || 0,
    ports: netField("ports").split(",").map((s) => s.trim()).filter(Boolean),
    mode: netField("mode"),
    interface: netField("interface"),
    address: netField("address"),
    gateway: netField("gateway"),
    // Only an explicit tick allows a bond to take the management port.
    move_management: !!netField("move_management"),
  };
}

async function loadInterfaces() {
  const body = document.getElementById("if-body");
  const empty = document.getElementById("if-empty");
  try {
    const data = await api("/host/interfaces");
    state.managementPorts = data.management || [];
    state.hostInterfaces = data.interfaces || [];
    fillUplinks();
    const list = data.interfaces || [];
    body.replaceChildren();
    empty.classList.toggle("hidden", list.length > 0);
    empty.textContent = "Интерфейсы не прочитаны.";

    for (const i of list) {
      const isManagement = (state.managementPorts || []).includes(i.name);
      body.append(el("tr", {},
        el("td", { class: "mono", text: i.name + (isManagement ? " · управление" : "") }),
        el("td", {}, el("span", {
          class: "badge " + (i.state === "UP" ? "running" : "shutoff"),
          text: i.state || "—",
        })),
        el("td", { class: "mono", text: (i.addresses || []).join(", ") || "—" }),
        el("td", { class: "mono", text: i.master || "—" }),
        el("td", { class: "mono", text: i.mac || "—" })
      ));
    }
  } catch (e) {
    body.replaceChildren();
    empty.classList.remove("hidden");
    empty.textContent = "Не удалось прочитать интерфейсы: " + e.message;
  }
}

async function previewNet() {
  const box = document.getElementById("net-preview");
  try {
    const plan = await api("/host/network/plan", {
      method: "POST",
      body: JSON.stringify(netRequestPayload()),
    });
    box.replaceChildren();
    for (const w of plan.warnings || []) box.append(el("div", { class: "warnline", text: "⚠ " + w }));
    for (const c of plan.preview || []) box.append(el("div", { class: "cmd", text: c }));
    box.classList.remove("hidden");
  } catch (e) {
    box.replaceChildren(el("div", { class: "warnline", text: "Ошибка: " + e.message }));
    box.classList.remove("hidden");
  }
}

async function applyNet() {
  const ok = window.confirm(
    "Применить изменение сети хоста?\n\n" +
    "Оно сработает сразу. Если через отведённое время вы не подтвердите — вернётся автоматически."
  );
  if (!ok) return;
  try {
    const tx = await api("/host/network/apply", {
      method: "POST",
      body: JSON.stringify(netRequestPayload()),
    });
    showTx(tx);
    toast("применено: подтвердите, пока не истекло время");
  } catch (e) {
    toast(e.message, true);
  }
}

function showTx(tx) {
  pendingTx = tx;
  document.getElementById("tx-banner").classList.remove("hidden");
  clearInterval(txTimer);
  tickTx();
  txTimer = setInterval(tickTx, 1000);
  loadInterfaces();
}

function tickTx() {
  if (!pendingTx) return;
  const left = Math.max(0, Math.round((new Date(pendingTx.deadline) - Date.now()) / 1000));
  const label = document.getElementById("tx-left");
  label.textContent = "осталось " + Math.floor(left / 60) + ":" + String(left % 60).padStart(2, "0") + " до отката";
  if (left <= 0) {
    clearInterval(txTimer);
    label.textContent = "время истекло — выполняется откат";
    setTimeout(refreshPending, 1500);
  }
}

async function refreshPending() {
  try {
    const data = await api("/host/network/pending");
    if (data.pending) {
      if (!pendingTx) showTx(data.pending);
      return;
    }
    const had = !!pendingTx;
    pendingTx = null;
    clearInterval(txTimer);
    document.getElementById("tx-banner").classList.add("hidden");
    if (had) {
      toast("окно закрыто");
      loadInterfaces();
    }
  } catch (e) {
    /* the host may not support ip; the interfaces table shows the reason */
  }
}

async function decideTx(action) {
  if (!pendingTx) return;
  try {
    const tx = await api("/host/network/" + pendingTx.id + "/" + action, { method: "POST" });
    pendingTx = null;
    clearInterval(txTimer);
    document.getElementById("tx-banner").classList.add("hidden");
    toast(action === "confirm" ? "подтверждено и сохранено" : "откат выполнен");
    if (tx.error) toast(tx.error, true);
  } catch (e) {
    toast(e.message, true);
  }
  loadInterfaces();
  loadTasks().catch(() => {});
}

// --- auth ------------------------------------------------------------------

function can(cap) {
  if (!currentUser) return true; // authentication is disabled
  if (currentUser.role === "admin") return true;
  if (currentUser.role === "operator") {
    return cap === "vms" || cap === "templates" || cap === "console";
  }
  return false;
}

function showLogin(message) {
  document.getElementById("login-overlay").classList.remove("hidden");
  const box = document.getElementById("login-error");
  if (message) {
    box.textContent = message;
    box.classList.remove("hidden");
  }
}

function applyRole() {
  const admin = !currentUser || currentUser.role === "admin";

  document.querySelectorAll(".admin-only").forEach((node) => node.classList.toggle("hidden", !admin));
  const toggle = (id, cap) => {
    const node = document.getElementById(id);
    if (node) node.classList.toggle("hidden", !can(cap));
  };
  toggle("newvmtoggle", "vms");
  toggle("newtpltoggle", "templates");
  toggle("newnettoggle", "networks");
  toggle("newdstoggle", "datastores");
  toggle("newusertoggle", "users");
  const plan = document.getElementById("net-plan");
  const apply = document.getElementById("net-apply");
  if (plan) plan.classList.toggle("hidden", !can("hostnet"));
  if (apply) apply.classList.toggle("hidden", !can("hostnet"));

  document.getElementById("whoami").textContent = currentUser
    ? currentUser.name + " · " + currentUser.role
    : "";
}

// togglePasswordButton shows the "Пароль" control only when the visitor is
// signed in with an account; a static token has no password to change.
function togglePasswordButton(visible) {
  const button = document.getElementById("password-btn");
  if (!button) return;
  button.classList.toggle("hidden", !visible);
}

// changePassword asks for the current password and the new one. The server
// closes every session afterwards, so the panel goes back to the login screen:
// that proves the new password was written down and works.
async function changePassword() {
  const current = window.prompt("Текущий пароль");
  if (current === null) return;
  const next = window.prompt("Новый пароль (не короче 8 символов)");
  if (next === null) return;
  try {
    await api("/auth/password", {
      method: "POST",
      body: JSON.stringify({ old: current, new: next }),
    });
    toast("пароль изменён, войдите заново");
    session = "";
    localStorage.removeItem("atom-virt-session");
    currentUser = null;
    showLogin();
  } catch (e) {
    toast(e.message, true);
  }
}

async function loadMe() {
  try {
    const me = await api("/auth/me");
    authRequired = !!me.auth_required;
    if (!me.auth_required) {
      currentUser = null;
      document.getElementById("login-overlay").classList.add("hidden");
      document.getElementById("logout").classList.add("hidden");
      togglePasswordButton(false);
    } else {
      currentUser = { name: me.name, role: me.role };
      document.getElementById("login-overlay").classList.add("hidden");
      document.getElementById("logout").classList.remove("hidden");
      togglePasswordButton(true);
    }
  } catch (e) {
    currentUser = null;
    showLogin();
  }
  applyRole();
}

function bindLogin() {
  document.getElementById("login-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = event.target.elements;
    try {
      const data = await api("/auth/login", {
        method: "POST",
        body: JSON.stringify({ username: f["username"].value.trim(), password: f["password"].value }),
      });
      session = data.token;
      localStorage.setItem("atom-virt-session", session);
      currentUser = data.user;
      document.getElementById("login-overlay").classList.add("hidden");
      document.getElementById("login-error").classList.add("hidden");
      event.target.reset();
      applyRole();
      await loadAll();
      connectStream();
    } catch (err) {
      const box = document.getElementById("login-error");
      box.textContent = "Неверный пользователь или пароль";
      box.classList.remove("hidden");
    }
  });

  document.getElementById("password-btn").onclick = changePassword;

  // ISO upload: the file goes straight to the server, which streams it to disk
  // and computes the checksum; the panel only shows progress by toast.
  const pgForm = document.getElementById("newportgroup");
  if (pgForm) pgForm.addEventListener("submit", createPortGroup);

  const isoForm = document.getElementById("iso-upload");
  if (isoForm) {
    isoForm.addEventListener("submit", async (event) => {
      event.preventDefault();
      const file = isoForm.elements["file"].files[0];
      if (!file) {
        toast("выберите файл образа", true);
        return;
      }
      const form = new FormData();
      form.append("file", file);
      try {
        toast("загрузка " + file.name + "…");
        await api("/isos", { method: "POST", body: form });
        isoForm.reset();
        toast("образ загружен: " + file.name);
        await loadISOs();
      } catch (e) {
        toast(e.message, true);
      }
    });
  }

document.getElementById("logout").onclick = async () => {
    try {
      await api("/auth/logout", { method: "POST" });
    } catch (e) {
      /* the session may already be gone */
    }
    session = "";
    localStorage.removeItem("atom-virt-session");
    currentUser = null;
    applyRole();
    showLogin();
  };
}

// --- users -----------------------------------------------------------------

function renderUsers(users) {
  const body = document.getElementById("users-body");
  body.replaceChildren();
  document.getElementById("users-empty").classList.toggle("hidden", users.length > 0);

  for (const u of users) {
    const actions = el("td", { class: "actions" });
    if (!currentUser || u.name !== currentUser.name) {
      actions.append(el("button", { class: "small danger", text: "Удалить", onclick: () => deleteUser(u.name) }));
    }
    body.append(el("tr", {},
      el("td", { class: "mono", text: u.name }),
      el("td", { text: u.role }),
      el("td", { text: u.source || "local" }),
      el("td", { class: "mono", text: u.created_at ? new Date(u.created_at).toLocaleDateString() : "—" }),
      actions
    ));
  }
}

async function loadUsers() {
  try {
    const data = await api("/users");
    renderUsers(data.users || []);
  } catch (e) {
    toast(e.message, true);
  }
}

async function deleteUser(name) {
  if (!window.confirm("Удалить пользователя " + name + "?")) return;
  try {
    await api("/users/" + encodeURIComponent(name), { method: "DELETE" });
    toast("пользователь удалён: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadUsers();
}

// --- backups ---------------------------------------------------------------

function renderBackups(list) {
  const body = document.getElementById("backup-body");
  body.replaceChildren();
  document.getElementById("backup-empty").classList.toggle("hidden", list.length > 0);

  for (const b of list) {
    const size = b.size_bytes ? (b.size_bytes / 1024 ** 2).toFixed(1) + " МиБ" : "—";
    const when = b.created_at ? new Date(b.created_at).toLocaleString() : "—";

    let check = "не проверялась";
    if (b.verified_at) {
      check = (b.verify_ok ? "✓ " : "✗ ") + new Date(b.verified_at).toLocaleDateString();
      if (b.verify_message) check += " · " + b.verify_message;
    }

    body.append(el("tr", {},
      el("td", { class: "mono", text: b.file }),
      el("td", { text: b.vm }),
      el("td", { text: size }),
      el("td", { class: "mono", text: when }),
      el("td", { class: "mono", text: check }),
      el("td", { class: "actions" },
        el("button", { class: "small ghost", text: "Проверить", onclick: () => verifyBackup(b.file) }),
        el("button", { class: "small", text: "Восстановить", onclick: () => restoreBackup(b) }),
        el("button", { class: "small danger", text: "Удалить", onclick: () => deleteBackup(b.file) })
      )
    ));
  }
}

async function loadBackups() {
  try {
    const data = await api("/backups");
    renderBackups(data.backups || []);
    renderBackupTarget(data.target);
    await loadSchedules();
  } catch (e) {
    toast(e.message, true);
  }
}

// --- schedules -------------------------------------------------------------

function renderSchedules(list) {
  const body = document.getElementById("sch-body");
  body.replaceChildren();
  document.getElementById("sch-empty").classList.toggle("hidden", list.length > 0);

  for (const sch of list) {
    const vms = (sch.vms || []).join(", ");
    const days = (sch.days || []).join(", ");
    const when = sch.at
      ? "в " + sch.at + (days ? " · " + days : " · ежедневно")
      : "каждые " + sch.every;
    const last = sch.last_run ? new Date(sch.last_run).toLocaleString() : "—";
    const next = sch.next_run ? new Date(sch.next_run).toLocaleString() : "—";

    body.append(el("tr", {},
      el("td", {}, el("div", { text: sch.name || sch.id }), el("div", { class: "mono", text: sch.last_result || "" })),
      el("td", { class: "mono", text: vms }),
      el("td", { text: when }),
      el("td", { text: sch.keep ? String(sch.keep) : "∞" }),
      el("td", { class: "mono", text: last }),
      el("td", { class: "mono", text: next }),
      el("td", { class: "actions" },
        el("button", { class: "small ghost", text: "Запустить", onclick: () => runSchedule(sch.id) }),
        el("button", { class: "small danger", text: "Удалить", onclick: () => deleteSchedule(sch.id) })
      )
    ));
  }
}

async function loadSchedules() {
  if (!can("vms")) return;
  try {
    const data = await api("/schedules");
    renderSchedules(data.schedules || []);
  } catch (e) {
    /* a viewer cannot see schedules; nothing to report */
  }
}

async function runSchedule(id) {
  try {
    const result = await api("/schedules/" + encodeURIComponent(id) + "/run", { method: "POST" });
    toast("архивов: " + result.ran + ", ошибок: " + result.failed);
  } catch (e) {
    toast(e.message, true);
  }
  await loadBackups();
  loadTasks().catch(() => {});
}

async function deleteSchedule(id) {
  if (!window.confirm("Удалить расписание?")) return;
  try {
    await api("/schedules/" + encodeURIComponent(id), { method: "DELETE" });
    toast("расписание удалено");
  } catch (e) {
    toast(e.message, true);
  }
  await loadSchedules();
}

function renderBackupTarget(target) {
  const node = document.getElementById("backup-target");
  if (!node) return;
  if (!target) {
    node.textContent = "";
    return;
  }
  const parts = ["каталог копий: " + target.path];
  if (target.total_bytes) {
    parts.push((target.free_bytes / 1024 ** 3).toFixed(1) + " из " + (target.total_bytes / 1024 ** 3).toFixed(0) + " ГиБ свободно");
  }
  if (!target.writable) parts.push("⚠ недоступен для записи: " + (target.message || ""));
  node.textContent = parts.join(" · ");
}

async function backupVM(name) {
  try {
    const archive = await api("/vms/" + encodeURIComponent(name) + "/backup", { method: "POST" });
    toast("копия создана: " + archive.file);
  } catch (e) {
    toast(e.message, true);
  }
  await loadBackups();
  loadTasks().catch(() => {});
}

async function verifyBackup(file) {
  toast("проверяю архив, это занимает несколько секунд…");
  try {
    const result = await api("/backups/" + encodeURIComponent(file) + "/verify", { method: "POST" });
    toast(result.ok ? "копия восстановима: " + result.message : "проверка не прошла: " + result.message, !result.ok);
  } catch (e) {
    toast(e.message, true);
  }
  await loadBackups();
  loadTasks().catch(() => {});
}

async function restoreBackup(archive) {
  const name = window.prompt("Имя новой машины:", archive.vm + "-restored");
  if (!name) return;
  try {
    await api("/backups/" + encodeURIComponent(archive.file) + "/restore", {
      method: "POST",
      body: JSON.stringify({ name: name }),
    });
    toast("восстановлено: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
  await loadBackups();
}

async function deleteBackup(file) {
  if (!window.confirm("Удалить архив " + file + "?")) return;
  try {
    await api("/backups/" + encodeURIComponent(file), { method: "DELETE" });
    toast("архив удалён");
  } catch (e) {
    toast(e.message, true);
  }
  await loadBackups();
  loadTasks().catch(() => {});
}

// --- actions ---------------------------------------------------------------

async function loadHost() {
  try {
    const host = await api("/host");
    const free = host.disk_free_bytes ? (host.disk_free_bytes / 1024 ** 3).toFixed(1) + " ГиБ свободно" : "";
    document.getElementById("hostmeta").textContent =
      [host.name, "backend: " + host.backend, free].filter(Boolean).join(" · ");
  } catch (e) {
    document.getElementById("hostmeta").textContent = "нет связи с control plane";
  }
}

async function loadVMs() {
  const data = await api("/vms");
  state.vms = data.vms || [];
  renderVMs();
}

async function loadTemplates() {
  const data = await api("/templates");
  state.templates = data.templates || [];
  renderTemplates();
}

// loadISOs reads the media library, which the create form and the ISO tab share.
async function loadISOs() {
  try {
    const data = await api("/isos");
    state.isos = data.isos || [];
  } catch (e) {
    state.isos = [];
  }
  renderISOs();
  fillISOSelect();
}

// fillISOSelect offers the library in the create form.
function fillISOSelect() {
  const select = document.getElementById("iso-select");
  if (!select) return;
  const previous = select.value;
  select.replaceChildren(el("option", { value: "", text: "— без ISO —" }));
  for (const iso of state.isos || []) {
    select.append(el("option", {
      value: iso.name,
      text: iso.name + " · " + Math.round(iso.size / 1024 / 1024) + " МиБ",
    }));
  }
  if (previous) select.value = previous;
}

// renderISOs draws the library table.
function renderISOs() {
  const body = document.getElementById("isos-body");
  if (!body) return;
  const list = state.isos || [];
  const empty = document.getElementById("isos-empty");
  if (empty) empty.classList.toggle("hidden", list.length > 0);
  body.replaceChildren();
  for (const iso of list) {
    body.append(el("tr", {},
      el("td", { class: "mono", text: iso.name }),
      el("td", { text: Math.round(iso.size / 1024 / 1024) + " МиБ" }),
      el("td", { class: "mono small", text: (iso.sha256 || "").slice(0, 12) }),
      el("td", { text: (iso.uploaded_at || "").slice(0, 19).replace("T", " ") }),
      el("td", {}, el("button", {
        class: "small ghost",
        text: "Удалить",
        onclick: () => deleteISO(iso.name),
      }))
    ));
  }
}

// deleteISO removes an image; the server refuses while a machine uses it.
async function deleteISO(name) {
  if (!window.confirm("Удалить образ " + name + "?")) return;
  try {
    await api("/isos/" + encodeURIComponent(name), { method: "DELETE" });
    toast("образ удалён: " + name);
    await loadISOs();
  } catch (e) {
    toast(e.message, true);
  }
}

// loadHostBridges fills the create form with the bridges the panel itself made:
// that is where a VLAN lives, and libvirt can attach a guest to it directly.
async function loadHostBridges() {
  const select = document.getElementById("bridge-select");
  if (!select) return;
  try {
    const data = await api("/host/interfaces");
    const managed = data.managed || [];
    const previous = select.value;
    select.replaceChildren(el("option", { value: "", text: "— через сеть libvirt —" }));
    state.hostBridges = [];
    for (const cfg of managed) {
      if (cfg.kind !== "bridge") continue;
      state.hostBridges.push(cfg.name);
      select.append(el("option", { value: cfg.name, text: "мост " + cfg.name }));
    }
    if (previous) select.value = previous;
  } catch (e) {
    /* a viewer may not read host interfaces; the select stays empty */
  }
}

// fillUplinks offers the physical adapters a port group can be built on. The
// links that carry the host's own address are marked and refused by the server.
function fillUplinks() {
  const select = document.getElementById("uplink-select");
  if (!select) return;
  const previous = select.value;
  select.replaceChildren();
  const mgmt = state.managementPorts || [];
  for (const iface of state.hostInterfaces || []) {
    if ((iface.master || "") !== "") continue; // already a port of something
    if (!/^[a-z]/.test(iface.name)) continue; // skip lo and other odd names
    const marked = mgmt.includes(iface.name) ? " · управление" : "";
    select.append(el("option", {
      value: iface.name,
      text: iface.name + (iface.state === "UP" ? "" : " · down") + marked,
    }));
  }
  if (previous) select.value = previous;
}

// createPortGroup is the ESXi-style action: uplink + VLAN, one step.
async function createPortGroup(event) {
  event.preventDefault();
  const form = event.target;
  const f = form.elements;
  const payload = {
    name: f["name"].value.trim(),
    uplink: f["uplink"].value,
    vlan: Number(f["vlan"].value) || 0,
  };
  try {
    const created = await api("/portgroups", { method: "POST", body: JSON.stringify(payload) });
    toast("сеть " + created.name + " создана на " + created.uplink +
      (created.vlan ? " (VLAN " + created.vlan + ")" : " (без тега)"));
    form.reset();
    await loadNetworks();
    await loadHostBridges();
  } catch (e) {
    toast(e.message, true);
  }
}

async function loadNetworks() {
  const data = await api("/networks");
  state.networks = data.networks || [];
  renderNetworks();
}

async function loadDatastores() {
  const data = await api("/datastores");
  state.datastores = data.datastores || [];
  renderDatastores();
}

async function loadTasks() {
  const data = await api("/tasks?limit=100");
  renderTasks(data.tasks || []);
}

// The panel only reports that a release exists and how to install it: the
// install itself needs root and restarts the service, so it stays a deliberate
// action on the host, not a button that can brick a running panel.
async function loadUpdate() {
  const badge = document.getElementById("update-badge");
  if (!badge) return;
  try {
    const data = await api("/update");
    if (!data.available) {
      badge.classList.add("hidden");
      return;
    }
    badge.textContent = "обновление " + data.latest;
    badge.classList.remove("hidden");
    badge.title = "Доступна версия " + data.latest + " (сейчас " + data.current + ").\n" +
      "Установка: sudo atom-virt -update";
    badge.onclick = () => toast("Установка: sudo atom-virt -update (сервис перезапустится)");
    badge.style.cursor = "pointer";
  } catch (e) {
    badge.classList.add("hidden");
  }
}

// The maintenance mode is a deliberate state, so the panel shows it as a banner
// rather than a subtle checkbox: while it is on, nothing can be started.
async function loadMaintenance() {
  const button = document.getElementById("maint-toggle");
  if (!button) return;
  try {
    const data = await api("/host/maintenance");
    button.textContent = data.enabled ? "Завершить обслуживание" : "Режим обслуживания";
    button.classList.toggle("danger", !!data.enabled);
    if (data.enabled) {
      const box = document.getElementById("alerts");
      const note = el("div", { class: "alert warning" },
        el("strong", { text: "обслуживание: " }),
        el("span", { text: data.reason || "новые запуски машин запрещены" })
      );
      box.append(note);
      box.classList.remove("hidden");
    }
  } catch (e) {
    /* a viewer cannot read it; nothing to show */
  }
}

async function toggleMaintenance() {
  try {
    const current = await api("/host/maintenance");
    let reason = "";
    if (!current.enabled) {
      reason = window.prompt("Причина обслуживания (видна в журнале)", "работы на хосте") || "";
      if (reason === "") return;
    }
    await api("/host/maintenance", {
      method: "POST",
      body: JSON.stringify({ enabled: !current.enabled, reason: reason }),
    });
    toast(current.enabled ? "обслуживание завершено" : "хост в режиме обслуживания");
    await loadAll();
  } catch (e) {
    toast(e.message, true);
  }
}

// loadPCI lists the host devices available for passthrough and who owns them.
async function loadPCI() {
  const body = document.getElementById("pci-body");
  if (!body) return;
  try {
    const data = await api("/host/pci");
    const devices = data.devices || [];
    body.replaceChildren();
    document.getElementById("pci-empty").classList.toggle("hidden", devices.length > 0);
    document.getElementById("pci-iommu").textContent = data.iommu ? "IOMMU включён" : "IOMMU не обнаружен";
    for (const d of devices) {
      body.append(el("tr", {},
        el("td", { class: "mono", text: d.address }),
        el("td", { text: (d.class_label || d.class) + (d.passthrough ? "" : " · мост") }),
        el("td", { class: "mono", text: d.driver || "—" }),
        el("td", { text: d.iommu_group ? String(d.iommu_group) : "—" }),
        el("td", { text: d.attached_to || "—" })
      ));
    }
  } catch (e) {
    /* a viewer sees an empty table; the inventory is read-only anyway */
  }
}

async function loadAll() {
  try {
    await Promise.all([loadHost(), loadVMs(), loadTemplates(), loadInstanceTypes(), loadNetworks(), loadHostBridges(), loadISOs(), loadDatastores(), loadTasks()]);
    await loadAlerts();
    await loadMaintenance();
    await loadPCI();
    await loadUpdate();
  } catch (e) {
    toast(e.message, true);
  }
}

// loadInstanceTypes keeps the size catalog for the create form. It is optional:
// a failure only means the form falls back to the template's numbers.
async function loadInstanceTypes() {
  try {
    const data = await api("/instancetypes");
    state.instanceTypes = data.instance_types || [];
  } catch (e) {
    state.instanceTypes = [];
  }
}

// Alerts are computed by the server; the panel only shows them. Anything
// critical is worth a strip above the dashboard, because a lost datastore or a
// full backup target is exactly what an operator must not discover later.
async function loadAlerts() {
  const box = document.getElementById("alerts");
  if (!box) return;
  try {
    const data = await api("/alerts");
    const list = data.alerts || [];
    box.replaceChildren();
    box.classList.toggle("hidden", list.length === 0);
    for (const a of list) {
      box.append(el("div", { class: "alert " + (a.level === "critical" ? "critical" : "warning") },
        el("strong", { text: a.kind + " · " + a.target + ": " }),
        el("span", { text: a.message })
      ));
    }
  } catch (e) {
    box.classList.add("hidden");
  }
}

async function vmAction(name, action) {
  try {
    await api("/vms/" + encodeURIComponent(name) + "/" + action, { method: "POST" });
    toast(name + ": " + action);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function removeVM(name) {
  if (!window.confirm("Удалить " + name + " вместе с диском?")) return;
  try {
    await api("/vms/" + encodeURIComponent(name), { method: "DELETE" });
    toast("удалена: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function cloneVM(name) {
  const target = window.prompt("Имя клона для " + name + ":", name + "-copy");
  if (!target) return;
  try {
    await api("/vms/" + encodeURIComponent(name) + "/clone", {
      method: "POST",
      body: JSON.stringify({ name: target }),
    });
    toast("клон создан: " + target);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function makeTemplate(name) {
  const tpl = window.prompt("Имя шаблона из " + name + ":", name + "-tpl");
  if (!tpl) return;
  try {
    await api("/vms/" + encodeURIComponent(name) + "/template", {
      method: "POST",
      body: JSON.stringify({ name: tpl }),
    });
    toast("шаблон создан: " + tpl);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

let snapVM = null;

async function openSnapshots(name) {
  snapVM = name;
  document.getElementById("snap-title").textContent = "Снапшоты · " + name;
  document.getElementById("snap-overlay").classList.remove("hidden");
  await loadSnapshots();
}

function closeSnapshots() {
  snapVM = null;
  document.getElementById("snap-overlay").classList.add("hidden");
}

async function loadSnapshots() {
  if (!snapVM) return;
  const body = document.getElementById("snap-body");
  try {
    const data = await api("/vms/" + encodeURIComponent(snapVM) + "/snapshots");
    const snaps = data.snapshots || [];
    body.replaceChildren();
    document.getElementById("snap-empty").classList.toggle("hidden", snaps.length > 0);

    for (const s of snaps) {
      const when = s.created_at ? new Date(s.created_at).toLocaleString() : "—";
      body.append(el("tr", {},
        el("td", { class: "mono", text: s.name }),
        el("td", { class: "mono", text: when }),
        el("td", { text: s.memory ? "да" : "—" }),
        el("td", { text: s.current ? "текущий" : "—" }),
        el("td", { class: "actions" },
          el("button", { class: "small ghost", text: "Откатить", onclick: () => revertSnapshot(s.name) }),
          el("button", { class: "small danger", text: "Удалить", onclick: () => deleteSnapshot(s.name) })
        )
      ));
    }
  } catch (e) {
    toast(e.message, true);
  }
}

async function createSnapshot() {
  if (!snapVM) return;
  const name = window.prompt("Имя снапшота:", "snap-" + Date.now());
  if (!name) return;

  const payload = {
    name: name,
    memory: document.getElementById("snap-memory").checked,
    quiesce: document.getElementById("snap-quiesce").checked,
  };
  try {
    await api("/vms/" + encodeURIComponent(snapVM) + "/snapshots", {
      method: "POST",
      body: JSON.stringify(payload),
    });
    toast("снапшот создан: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadSnapshots();
  loadTasks().catch(() => {});
}

async function revertSnapshot(name) {
  if (!snapVM) return;
  const ok = window.confirm(
    "Откатить " + snapVM + " на снапшот " + name + "?\n\nТекущее состояние машины будет потеряно."
  );
  if (!ok) return;
  try {
    await api("/vms/" + encodeURIComponent(snapVM) + "/snapshots/" + encodeURIComponent(name) + "/revert", {
      method: "POST",
    });
    toast("откат выполнен: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadSnapshots();
  loadVMs().catch(() => {});
  loadTasks().catch(() => {});
}

async function deleteSnapshot(name) {
  if (!snapVM) return;
  if (!window.confirm("Удалить снапшот " + name + "?")) return;
  try {
    await api("/vms/" + encodeURIComponent(snapVM) + "/snapshots/" + encodeURIComponent(name), {
      method: "DELETE",
    });
    toast("снапшот удалён: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadSnapshots();
  loadTasks().catch(() => {});
}

async function attachDatastore(name) {
  try {
    await api("/datastores/" + encodeURIComponent(name) + "/attach", { method: "POST" });
    toast("подключено: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function removeDatastore(name) {
  if (!window.confirm("Отключить и удалить хранилище " + name + "?")) return;
  try {
    await api("/datastores/" + encodeURIComponent(name), { method: "DELETE" });
    toast("хранилище удалено: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function removeNetwork(name) {
  if (!window.confirm("Удалить сеть " + name + "?")) return;
  try {
    await api("/networks/" + encodeURIComponent(name), { method: "DELETE" });
    toast("сеть удалена: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

async function removeTemplate(name) {
  if (!window.confirm("Удалить шаблон " + name + "?")) return;
  try {
    await api("/templates/" + encodeURIComponent(name), { method: "DELETE" });
    toast("шаблон удалён: " + name);
  } catch (e) {
    toast(e.message, true);
  }
  await loadAll();
}

let consoleSession = null;

async function openConsole(name) {
  const overlay = document.getElementById("console-overlay");
  const canvas = document.getElementById("console-canvas");
  const status = document.getElementById("console-status");
  document.getElementById("console-title").textContent = "Консоль · " + name;
  status.textContent = "подключение…";

  const scheme = location.protocol === "https:" ? "wss://" : "ws://";
  const ticket = await socketTicket();
  const url = scheme + location.host + "/api/v1/vms/" + encodeURIComponent(name) + "/console/ws" +
    (ticket ? "?ticket=" + encodeURIComponent(ticket) : "");

  if (consoleSession) {
    consoleSession.close();
    consoleSession = null;
  }
  overlay.classList.remove("hidden");

  consoleSession = new ConsoleSession(canvas, url, (state, message) => {
    status.textContent = message;
    if (state === "error") toast(message, true);
  });
  consoleSession.bindInput();
  consoleSession.open();
  canvas.focus();
}

function closeConsole() {
  if (consoleSession) {
    consoleSession.close();
    consoleSession = null;
  }
  document.getElementById("console-overlay").classList.add("hidden");
}

// --- forms and tabs --------------------------------------------------------

const TABS = ["vms", "net", "storage", "backups", "hostnet", "host", "templates", "tasks", "users"];

function showTab(name) {
  if (TABS.indexOf(name) === -1) name = "vms";
  document.querySelectorAll(".tab").forEach((t) => t.classList.toggle("active", t.dataset.tab === name));
  for (const key of TABS) {
    document.getElementById("tab-" + key).classList.toggle("hidden", key !== name);
  }
  if (name === "host") {
    // Charts created while hidden have no width; measure them once visible.
    for (const key of Object.keys(charts)) {
      charts[key].resize();
      charts[key].draw();
    }
  }
  if (name === "hostnet") {
    loadInterfaces();
    refreshPending();
  }
  if (name === "backups") loadBackups();
  if (name === "users") loadUsers();
  if (name === "tasks") loadTasks().catch((e) => toast(e.message, true));
}

// fillSelect replaces the options of a select with the given values.
function fillSelect(select, values) {
  const previous = select.value;
  select.replaceChildren();
  for (const value of values) {
    select.append(el("option", { value: value, text: value }));
  }
  if (previous && values.includes(previous)) select.value = previous;
}

// hotplugVM grows a running machine without a reboot. The ceiling is fixed when
// the machine was defined, so the prompt shows it instead of letting the server
// answer with a refusal after the fact.
async function hotplugVM(vm) {
  const maxCPU = vm.max_vcpus || vm.vcpus;
  const maxMem = vm.max_memory_mib || vm.memory_mib;
  const vcpus = window.prompt(
    "vCPU (сейчас " + vm.vcpus + ", потолок " + maxCPU + ")", String(vm.vcpus));
  if (vcpus === null) return;
  const memory = window.prompt(
    "Память, МиБ (сейчас " + vm.memory_mib + ", потолок " + maxMem + ")", String(vm.memory_mib));
  if (memory === null) return;
  try {
    await api("/vms/" + encodeURIComponent(vm.name) + "/hotplug", {
      method: "POST",
      body: JSON.stringify({ vcpus: Number(vcpus) || 0, memory_mib: Number(memory) || 0 }),
    });
    toast("ресурсы машины " + vm.name + " изменены");
    await loadAll();
  } catch (e) {
    toast(e.message, true);
  }
}

// runStrategySelect is the quick switch for what the panel may do on its own:
// nothing, start with the host, or restart after a crash.
function runStrategySelect(vm) {
  const options = [
    ["manual", "вручную"],
    ["always", "всегда"],
    ["once", "при загрузке"],
    ["halted", "не запускать"],
    ["rerun-on-failure", "перезапуск при сбое"],
  ];
  const select = el("select", { class: "small", title: "стратегия запуска" });
  for (const [value, label] of options) {
    select.append(el("option", { value, text: label }));
  }
  select.value = vm.run_strategy || "manual";
  select.onchange = async () => {
    try {
      await api("/vms/" + encodeURIComponent(vm.name) + "/runstrategy", {
        method: "PUT",
        body: JSON.stringify({ strategy: select.value }),
      });
      toast("стратегия " + vm.name + ": " + select.value);
      await loadAll();
    } catch (e) {
      toast(e.message, true);
      select.value = vm.run_strategy || "manual";
    }
  };
  return select;
}

// dumpVM asks the server for a memory dump of a running machine. The size is
// the guest's memory, so the confirmation says so instead of surprising anyone.
async function dumpVM(vm) {
  if (!window.confirm("Снять дамп памяти " + vm.name + " (~" + vm.memory_mib + " МиБ)?")) return;
  try {
    const data = await api("/vms/" + encodeURIComponent(vm.name) + "/dump", { method: "POST" });
    toast("дамп: " + data.path);
  } catch (e) {
    toast(e.message, true);
  }
}

// renderNICEditor shows every network card of the machine with its own network
// and bridge pickers. The first row is the primary card; its MAC is displayed but
// never edited, because a VLAN move must not look like a new machine to the guest.
function renderNICEditor(vm) {
  const box = document.getElementById("nic-editor");
  if (!box) return;
  box.replaceChildren();
  const nics = vm.interfaces || [];
  nics.forEach((nic, index) => {
    box.append(nicRow(nic, index));
  });
  const add = el("button", {
    type: "button",
    class: "small ghost",
    text: "Добавить карту",
    onclick: () => box.insertBefore(nicRow({}, nics.length), add),
  });
  box.append(add);
}

// nicRow builds one editable network card.
function nicRow(nic, index) {
  const row = el("div", { class: "row nic-row" });
  row.dataset.mac = nic.mac || "";
  row.append(el("span", {
    class: "mono small",
    text: (index === 0 ? "основная · " : "") + (nic.mac || "новая"),
  }));

  const networks = el("select", { class: "small" });
  networks.append(el("option", { value: "", text: "— сеть —" }));
  for (const n of state.networks || []) {
    networks.append(el("option", { value: n.name, text: n.name }));
  }
  const bridges = el("select", { class: "small" });
  bridges.append(el("option", { value: "", text: "— мост —" }));
  for (const b of state.hostBridges || []) {
    bridges.append(el("option", { value: b, text: b }));
  }
  if (nic.network) networks.value = nic.network;
  if (nic.bridge) bridges.value = nic.bridge;

  // Picking one clears the other: a card attaches either to a libvirt network or
  // to a host bridge, never both.
  networks.onchange = () => {
    if (networks.value) bridges.value = "";
  };
  bridges.onchange = () => {
    if (bridges.value) networks.value = "";
  };

  row.append(networks, bridges);
  row.append(el("button", {
    type: "button",
    class: "small ghost",
    text: "Убрать",
    onclick: () => row.remove(),
  }));
  return row;
}

// collectNICs reads the editor back into the API shape.
function collectNICs() {
  const box = document.getElementById("nic-editor");
  if (!box) return null;
  const rows = Array.from(box.querySelectorAll(".nic-row"));
  const nics = [];
  for (const row of rows) {
    const [networks, bridges] = row.querySelectorAll("select");
    // A row left empty is a mistake, not an instruction: dropping it keeps the
    // "detach everything" meaning for an actually empty editor.
    if (!networks.value && !bridges.value) continue;
    nics.push({ network: networks.value, bridge: bridges.value, mac: row.dataset.mac || "" });
  }
  return nics;
}

// renderDiskEditor shows the machine's disks. The boot disk is fixed; extra disks
// can be removed and new ones added with a size, which the server turns into a
// fresh image in the datastore.
function renderDiskEditor(vm) {
  const box = document.getElementById("disk-editor");
  if (!box) return;
  box.replaceChildren();
  const disks = vm.disks || [];
  disks.forEach((disk, index) => box.append(diskRow(disk, index)));
  const add = el("button", {
    type: "button",
    class: "small ghost",
    text: "Добавить диск",
    onclick: () => box.insertBefore(newDiskRow(), add),
  });
  box.append(add);
}

// diskRow is one existing disk; the boot disk has no remove action.
function diskRow(disk, index) {
  const row = el("div", { class: "row disk-row" });
  row.dataset.path = disk.path || "";
  const label = (index === 0 ? "загрузочный · " : "") + (disk.target || "") +
    " · " + baseName(disk.path);
  row.append(el("span", { class: "mono small", text: label }));
  if (index > 0) {
    row.append(el("button", {
      type: "button",
      class: "small ghost",
      text: "Убрать",
      onclick: () => row.remove(),
    }));
  }
  return row;
}

// newDiskRow is a disk that does not exist yet: only its size is needed.
function newDiskRow() {
  const row = el("div", { class: "row disk-row" });
  row.dataset.path = "";
  row.append(
    el("span", { class: "small", text: "новый диск" }),
    el("input", { type: "number", min: "1", max: "65536", class: "small", placeholder: "ГиБ" }),
    el("button", {
      type: "button",
      class: "small ghost",
      text: "Убрать",
      onclick: () => row.remove(),
    })
  );
  return row;
}

// collectDisks reads the editor back: existing disks keep their path, new ones
// report a size.
function collectDisks() {
  const box = document.getElementById("disk-editor");
  if (!box) return null;
  const out = [];
  for (const row of Array.from(box.querySelectorAll(".disk-row"))) {
    if (row.dataset.path) {
      out.push({ path: row.dataset.path });
      continue;
    }
    const input = row.querySelector('input[type="number"]');
    const size = Number(input ? input.value : 0) || 0;
    if (size > 0) out.push({ size_gib: size });
  }
  return out;
}

function baseName(path) {
  return (path || "").split(/[\\/]/).pop();
}

function openEditVM(vm) {
  editing = vm;
  const form = document.getElementById("editvm");
  document.getElementById("editvm-title").textContent = "Изменить · " + vm.name;
  form.elements["memory_mib"].value = vm.memory_mib || 1024;
  form.elements["vcpus"].value = vm.vcpus || 1;
  form.elements["iso"].value = vm.iso || "";
  form.elements["autostart"].checked = !!vm.autostart;
  form.elements["start_order"].value = vm.start_order || 0;
  form.elements["start_delay"].value = vm.start_delay_seconds || 0;
  form.elements["pci"].value = (vm.hostdevices || []).join(", ");
  renderDiskEditor(vm);
  renderNICEditor(vm);
  form.elements["cpu_quota_percent"].value = vm.cpu_quota_percent || 0;
  form.elements["mem_hard_limit_mib"].value = vm.mem_hard_limit_mib || 0;
  form.classList.remove("hidden");
  form.scrollIntoView({ behavior: "smooth", block: "center" });
}

// resizeDisk grows the boot disk. qemu-img refuses to shrink without an extra
// flag, so a smaller number is an error from the tool, not a silent truncation.
async function resizeDisk(vm) {
  const answer = window.prompt("Новый размер диска " + vm.name + ", ГиБ", "20");
  if (answer === null) return;
  const size = Number(answer);
  if (!size || size < 1) {
    toast("нужен размер в ГиБ", true);
    return;
  }
  try {
    await api("/vms/" + encodeURIComponent(vm.name) + "/resize", {
      method: "POST",
      body: JSON.stringify({ size_gib: size }),
    });
    toast("диск расширен до " + size + " ГиБ; внутри гостя нужен growpart + resize2fs");
    await loadAll();
  } catch (e) {
    toast(e.message, true);
  }
}

function bindForms() {
  const maint = document.getElementById("maint-toggle");
  if (maint) maint.onclick = () => toggleMaintenance();
  const newVM = document.getElementById("newvm");
  document.getElementById("newvmtoggle").onclick = () => {
    newVM.classList.remove("hidden");
  };
  document.getElementById("newvmcancel").onclick = () => newVM.classList.add("hidden");

  newVM.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newVM.elements;
    const payload = {
      name: f["name"].value.trim(),
      template: f["template"].value,
      memory_mib: Number(f["memory_mib"].value) || 0,
      vcpus: Number(f["vcpus"].value) || 0,
      disk_gib: Number(f["disk_gib"].value) || 0,
      network: f["bridge"] && f["bridge"].value ? "" : f["network"].value,
      bridge: f["bridge"] ? f["bridge"].value : "",
      iso: (f["iso"] ? f["iso"].value : "") || (f["iso_path"] ? f["iso_path"].value.trim() : ""),
      datastore: f["datastore"].value,
      description: f["description"].value.trim(),
      // Empty means "take the template's shape": the server treats it that way.
      instance_type: f["instance_type"] ? f["instance_type"].value : "",
    };
    try {
      await api("/vms", { method: "POST", body: JSON.stringify(payload) });
      toast("создана: " + payload.name);
      newVM.reset();
      newVM.classList.add("hidden");
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  const editVM = document.getElementById("editvm");
  document.getElementById("editvmcancel").onclick = () => editVM.classList.add("hidden");

  editVM.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = editVM.elements;
    const vm = editing;
    if (!vm) {
      editVM.classList.add("hidden");
      return;
    }
    // The lists are sent in full: the server treats a missing key as "keep" and
    // an empty list as "detach everything", so the panel always states exactly
    // what the machine should end up with.
    const payload = {
      memory_mib: Number(f["memory_mib"].value) || 0,
      vcpus: Number(f["vcpus"].value) || 0,
      iso: f["iso"].value.trim(),
      // Always stated explicitly: the server reads an absent key as "keep the
      // devices", and the panel shows the full desired list.
      pci: f["pci"].value.split(",").map((s) => s.trim()).filter(Boolean),
      cpu_quota_percent: Number(f["cpu_quota_percent"].value) || 0,
      mem_hard_limit_mib: Number(f["mem_hard_limit_mib"].value) || 0,
    };
    // The editors are the source of truth for disks and network cards: an empty
    // list really means "remove everything extra", so it is sent explicitly.
    const disks = collectDisks();
    if (disks) payload.extra_disks = disks;
    const nics = collectNICs();
    if (nics) payload.nics = nics;
    try {
      await api("/vms/" + encodeURIComponent(vm.name), { method: "PUT", body: JSON.stringify(payload) });
      // Boot policy is a separate call: it is not hardware, and it does not
      // require the machine to be stopped.
      await api("/vms/" + encodeURIComponent(vm.name) + "/autostart", {
        method: "POST",
        body: JSON.stringify({
          enabled: f["autostart"].checked,
          order: Number(f["start_order"].value) || 0,
          delay_seconds: Number(f["start_delay"].value) || 0,
        }),
      });
      toast("конфигурация обновлена: " + vm.name);
      editVM.reset();
      editVM.classList.add("hidden");
      editing = null;
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  const importVM = document.getElementById("importvm");
  document.getElementById("importtoggle").onclick = () => {
    fillSelect(document.getElementById("import-network-select"), state.networks.map((n) => n.name));
    fillSelect(document.getElementById("import-datastore-select"), state.datastores.map((d) => d.name));
    importVM.classList.remove("hidden");
  };
  document.getElementById("importcancel").onclick = () => importVM.classList.add("hidden");
  importVM.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = importVM.elements;
    const background = f["async"].checked;
    try {
      await api("/vms/import" + (background ? "?async=1" : ""), {
        method: "POST",
        body: JSON.stringify({
          name: f["name"].value.trim(),
          source: f["source"].value.trim(),
          memory_mib: Number(f["memory_mib"].value) || 0,
          vcpus: Number(f["vcpus"].value) || 0,
          network: f["network"].value,
          datastore: f["datastore"].value,
          verify: f["verify"].checked,
        }),
      });
      toast(background
        ? "импорт запущен в фоне: смотрите журнал"
        : "импортирована: " + f["name"].value.trim());
      importVM.reset();
      importVM.classList.add("hidden");
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  const newTpl = document.getElementById("newtpl");
  document.getElementById("newtpltoggle").onclick = () => newTpl.classList.remove("hidden");
  document.getElementById("newtplcancel").onclick = () => newTpl.classList.add("hidden");

  newTpl.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newTpl.elements;
    const payload = {
      name: f["name"].value.trim(),
      base_image: f["base_image"].value.trim(),
      iso: f["iso"].value.trim(),
      firmware: f["firmware"].value,
      secure_boot: f["secure_boot"].checked,
      tpm: f["tpm"].checked,
      pin_cpus: f["pin_cpus"].value.trim(),
      numa_node: f["numa_node"].value.trim(),
      hugepages: f["hugepages"].checked,
      memory_mib: Number(f["memory_mib"].value) || 0,
      vcpus: Number(f["vcpus"].value) || 0,
      disk_gib: Number(f["disk_gib"].value) || 0,
      description: f["description"].value.trim(),
    };
    try {
      await api("/templates", { method: "POST", body: JSON.stringify(payload) });
      toast("шаблон добавлен: " + payload.name);
      newTpl.reset();
      newTpl.classList.add("hidden");
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  const newNet = document.getElementById("newnet");
  document.getElementById("newnettoggle").onclick = () => newNet.classList.remove("hidden");
  document.getElementById("newnetcancel").onclick = () => newNet.classList.add("hidden");

  newNet.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newNet.elements;
    const payload = {
      name: f["name"].value.trim(),
      type: f["type"].value,
      subnet: f["subnet"].value.trim(),
      gateway: f["gateway"].value.trim(),
      bridge: f["bridge"].value.trim(),
      vlan: Number(f["vlan"].value) || 0,
    };
    try {
      await api("/networks", { method: "POST", body: JSON.stringify(payload) });
      toast("сеть создана: " + payload.name);
      newNet.reset();
      newNet.classList.add("hidden");
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  const newDs = document.getElementById("newds");
  document.getElementById("newdstoggle").onclick = () => newDs.classList.remove("hidden");
  document.getElementById("newdscancel").onclick = () => newDs.classList.add("hidden");

  newDs.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newDs.elements;
    const payload = {
      name: f["name"].value.trim(),
      kind: f["kind"].value,
      portal: f["portal"].value.trim(),
      target: f["target"].value.trim(),
      lun: Number(f["lun"].value) || 0,
      wwid: f["wwid"].value.trim(),
      path: f["path"].value.trim(),
      require_mount: f["require_mount"].checked,
    };
    try {
      await api("/datastores", { method: "POST", body: JSON.stringify(payload) });
      toast("хранилище добавлено: " + payload.name);
      newDs.reset();
      newDs.classList.add("hidden");
      await loadAll();
    } catch (e) {
      toast(e.message, true);
    }
  });

  document.getElementById("ifrefresh").onclick = () => {
    loadInterfaces();
    refreshPending();
  };
  document.getElementById("backups-refresh").onclick = () => loadBackups();

  const newSch = document.getElementById("newsch");
  document.getElementById("newschtoggle").onclick = () => newSch.classList.remove("hidden");
  document.getElementById("newschcancel").onclick = () => newSch.classList.add("hidden");
  newSch.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newSch.elements;
    const vms = f["vms"].value.split(",").map((s) => s.trim()).filter(Boolean);
    const days = f["days"].value.split(",").map((s) => s.trim().toLowerCase()).filter(Boolean);
    try {
      await api("/schedules", {
        method: "POST",
        body: JSON.stringify({
          name: f["name"].value.trim(),
          vms: vms,
          every: f["every"].value.trim(),
          at: f["at"].value.trim(),
          days: days,
          keep: Number(f["keep"].value) || 0,
          verify: f["verify"].checked,
          enabled: true,
        }),
      });
      toast("расписание создано");
      newSch.reset();
      newSch.classList.add("hidden");
      await loadSchedules();
    } catch (e) {
      toast(e.message, true);
    }
  });
  document.getElementById("net-plan").onclick = previewNet;
  document.getElementById("net-apply").onclick = applyNet;
  document.getElementById("tx-confirm").onclick = () => decideTx("confirm");
  document.getElementById("tx-rollback").onclick = () => decideTx("rollback");

  document.getElementById("console-close").onclick = closeConsole;
  document.getElementById("snap-close").onclick = closeSnapshots;
  document.getElementById("snap-new").onclick = createSnapshot;
  document.getElementById("console-cad").onclick = () => {
    if (consoleSession) consoleSession.sendCtrlAltDel();
  };
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape") closeConsole();
  });

  const newUser = document.getElementById("newuser");
  document.getElementById("newusertoggle").onclick = () => newUser.classList.remove("hidden");
  document.getElementById("newusercancel").onclick = () => newUser.classList.add("hidden");

  newUser.addEventListener("submit", async (event) => {
    event.preventDefault();
    const f = newUser.elements;
    try {
      await api("/users", {
        method: "POST",
        body: JSON.stringify({
          name: f["name"].value.trim(),
          role: f["role"].value,
          password: f["password"].value,
        }),
      });
      toast("пользователь создан");
      newUser.reset();
      newUser.classList.add("hidden");
      await loadUsers();
    } catch (e) {
      toast(e.message, true);
    }
  });

  document.querySelectorAll(".tab").forEach((tab) => {
    tab.addEventListener("click", () => {
      showTab(tab.dataset.tab);
      history.replaceState(null, "", "#" + tab.dataset.tab);
    });
  });

  document.getElementById("refresh").onclick = () => loadAll();
}

bindForms();
bindLogin();
initCharts();
showTab((location.hash || "").replace("#", ""));

loadMe().then(() => {
  if (authRequired && !currentUser) return; // waiting for the login form
  connectStream();
  loadAll();
  // A change applied before the page was reloaded may still be waiting.
  refreshPending();
});
setInterval(() => {
  loadHost();
  loadVMs().catch(() => {});
}, 10000);
