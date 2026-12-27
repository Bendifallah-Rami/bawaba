// The dashboard. All text from the server goes through h(), which never reads
// it as HTML, so a tenant called "<script>" is only a strange name.

const $ = (id) => document.getElementById(id);

// h creates an element: h("td", { class: "number" }, "12").
function h(tag, attributes = {}, ...children) {
  const svg = ["svg", "g", "rect", "line", "path", "text"].includes(tag);
  const element = svg ? document.createElementNS("http://www.w3.org/2000/svg", tag) : document.createElement(tag);
  for (const [name, value] of Object.entries(attributes)) {
    if (name.startsWith("on")) element.addEventListener(name.slice(2), value);
    else if (value === true) element.setAttribute(name, "");
    else if (value !== false && value != null) element.setAttribute(name, value);
  }
  element.append(...children.filter((child) => child != null));
  return element;
}

// --- numbers and dates ---

const count = (n) => Number(n).toLocaleString("en-US");
const compact = (n) => (n < 10000 ? count(n) : Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 1 }).format(n));

// One request can cost $0.000014, so small amounts keep 2 useful digits.
function usd(amount) {
  const n = Number(amount);
  if (n === 0) return "$0";
  const digits = n >= 0.995 ? 2 : Math.min(12, 1 - Math.floor(Math.log10(n)));
  return "$" + n.toLocaleString("en-US", { minimumFractionDigits: Math.min(2, digits), maximumFractionDigits: digits });
}
const seconds = (ms) => (ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`);
const date = (text, options) => new Date(text).toLocaleString("en-GB", { timeZone: "UTC", ...options });
const shortDay = (day) => date(day, { day: "numeric", month: "short" });
const time = (text) => date(text, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });

// --- API ---

// The token stays in this tab and is forgotten when the tab closes.
const TOKEN = "bawaba-admin-token";

async function api(method, path, body) {
  const response = await fetch("api/" + path, {
    method,
    headers: { Authorization: "Bearer " + sessionStorage.getItem(TOKEN) },
    body: body && JSON.stringify(body),
  });
  if (response.status === 401) {
    signOut("This token is not correct.");
    throw new Error("signed out");
  }
  if (!response.ok) throw new Error((await response.text()).trim());
  return response.status === 204 ? null : response.json();
}

function signOut(message = "") {
  sessionStorage.removeItem(TOKEN);
  $("dialog").close();
  $("main").hidden = $("controls").hidden = true;
  $("login").hidden = false;
  $("login").querySelector(".error").textContent = message;
  $("token").value = "";
  $("token").focus();
}

let report, latestLoad = 0;

async function load() {
  const thisLoad = ++latestLoad;
  $("main").classList.add("loading"); // keep the old numbers visible while we wait
  $("problem").textContent = "";
  try {
    const [usage, keys] = await Promise.all([api("GET", "usage?month=" + $("month").value), api("GET", "keys")]);
    if (thisLoad !== latestLoad) return; // the user already chose another month
    report = usage;
    $("login").hidden = true;
    $("main").hidden = $("controls").hidden = false;
    showTiles();
    showChart();
    showTenants();
    showModels();
    showKeys(keys);
    showRecent();
  } catch (error) {
    if (!sessionStorage.getItem(TOKEN)) return;
    $("main").hidden = $("controls").hidden = false;
    $("login").hidden = true;
    $("problem").textContent = "Cannot load the data: " + error.message;
  } finally {
    if (thisLoad === latestLoad) $("main").classList.remove("loading");
  }
}

// --- parts of the page ---

const sum = (rows, field) => rows.reduce((total, row) => total + Number(row[field]), 0);

function showTiles() {
  const rows = report.tenants;
  const requests = sum(rows, "requests"), failed = sum(rows, "failed");
  const tile = (label, value, note) =>
    h("div", {}, h("dt", {}, label), h("dd", { class: "value" }, value), h("dd", { class: "note" }, note));
  const active = rows.filter((t) => t.requests > 0).length;
  $("tiles").replaceChildren(
    tile("Cost", usd(sum(rows, "cost_usd")), `${active} of ${rows.length} tenants active`),
    tile("Requests", compact(requests), "sent to a model"),
    tile("Failed", requests ? ((100 * failed) / requests).toFixed(1) + "%" : "–", `${count(failed)} requests`),
    tile("Tokens", compact(sum(rows, "input_tokens") + sum(rows, "output_tokens")),
      `${compact(sum(rows, "input_tokens"))} in, ${compact(sum(rows, "output_tokens"))} out`),
  );
}

// table takes columns like ["Cost", (row) => ..., "number"].
function table(rows, columns, empty) {
  if (rows.length === 0) return h("p", { class: "empty" }, empty);
  return h("table", {},
    h("thead", {}, h("tr", {}, ...columns.map(([name, , type]) => h("th", { class: type, scope: "col" }, name)))),
    h("tbody", {}, ...rows.map((row) => h("tr", {}, ...columns.map(([, cell, type]) => h("td", { class: type }, cell(row)))))));
}

function showTenants() {
  $("tenants").replaceChildren(table(report.tenants, [
    ["Tenant", (t) => (t.status === "active" ? t.name : `${t.name} (${t.status})`), "name"],
    ["Requests", (t) => count(t.requests), "number"],
    ["Cost", (t) => usd(t.cost_usd), "number"],
    ["Monthly budget", (t) => (t.limit_usd ? usd(t.limit_usd) : h("span", { class: "muted" }, "no limit")), "number"],
    ["Used", budgetMeter],
    ["", (t) => h("button", { class: "link", "aria-label": `Change the budget of ${t.name}`, onclick: () => askBudget(t) }, "Change budget"), "number"],
  ], "No tenants yet. Create a key to add the first one."));
}

function budgetMeter(tenant) {
  if (!tenant.limit_usd) return "";
  const used = (100 * tenant.cost_usd) / tenant.limit_usd;
  const level = used >= 100 ? "critical" : used >= 80 ? "warning" : "";
  const fill = h("div");
  fill.style.width = Math.min(used, 100) + "%";
  const text = used > 0 && used < 1 ? "under 1%" : Math.floor(used) + "%";
  return h("div", {}, h("div", { class: "meter " + level }, fill),
    h("span", { class: "hint" }, (level ? "⚠ " : "") + text + (level === "critical" ? ", budget is used up" : "")));
}

function showModels() {
  $("models").replaceChildren(table(report.models, [
    ["Model", (m) => m.name, "name"],
    ["Requests", (m) => count(m.requests), "number"],
    ["Failed", (m) => count(m.failed), "number"],
    ["Median time", (m) => seconds(m.median_ms), "number"],
    ["Tokens in", (m) => compact(m.input_tokens), "number"],
    ["Tokens out", (m) => compact(m.output_tokens), "number"],
    ["Cost", (m) => usd(m.cost_usd), "number"],
  ], "No requests this month."));
}

function showKeys(keys) {
  const state = (k) => {
    if (k.revoked_at) return h("span", { class: "muted" }, "Revoked " + shortDay(k.revoked_at));
    if (k.expires_at && new Date(k.expires_at) <= new Date()) return h("span", { class: "muted" }, "Expired " + shortDay(k.expires_at));
    return "Active";
  };
  $("keys").replaceChildren(table(keys, [
    ["ID", (k) => "#" + k.id],
    ["Tenant", (k) => k.tenant, "name"],
    ["Limit per minute", (k) => (k.limit_per_minute ? count(k.limit_per_minute) : h("span", { class: "muted" }, "no limit")), "number"],
    ["Created", (k) => shortDay(k.created_at)],
    ["Last used", (k) => (k.last_used_at ? time(k.last_used_at) : h("span", { class: "muted" }, "never"))],
    ["State", state],
    ["", (k) => (k.revoked_at ? "" : h("button", { class: "link", "aria-label": `Revoke key ${k.id} of ${k.tenant}`, onclick: () => askRevoke(k) }, "Revoke")), "number"],
  ], "No keys yet."));
}

function showRecent() {
  $("recent").replaceChildren(table(report.recent, [
    ["Time", (r) => time(r.created_at)],
    ["Tenant", (r) => r.tenant, "name"],
    ["Model", (r) => r.model],
    ["Status", (r) => h("span", { class: "status " + r.status }, r.status)],
    ["Tokens in / out", (r) => `${count(r.input_tokens)} / ${count(r.output_tokens)}`, "number"],
    ["Time taken", (r) => seconds(r.latency_ms), "number"],
    ["Cost", (r) => usd(r.cost_usd), "number"],
  ], "No requests this month."));
}

// --- chart ---

let asTable = false;

// niceStep finds a round number (1, 2 or 5 with zeros) for the axis.
function niceStep(max, steps) {
  const raw = max / steps, power = 10 ** Math.floor(Math.log10(raw));
  return [1, 2, 5, 10].find((n) => n * power >= raw) * power;
}

function showChart() {
  const days = report.days.map((d) => ({ day: d.day, cost: Number(d.cost_usd), requests: d.requests }));
  const max = Math.max(...days.map((d) => d.cost));
  $("tooltip").hidden = true;
  if (max === 0) {
    $("chart").replaceChildren(h("p", { class: "empty" }, "Nothing was spent this month."));
    return;
  }
  if (asTable) {
    $("chart").replaceChildren(table(days.filter((d) => d.requests > 0),
      [["Day", (d) => shortDay(d.day)], ["Requests", (d) => count(d.requests), "number"], ["Cost", (d) => usd(d.cost), "number"]]));
    return;
  }

  const step = niceStep(max, 3), ticks = Math.ceil(max / step - 1e-9);
  const width = Math.max(280, $("chart").clientWidth), top = 22, plot = 170, height = top + plot + 26;
  const left = 14 + 7 * Math.max(...Array.from({ length: ticks + 1 }, (_, i) => usd(i * step).length));
  const band = (width - left) / days.length, bar = Math.min(24, band - 2);
  const y = (cost) => top + plot - (plot * cost) / (ticks * step);

  const parts = [];
  for (let i = 0; i <= ticks; i++) {
    parts.push(h("line", { class: i ? "grid" : "base", x1: left, x2: width, y1: y(i * step), y2: y(i * step) }));
    parts.push(h("text", { x: left - 8, y: y(i * step) + 4, "text-anchor": "end" }, usd(i * step)));
  }
  const labelEvery = Math.ceil(46 / band);
  days.forEach((d, i) => {
    const x = left + i * band + (band - bar) / 2, tall = Math.max(d.cost > 0 ? 2 : 0, y(0) - y(d.cost));
    const r = Math.min(4, tall, bar / 2), up = y(0) - tall;
    const show = (event) => showTooltip(event, d);
    parts.push(h("g", {
      class: "day", tabindex: 0, role: "img", "aria-label": `${shortDay(d.day)}: ${usd(d.cost)}, ${count(d.requests)} requests`,
      onpointermove: show, onfocus: show, onpointerleave: hideTooltip, onblur: hideTooltip,
    },
      h("rect", { class: "hit", x: left + i * band, y: top, width: band, height: plot }),
      tall ? h("path", { class: "bar", d: `M${x} ${y(0)}V${up + r}q0 ${-r} ${r} ${-r}h${bar - 2 * r}q${r} 0 ${r} ${r}V${y(0)}z` }) : null));
    if (i % labelEvery === 0) parts.push(h("text", { x: Math.min(x + bar / 2, width - 20), y: height - 6, "text-anchor": "middle" }, shortDay(d.day)));
  });
  // Only the highest day gets a number; the others have the tooltip and the table.
  const best = days.findIndex((d) => d.cost === max), middle = left + (best + 0.5) * band;
  parts.push(h("text", { class: "label", x: Math.min(middle, width - 28), y: y(max) - 6, "text-anchor": "middle" }, usd(max)));

  $("chart").replaceChildren(h("svg", { width, height, viewBox: `0 0 ${width} ${height}`, role: "group", "aria-label": "Cost per day" }, ...parts));
}

function showTooltip(event, d) {
  const tooltip = $("tooltip"), target = event.currentTarget.getBoundingClientRect();
  tooltip.replaceChildren(h("strong", {}, usd(d.cost)), `${shortDay(d.day)}, ${count(d.requests)} requests`);
  tooltip.hidden = false;
  const x = target.left + target.width / 2 - tooltip.offsetWidth / 2;
  tooltip.style.left = Math.max(8, Math.min(x, innerWidth - tooltip.offsetWidth - 8)) + "px";
  tooltip.style.top = Math.max(8, target.top - tooltip.offsetHeight - 6) + "px";
}
const hideTooltip = () => ($("tooltip").hidden = true);

// --- dialogs ---

// openDialog shows a form. save returns nothing, or what to show at the end.
function openDialog({ title, content, button, danger, save }) {
  const dialog = $("dialog"), error = h("p", { class: "error", role: "alert" });
  const submit = h("button", { class: danger ? "danger" : "primary" }, button);
  const close = () => dialog.close();
  const form = h("form", {
    onsubmit: async (event) => {
      event.preventDefault();
      submit.disabled = true;
      error.textContent = "";
      try {
        const result = await save(form);
        if (result) form.replaceChildren(...result, h("div", { class: "actions" }, h("button", { type: "button", class: "primary", onclick: close }, "Done")));
        else close();
        load();
      } catch (problem) {
        error.textContent = problem.message;
        submit.disabled = false;
      }
    },
  }, h("h2", {}, title), ...content, error,
    h("div", { class: "actions" }, h("button", { type: "button", onclick: close }, "Cancel"), submit));
  dialog.replaceChildren(form);
  dialog.showModal();
}

function askBudget(tenant) {
  const input = h("input", { inputmode: "decimal", pattern: "\\d{1,8}(\\.\\d{1,6})?", title: "An amount like 10 or 2.50", autofocus: true,
    value: tenant.limit_usd ? String(Number(tenant.limit_usd)) : "" });
  openDialog({
    title: `Monthly budget of ${tenant.name}`,
    content: [h("label", {}, "Limit in US dollars", input),
      h("p", { class: "hint" }, "Leave it empty for no limit. It applies from the next request.")],
    button: "Save",
    save: () => api("PUT", `tenants/${tenant.id}/budget`, { monthly_limit_usd: input.value.trim() || null }),
  });
}

function askRevoke(key) {
  openDialog({
    title: `Revoke key #${key.id} of ${key.tenant}?`,
    content: [h("p", {}, "Applications that use this key stop working at once. You cannot undo this.")],
    button: "Revoke key",
    danger: true,
    save: () => api("DELETE", "keys/" + key.id),
  });
}

function askNewKey() {
  const tenant = h("input", { required: true, maxlength: 100, list: "tenant-names", autofocus: true });
  const limit = h("input", { type: "number", min: 0, max: 1000000, value: 60, required: true });
  openDialog({
    title: "Create an API key",
    content: [h("label", {}, "Tenant", tenant),
      h("datalist", { id: "tenant-names" }, ...report.tenants.map((t) => h("option", { value: t.name }))),
      h("p", { class: "hint" }, "A new name creates a new tenant."),
      h("label", {}, "Requests per minute (0 = no limit)", limit)],
    button: "Create key",
    save: async () => {
      const { key } = await api("POST", "keys", { tenant: tenant.value, limit_per_minute: Number(limit.value) });
      const copy = h("button", { type: "button", onclick: async () => {
        await navigator.clipboard.writeText(key);
        copy.textContent = "Copied";
      } }, "Copy key");
      return [h("h2", {}, "Copy the key now"), h("p", {}, "Only its hash is saved, so it cannot be shown again."), h("output", {}, key), copy];
    },
  });
}

// --- start ---

const now = new Date();
for (let back = 0; back < 12; back++) {
  const month = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - back, 1));
  $("month").append(h("option", { value: month.toISOString().slice(0, 7) }, date(month, { month: "long", year: "numeric" })));
}
$("month").addEventListener("change", load);
$("refresh").addEventListener("click", load);
$("sign-out").addEventListener("click", () => signOut());
$("new-key").addEventListener("click", askNewKey);
$("chart-mode").addEventListener("click", () => {
  asTable = !asTable;
  $("chart-mode").setAttribute("aria-pressed", asTable);
  showChart();
});
$("login").addEventListener("submit", (event) => {
  event.preventDefault();
  sessionStorage.setItem(TOKEN, $("token").value.trim());
  load();
});
let lastWidth = 0;
new ResizeObserver(([entry]) => {
  if (report && entry.contentRect.width !== lastWidth) showChart();
  lastWidth = entry.contentRect.width;
}).observe($("chart"));

if (sessionStorage.getItem(TOKEN)) load();
else signOut();
