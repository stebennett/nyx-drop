const search = document.querySelector("#search");
const body = document.querySelector("#sites");
const count = document.querySelector("#count");
const pageLabel = document.querySelector("#page");
const previous = document.querySelector("#prev");
const next = document.querySelector("#next");
const toast = document.querySelector("#toast");

const state = new URLSearchParams(location.search);
for (const [key, fallback] of [["page", "1"], ["per_page", "50"], ["sort", "created"], ["order", "desc"]]) {
  if (!state.has(key)) state.set(key, fallback);
}
search.value = state.get("q") || "";

function showError(message) {
  toast.textContent = message;
  toast.hidden = false;
  setTimeout(() => { toast.hidden = true; }, 5000);
}

function relativeTime(value) {
  const seconds = Math.round((new Date(value).getTime() - Date.now()) / 1000);
  const [amount, unit] = Math.abs(seconds) >= 86400 ? [Math.round(Math.abs(seconds) / 86400), "d"] :
    Math.abs(seconds) >= 3600 ? [Math.round(Math.abs(seconds) / 3600), "h"] :
      [Math.max(1, Math.round(Math.abs(seconds) / 60)), "m"];
  return seconds >= 0 ? `in ${amount} ${unit}` : `${amount} ${unit} ago`;
}

function size(value) {
  if (value < 1024) return `${value} B`;
  const units = ["KB", "MB", "GB"];
  let n = value / 1024;
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${n.toFixed(n >= 10 ? 0 : 1)} ${units[i]}`;
}

function timedCell(value) {
  const span = document.createElement("span");
  span.className = "rel";
  span.title = value;
  span.textContent = relativeTime(value);
  return span;
}

function moon(site) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("class", "moon");
  svg.setAttribute("viewBox", "0 0 20 20");
  svg.setAttribute("aria-hidden", "true");
  const append = (name, attributes) => {
    const node = document.createElementNS("http://www.w3.org/2000/svg", name);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    svg.append(node);
  };
  if (site.permanent) {
    svg.classList.add("star");
    append("path", { class: "lit", d: "M10 2 L11.8 8.2 18 10 11.8 11.8 10 18 8.2 11.8 2 10 8.2 8.2 Z" });
    return svg;
  }
  append("circle", { class: "disc", cx: "10", cy: "10", r: "8" });
  if (site.expired) {
    svg.classList.add("dark");
    return svg;
  }
  // updated_at is the start of the current lifetime: a successful PUT refreshes
  // expiry while intentionally preserving the original creation timestamp.
  const lifetimeStart = new Date(site.updated_at).getTime();
  const expires = new Date(site.expires_at).getTime();
  const remaining = Math.max(0, Math.min(1, (expires - Date.now()) / Math.max(1, expires - lifetimeStart)));
  const rx = Math.abs(2 * remaining - 1) * 8;
  const sweep = remaining >= 0.5 ? 1 : 0;
  append("path", { class: "lit", d: `M10 2 A8 8 0 0 1 10 18 A${rx} 8 0 0 ${sweep} 10 2` });
  return svg;
}

function expiryCell(site) {
  const wrap = document.createElement("span");
  wrap.className = "life";
  wrap.append(moon(site));
  if (site.permanent) {
    const badge = document.createElement("span");
    badge.className = "badge permanent";
    badge.textContent = "permanent";
    wrap.append(badge);
  } else if (site.expired) {
    const badge = document.createElement("span");
    badge.className = "badge expired";
    badge.textContent = "expired — pending removal";
    wrap.append(badge);
  } else {
    wrap.append(timedCell(site.expires_at));
  }
  return wrap;
}

function updateURL() {
  history.replaceState(null, "", `${location.pathname}?${state.toString()}`);
}

function sortMarker(button) {
  const active = button.dataset.sort === state.get("sort");
  button.textContent = button.dataset.sort === "name" ? "Site" : `${button.dataset.sort[0].toUpperCase()}${button.dataset.sort.slice(1)}`;
  if (active) button.textContent += state.get("order") === "asc" ? " ▲" : " ▼";
}

async function changeSite(button, site, method, suffix) {
  button.disabled = true;
  try {
    const response = await fetch(`/api/admin/sites/${encodeURIComponent(site.id)}${suffix}`, {
      method, credentials: "same-origin",
    });
    if (response.status === 401) { location.href = "/auth/login"; return; }
    if (!response.ok) {
      const data = await response.json().catch(() => ({}));
      showError(data.error || "Could not update site.");
    }
    // A 404 can mean the reaper won; refresh the stale row either way.
    await load();
  } catch (error) {
    showError(error.message || "Could not update site.");
  } finally {
    button.disabled = false;
  }
}

function actionsCell(site) {
  const cell = document.createElement("td");
  cell.className = "keep";
  const actions = document.createElement("div");
  actions.className = "actions";
  const toggle = document.createElement("button");
  toggle.type = "button";
  toggle.className = `btn-sm${site.permanent ? " btn-pinned" : ""}`;
  toggle.textContent = site.permanent ? "Unpin" : "Keep forever";
  toggle.setAttribute("aria-label", `${site.permanent ? "Unset permanence for" : "Make permanent"} ${site.id}`);
  toggle.addEventListener("click", () => changeSite(toggle, site, site.permanent ? "DELETE" : "POST", "/permanent"));
  const download = document.createElement("a");
  download.className = "btn btn-sm";
  download.href = `/api/admin/sites/${encodeURIComponent(site.id)}/download`;
  download.textContent = "Download";
  download.setAttribute("aria-label", `Download ${site.id} as ZIP`);
  const remove = document.createElement("button");
  remove.type = "button";
  remove.className = "btn-sm btn-danger";
  remove.textContent = "Delete";
  remove.setAttribute("aria-label", `Delete ${site.id}`);
  remove.addEventListener("click", () => {
    if (window.confirm(`Delete ${site.id} and all its files? This cannot be undone.`)) {
      changeSite(remove, site, "DELETE", "");
    }
  });
  actions.append(toggle, download, remove);
  cell.append(actions);
  return cell;
}

async function load() {
  updateURL();
  const response = await fetch(`/api/admin/sites?${state}`, { credentials: "same-origin" });
  if (response.status === 401) { location.href = "/auth/login"; return; }
  const data = await response.json().catch(() => ({}));
  if (!response.ok) { showError(data.error || "Could not load sites."); return; }

  body.replaceChildren();
  if (data.sites.length === 0) {
    const cell = document.createElement("td");
    cell.colSpan = 8;
    cell.className = "empty";
    cell.textContent = "No sites found.";
    const row = document.createElement("tr"); row.append(cell); body.append(row);
  }
  for (const site of data.sites) {
    const row = document.createElement("tr");
    if (site.expired) row.className = "dimmed";
    const siteCell = document.createElement("td");
    const link = document.createElement("a");
    link.className = "slug"; link.href = site.url; link.target = "_blank"; link.rel = "noopener"; link.textContent = site.id;
    siteCell.append(link);
    const created = document.createElement("td"); created.append(timedCell(site.created_at));
    const updated = document.createElement("td"); updated.append(timedCell(site.updated_at));
    const expires = document.createElement("td"); expires.append(expiryCell(site));
    const bytes = document.createElement("td"); bytes.className = "num"; bytes.textContent = size(site.size_bytes);
    const files = document.createElement("td"); files.className = "num"; files.textContent = String(site.file_count);
    const source = document.createElement("td"); source.textContent = site.source;
    row.append(siteCell, created, updated, expires, bytes, files, source, actionsCell(site));
    body.append(row);
  }
  count.textContent = `${data.total} site${data.total === 1 ? "" : "s"}`;
  const pages = Math.max(1, Math.ceil(data.total / data.per_page));
  pageLabel.textContent = `Page ${data.page} of ${pages}`;
  previous.disabled = data.page <= 1;
  next.disabled = data.page >= pages;
  document.querySelectorAll(".sort").forEach(sortMarker);
}

let searchTimer;
search.addEventListener("input", () => {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(() => { state.set("q", search.value); state.set("page", "1"); load().catch(error => showError(error.message)); }, 300);
});
document.querySelectorAll(".sort").forEach(button => button.addEventListener("click", () => {
  const nextSort = button.dataset.sort;
  state.set("order", state.get("sort") === nextSort && state.get("order") === "asc" ? "desc" : "asc");
  state.set("sort", nextSort); state.set("page", "1"); load().catch(error => showError(error.message));
}));
previous.addEventListener("click", () => { state.set("page", String(Math.max(1, Number(state.get("page")) - 1))); load().catch(error => showError(error.message)); });
next.addEventListener("click", () => { state.set("page", String(Number(state.get("page")) + 1)); load().catch(error => showError(error.message)); });
load().catch(error => showError(error.message));
