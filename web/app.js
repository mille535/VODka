// VODka interface logic (spec sections 5 and 14). Every provider or
// database string reaches the page through textContent; HTML
// injection sinks are never used (spec section 10, guarded by
// web_test.go). Filters, sort and page live in the URL (urlstate.js);
// selection is pure logic (selection.js); all playful messages come
// from messages.js.

import { parseHash, formatHash, isFilterChange } from "./urlstate.js";
import { createSelection } from "./selection.js";
import { render as renderMessage } from "./messages.js";

const viewEl = document.getElementById("view");
const navEl = document.getElementById("nav");

let state = parseHash(location.hash);
let prevState = null;
const selection = createSelection();

let postersOn = localStorage.getItem("vodka.posters") === "1";
let playfulOn = localStorage.getItem("vodka.playful") !== "0";

// Caches for the filter controls.
let sourcesCache = [];
let categoriesCache = [];
let countriesCache = [];
let filterListsLoaded = false;
// One EventSource at a time; closing it on view change stops the
// queue from stacking duplicate live-updates.
let activeEventSource = null;
// Discards out-of-order or overlapping queue renders: an SSE state
// event during a fetch must not append a second table.
let queueRenderSeq = 0;
// Items views keep their toolbar/shell and only replace the table,
// so typing in search or changing a filter never rebuilds (and
// never loses focus in) the controls.
let itemsShell = null;
// Discards out-of-order item responses.
let requestSeq = 0;

window.addEventListener("hashchange", () => {
  const next = parseHash(location.hash);
  if (prevState) {
    if (isFilterChange(prevState, next)) {
      // The selection clears when filters change and persists while
      // changing pages (spec section 5).
      selection.clear();
    } else if (prevState.page !== next.page) {
      selection.resetAnchor();
    }
  }
  prevState = state;
  state = next;
  if ((next.view === "movies" || next.view === "series") &&
      itemsShell && itemsShell.kind === (next.view === "movies" ? "movie" : "series") &&
      viewEl.contains(itemsShell.root)) {
    renderItemsView(itemsShell.kind);
  } else {
    renderView();
  }
});

// updateState merges a patch into the state and puts it in the URL.
// The hashchange handler then renders. When the hash does not change
// there is nothing to render.
function updateState(patch) {
  const next = { ...state, ...patch };
  const hash = formatHash(next);
  if (hash === location.hash) {
    return;
  }
  location.hash = hash;
}

// ---------------------------------------------------------------- DOM

function el(tag, className, text) {
  const e = document.createElement(tag);
  if (className) e.className = className;
  if (text !== undefined) e.textContent = text;
  return e;
}

function button(label, className, onClick) {
  const b = el("button", className, label);
  b.type = "button";
  b.addEventListener("click", onClick);
  return b;
}

async function fetchJSON(url, options) {
  const resp = await fetch(url, options);
  const data = await resp.json().catch(() => null);
  if (!resp.ok) {
    const msg = data && data.error ? data.error.message : "request failed";
    throw new Error(msg);
  }
  return data;
}

function showError(err) {
  viewEl.textContent = "";
  viewEl.append(el("p", "error", String(err && err.message ? err.message : err)));
}

// ---------------------------------------------------------------- views

function renderView() {
  if (activeEventSource) {
    activeEventSource.close();
    activeEventSource = null;
  }
  itemsShell = null;
  // Nav highlighting; the episodes view belongs under Series.
  const navView = state.view === "episodes" ? "series" : state.view;
  for (const a of navEl.querySelectorAll("a")) {
    a.classList.toggle("active", a.dataset.view === navView);
  }
  viewEl.textContent = "";
  switch (state.view) {
    case "movies":
      renderItemsView("movie");
      break;
    case "series":
      renderItemsView("series");
      break;
    case "episodes":
      renderEpisodesView();
      break;
    case "queue":
      renderQueueView();
      break;
    case "sources":
      renderSourcesView();
      break;
    case "settings":
      renderSettingsView();
      break;
    default:
      renderItemsView("movie");
  }
}

// ------------------------------------------------------- items table

function itemParams(kind) {
  const p = new URLSearchParams();
  p.set("kind", kind);
  if (state.q) p.set("q", state.q);
  if (state.src.length) p.set("src", state.src.join(","));
  if (state.cat.length) p.set("cat", state.cat.join(","));
  if (state.yfrom) p.set("yfrom", String(state.yfrom));
  if (state.yto) p.set("yto", String(state.yto));
  if (state.rmin) p.set("rmin", String(state.rmin));
  if (state.added !== "any") p.set("added", state.added);
  if (state.ext.length) p.set("ext", state.ext.join(","));
  if (state.country && state.country.length) p.set("country", state.country.join(","));
  if (state.status !== "any") p.set("status", state.status);
  p.set("sort", state.sort);
  p.set("order", state.order);
  p.set("page", String(state.page));
  return p.toString();
}

async function renderItemsView(kind) {
  // Reuse the shell when the same kind is already on the page: only
  // the table and footer are replaced, preserving search focus,
  // filter state and the checkbox elements.
  if (itemsShell && itemsShell.kind === kind && viewEl.contains(itemsShell.root)) {
    if (itemsShell.search.value !== state.q && document.activeElement !== itemsShell.search) {
      itemsShell.search.value = state.q;
    }
    await updateItemsTable(kind);
    return;
  }
  itemsShell = null;
  const toolbar = el("div", "toolbar");

  const search = el("input", "search");
  search.type = "search";
  search.placeholder = "Search titles…";
  search.value = state.q;
  let debounce = null;
  search.addEventListener("input", () => {
    clearTimeout(debounce);
    debounce = setTimeout(() => updateState({ q: search.value.trim(), page: 1 }), 250);
  });
  toolbar.append(search);

  const filters = buildFilters(kind);
  toolbar.append(filters.root);

  const posterBtn = button("Posters: " + (postersOn ? "on" : "off"), "toggle", () => {
    postersOn = !postersOn;
    localStorage.setItem("vodka.posters", postersOn ? "1" : "0");
    renderView();
  });
  toolbar.append(posterBtn);

  const selectAllBtn = el("button", "select-all", "Select all matching");
  selectAllBtn.type = "button";
  selectAllBtn.hidden = true;
  selectAllBtn.addEventListener("click", async () => {
    if (!window.confirm("Select all " + selectAllBtn.dataset.total + " matching " + kind + "s?")) return;
    try {
      const params = new URLSearchParams(itemParams(kind));
      params.set("ids", "1");
      const data = await fetchJSON("/api/items?" + params.toString());
      selection.selectAll(data.ids);
      updateSelectionStatus(selectionStatus);
      await updateItemsTable(kind);
    } catch (err) { showError(err); }
  });
  toolbar.append(selectAllBtn);

  const selectionStatus = el("span", "selection-status");
  selectionStatus.append(document.createTextNode(""));
  const clearSelBtn = button("Clear selection", "link", () => {
    selection.clear();
    updateSelectionStatus(selectionStatus);
    updateItemsTable(kind);
  });
  selectionStatus.append(clearSelBtn);
  toolbar.append(selectionStatus);

  const queueBtn = button("Queue selected", "queue", async () => {
    const ids = selection.ids();
    if (!ids.length) return;
    try {
      const data = await fetchJSON("/api/jobs", {
        method: "POST", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ item_ids: ids, download_again: false }),
      });
      queueBtn.textContent = "Queued " + data.queued + " · already queued " + (data.already_queued || []).length;
      setTimeout(() => { queueBtn.textContent = "Queue selected"; }, 3000);
      selection.clear();
      updateSelectionStatus(selectionStatus);
    } catch (err) { showError(err); }
  });
  toolbar.append(queueBtn);

  const tableHost = el("div", "table-host");
  const footerHost = el("div", "footer-host");
  viewEl.append(toolbar, tableHost, footerHost);
  itemsShell = { kind, root: toolbar, search, selectAllBtn, selectionStatus, queueBtn, tableHost, footerHost, filters, headers: [] };
  updateSelectionStatus(selectionStatus);
  await updateItemsTable(kind);
}

// updateItemsTable refetches only the rows for the current URL state.
// The toolbar, filters and search input are left untouched.
async function updateItemsTable(kind) {
  const shell = itemsShell;
  if (!shell) return;
  const seq = ++requestSeq;
  let data;
  try {
    data = await fetchJSON("/api/items?" + itemParams(kind));
  } catch (err) {
    if (seq === requestSeq) showError(err);
    return;
  }
  if (seq !== requestSeq || itemsShell !== shell) return;

  shell.selectAllBtn.hidden = kind !== "movie" || data.total === 0;
  shell.selectAllBtn.dataset.total = data.total;
  shell.selectAllBtn.textContent = "Select all " + data.total + " matching";
  updateSelectionStatus(shell.selectionStatus);

  const items = data.items || [];
  const pageIds = items.map((it) => it.id);
  const table = el("table", "items");
  const thead = el("thead");
  const headRow = el("tr");
  const thAll = el("th", "check-col");
  const allCb = el("input");
  allCb.type = "checkbox";
  const pageAllSelected = pageIds.length > 0 && pageIds.every((id) => selection.has(id));
  allCb.checked = pageAllSelected;
  allCb.addEventListener("click", () => {
    if (pageAllSelected) { for (const id of pageIds) selection.remove(id); }
    else { selection.selectAll(pageIds); }
    updateSelectionStatus(shell.selectionStatus);
    updateItemsTable(kind);
  });
  thAll.append(allCb);
  headRow.append(thAll);
  if (postersOn) headRow.append(el("th", "poster-col", ""));

  const columns = [
    { key: "title", label: "Title" }, { key: "year", label: "Year" },
    { key: "rating", label: "Rating" }, { key: "added", label: "Added" },
  ];
  if (kind === "movie") columns.push({ key: "country", label: "Country" });
  if (kind === "movie") columns.push({ key: null, label: "Type" });
  shell.headers = [];
  for (const col of columns) {
    const th = el("th");
    if (col.key) {
      th.className = "sortable";
      const span = el("span", "sort-label", col.label);
      th.append(span);
      th.addEventListener("click", () => {
        updateState({ sort: col.key, order: state.sort === col.key && state.order === "asc" ? "desc" : "asc", page: 1 });
      });
      shell.headers.push({ th, key: col.key, label: col.label });
    } else {
      th.textContent = col.label;
    }
    headRow.append(th);
  }
  // Refresh sort markers in place without rebuilding the shell.
  for (const h of shell.headers) {
    h.th.firstChild.textContent = h.label + (state.sort === h.key ? (state.order === "asc" ? " ▲" : " ▼") : "");
  }
  thead.append(headRow);
  table.append(thead);

  const tbody = el("tbody");
  if (items.length === 0) {
    const tr = el("tr");
    const td = el("td", "empty", "No items match. Adjust the filters or search.");
    td.colSpan = headRow.children.length;
    tr.append(td);
    tbody.append(tr);
  }
  items.forEach((item, index) => {
    const tr = el("tr");
    const tdCheck = el("td", "check-col");
    const cb = el("input");
    cb.type = "checkbox";
    cb.checked = selection.has(item.id);
    cb.addEventListener("click", (ev) => {
      selection.click(item.id, index, pageIds, ev.shiftKey);
      cb.checked = selection.has(item.id);
      updateSelectionStatus(shell.selectionStatus);
      allCb.checked = pageIds.length > 0 && pageIds.every((id) => selection.has(id));
    });
    tdCheck.append(cb);
    tr.append(tdCheck);
    if (postersOn) {
      const tdPoster = el("td", "poster-col");
      if (item.poster) {
        const img = el("img");
        img.loading = "lazy";
        img.alt = "";
        img.src = "/api/items/" + item.id + "/poster";
        img.addEventListener("error", () => img.remove());
        tdPoster.append(img);
      }
      tr.append(tdPoster);
    }
    const tdTitle = el("td", "title");
    if (kind === "series") {
      const link = el("a", "series-link");
      link.href = "#/episodes/" + item.id;
      link.textContent = item.title;
      tdTitle.append(link);
    } else {
      tdTitle.textContent = item.title;
    }
    tr.append(tdTitle);
    tr.append(el("td", "num", item.year != null ? String(item.year) : ""));
    tr.append(el("td", "num", item.rating != null ? item.rating.toFixed(1) : ""));
    tr.append(el("td", "num", item.added_at ? formatDate(item.added_at) : ""));
    if (kind === "movie") tr.append(el("td", "num", item.country || ""));
    if (kind === "movie") tr.append(el("td", "num", item.extension || ""));
    tbody.append(tr);
  });
  table.append(tbody);
  shell.tableHost.textContent = "";
  shell.tableHost.append(table);

  const pages = Math.max(1, Math.ceil(data.total / (data.page_size || 100)));
  const footer = el("div", "footer");
  footer.append(el("span", "total", data.total + " matches · page " + state.page + " of " + pages));
  const prev = button("← Previous", "", () => updateState({ page: state.page - 1 }));
  prev.disabled = state.page <= 1;
  const next = button("Next →", "", () => updateState({ page: state.page + 1 }));
  next.disabled = state.page >= pages;
  footer.append(prev, next);
  shell.footerHost.textContent = "";
  shell.footerHost.append(footer);
}

function updateSelectionStatus(host) {
  // The host starts with a text node for the count, then the button.
  const n = selection.size();
  host.firstChild.textContent = n === 0 ? "" : n + " selected · ";
}

function formatDate(unix) {
  const d = new Date(unix * 1000);
  return d.getFullYear() + "-" + String(d.getMonth() + 1).padStart(2, "0") + "-" + String(d.getDate()).padStart(2, "0");
}

// buildFilters builds the filter controls (spec section 5). Every
// control writes into the URL state; the page resets to 1.
// buildFilters builds the filter controls. List contents are
// refreshed in place (refresh()) once the cached lists arrive, so
// the panel is never torn down while the user is working in it.
function buildFilters(kind) {
  const details = el("details", "filters");
  details.append(el("summary", "", "Filters"));
  const panel = el("div", "filter-panel");

  const srcBox = el("div", "filter-group");
  srcBox.append(el("div", "filter-label", "Source"));
  const srcList = el("div", "check-list");
  srcBox.append(srcList);
  panel.append(srcBox);

  const catBox = el("div", "filter-group");
  catBox.append(el("div", "filter-label", "Category"));
  const catSearch = el("input", "cat-search");
  catSearch.type = "search";
  catSearch.placeholder = "Find a category…";
  const catList = el("div", "check-list");
  catBox.append(catSearch, catList);
  panel.append(catBox);

  const countryBox = el("div", "filter-group");
  countryBox.append(el("div", "filter-label", "Country"));
  const countryList = el("div", "check-list");
  countryBox.append(countryList);
  panel.append(countryBox);

  const renderLists = () => {
    srcList.textContent = "";
    for (const src of sourcesCache) {
      const label = el("label");
      const cb = el("input");
      cb.type = "checkbox";
      cb.value = String(src.id);
      cb.checked = state.src.includes(String(src.id));
      cb.addEventListener("change", () => {
        updateState({ src: toggleList(state.src, String(src.id), cb.checked), page: 1 });
      });
      label.append(cb, document.createTextNode(" " + src.name));
      srcList.append(label);
    }
    const needle = catSearch.value.trim().toLowerCase();
    catList.textContent = "";
    for (const c of categoriesCache) {
      if (c.kind !== kind) continue;
      if (needle && !c.name.toLowerCase().includes(needle)) continue;
      const label = el("label");
      const cb = el("input");
      cb.type = "checkbox";
      cb.value = String(c.id);
      cb.checked = state.cat.includes(String(c.id));
      cb.addEventListener("change", () => {
        updateState({ cat: toggleList(state.cat, String(c.id), cb.checked), page: 1 });
      });
      label.append(cb, document.createTextNode(" " + c.name + (c.count > 0 ? " (" + c.count + ")" : "")));
      catList.append(label);
    }
    countryList.textContent = "";
    for (const c of countriesCache) {
      const label = el("label");
      const cb = el("input");
      cb.type = "checkbox";
      cb.value = c.code;
      cb.checked = (state.country || []).includes(c.code);
      cb.addEventListener("change", () => {
        updateState({ country: toggleList(state.country || [], c.code, cb.checked), page: 1 });
      });
      label.append(cb, document.createTextNode(" " + c.code + " (" + c.count + ")"));
      countryList.append(label);
    }
  };
  catSearch.addEventListener("input", renderLists);
  renderLists();

  const yearBox = el("div", "filter-group", "");
  yearBox.append(el("div", "filter-label", "Year"));
  const yearRow = el("div", "row");
  const yfrom = el("input");
  yfrom.type = "number"; yfrom.min = "1900"; yfrom.placeholder = "from"; yfrom.value = state.yfrom;
  const yto = el("input");
  yto.type = "number"; yto.min = "1900"; yto.placeholder = "to"; yto.value = state.yto;
  yfrom.addEventListener("change", () => updateState({ yfrom: yfrom.value, page: 1 }));
  yto.addEventListener("change", () => updateState({ yto: yto.value, page: 1 }));
  yearRow.append(yfrom, yto);
  yearBox.append(yearRow);
  panel.append(yearBox);

  const ratingBox = el("div", "filter-group");
  ratingBox.append(el("div", "filter-label", "Minimum rating"));
  const rmin = el("input");
  rmin.type = "number"; rmin.min = "0"; rmin.max = "10"; rmin.step = "0.1"; rmin.value = state.rmin;
  rmin.addEventListener("change", () => updateState({ rmin: rmin.value, page: 1 }));
  ratingBox.append(rmin);
  panel.append(ratingBox);

  const addedBox = el("div", "filter-group");
  addedBox.append(el("div", "filter-label", "Added"));
  const added = el("select");
  for (const [value, label] of [["any", "Any time"], ["7", "Last 7 days"], ["30", "Last 30 days"], ["90", "Last 90 days"]]) {
    const opt = el("option", "", label);
    opt.value = value;
    if (state.added === value) opt.selected = true;
    added.append(opt);
  }
  added.addEventListener("change", () => updateState({ added: added.value, page: 1 }));
  addedBox.append(added);
  panel.append(addedBox);

  if (kind === "movie") {
    const extBox = el("div", "filter-group");
    extBox.append(el("div", "filter-label", "File type"));
    const ext = el("select");
    const anyOpt = el("option", "", "Any"); anyOpt.value = "";
    ext.append(anyOpt);
    for (const e of ["mkv", "mp4", "avi", "mov", "wmv", "flv", "m4v", "mpg", "mpeg", "webm"]) {
      const opt = el("option", "", e);
      opt.value = e;
      if (state.ext.includes(e)) opt.selected = true;
      ext.append(opt);
    }
    ext.addEventListener("change", () => updateState({ ext: ext.value ? [ext.value] : [], page: 1 }));
    extBox.append(ext);
    panel.append(extBox);

    const statusBox = el("div", "filter-group");
    statusBox.append(el("div", "filter-label", "Status"));
    const status = el("select");
    for (const [value, label] of [["any", "Any"], ["not_downloaded", "Not downloaded"], ["queued", "Queued"], ["downloaded", "Downloaded"], ["failed", "Failed"]]) {
      const opt = el("option", "", label);
      opt.value = value;
      if (state.status === value) opt.selected = true;
      status.append(opt);
    }
    status.addEventListener("change", () => updateState({ status: status.value, page: 1 }));
    statusBox.append(status);
    panel.append(statusBox);
  }

  details.append(panel);
  loadFilterLists(kind, () => {
    if (itemsShell && itemsShell.filters && itemsShell.filters.refresh) itemsShell.filters.refresh();
  });
  return { root: details, refresh: renderLists };
}

function toggleList(list, value, add) {
  const out = (list || []).filter((v) => v !== value);
  if (add) out.push(value);
  return out;
}

async function loadFilterLists(kind, done) {
  if (filterListsLoaded) { done(); return; }
  try {
    const [srcData, catData, countryData] = await Promise.all([
      fetchJSON("/api/sources"),
      fetchJSON("/api/categories?kind=" + encodeURIComponent(kind)),
      fetchJSON("/api/countries?kind=" + encodeURIComponent(kind)),
    ]);
    sourcesCache = srcData.sources || [];
    categoriesCache = catData.categories || [];
    countriesCache = countryData.countries || [];
    filterListsLoaded = true;
  } catch {
    // The filters stay empty; the table still works.
  }
  done();
}

// -------------------------------------------------------- episodes

async function renderEpisodesView() {
  const seriesId = state.seriesId;
  if (!seriesId) {
    showError("No series selected.");
    return;
  }
  viewEl.textContent = "";

  const back = el("a", "back", "← Back to series");
  back.href = "#/series";
  viewEl.append(back);

  const host = el("div", "episodes");
  viewEl.append(host);

  const load = async (reload) => {
    host.textContent = "";
    host.append(el("p", "loading", "Loading episodes…"));
    let data;
    try {
      data = await fetchJSON("/api/items/" + seriesId + "/episodes" + (reload ? "?reload=1" : ""), {
        headers: { "X-VODka": "1" },
      });
    } catch (err) {
      host.textContent = "";
      host.append(el("p", "error", String(err.message || err)));
      return;
    }
    host.textContent = "";
    host.append(el("h2", "", data.series.title));
    if (data.plot) host.append(el("p", "plot", data.plot));
    const meta = el("p", "meta");
    meta.textContent = data.cached
      ? "Episodes from the cache (24 hours)."
      : "Episodes loaded from the provider.";
    host.append(meta);
    const checked = new Set();
    const queueIds = async (ids) => {
      if (!ids.length) return;
      try {
        const res = await fetchJSON("/api/jobs", {
          method: "POST", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ item_ids: ids, download_again: false }),
        });
        host.append(el("p", "plain", renderMessage("itemsQueued", res.queued, playfulOn).plain));
      } catch (err) { showError(err); }
    };
    host.append(button("Reload episodes", "", () => load(true)));
    host.append(button("Queue checked episodes", "", () => queueIds([...checked])));
    host.append(button("Queue whole series", "", async () => {
      try {
        const res = await fetchJSON("/api/jobs", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ series_id: seriesId }),
        });
        const m = renderMessage("itemsQueued", res.queued, playfulOn);
        host.append(el("p", "plain", m.plain));
      } catch (err) {
        showError(err);
      }
    }));

    // Group by season.
    const seasons = new Map();
    for (const ep of data.episodes || []) {
      const key = ep.season != null ? ep.season : 0;
      if (!seasons.has(key)) seasons.set(key, []);
      seasons.get(key).push(ep);
    }
    if (seasons.size === 0) {
      host.append(el("p", "empty", "This series has no episodes."));
      return;
    }
    const keys = Array.from(seasons.keys()).sort((a, b) => a - b);
    for (const season of keys) {
      host.append(el("h3", "", season > 0 ? "Season " + season : "Specials"));
      host.append(button("Queue season", "", async () => {
        try {
          const res = await fetchJSON("/api/jobs", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ series_id: seriesId, season }),
          });
          host.append(el("p", "plain", renderMessage("itemsQueued", res.queued, playfulOn).plain));
        } catch (err) {
          showError(err);
        }
      }));
      const table = el("table", "episodes-table");
      for (const ep of seasons.get(season)) {
        const tr = el("tr");
        const tdCheck = el("td", "check-col");
        const cb = el("input");
        cb.type = "checkbox";
        cb.checked = checked.has(ep.id);
        cb.addEventListener("change", () => {
          if (cb.checked) checked.add(ep.id); else checked.delete(ep.id);
        });
        tdCheck.append(cb);
        tr.append(tdCheck);
        tr.append(el("td", "num", ep.episode ? String(ep.episode) : ""));
        tr.append(el("td", "title", ep.title));
        tr.append(el("td", "num", ep.extension || ""));
        const tdAct = el("td", "actions");
        tdAct.append(button("Queue", "", () => queueIds([ep.id])));
        tr.append(tdAct);
        table.append(tr);
      }
      host.append(table);
    }
  };
  await load(false);
}

// ---------------------------------------------------------- queue

async function renderQueueView() {
  if (activeEventSource) { activeEventSource.close(); activeEventSource = null; }
  const seq = ++queueRenderSeq;
  viewEl.textContent = "";
  let data;
  try {
    data = await fetchJSON("/api/jobs");
  } catch (err) {
    if (seq === queueRenderSeq) showError(err);
    return;
  }
  const jobs = data.jobs || [];
  if (seq !== queueRenderSeq) return; // a newer render took over
  if (jobs.length === 0) {
    const msg = renderMessage("queueEmpty", undefined, playfulOn);
    const block = el("div", "empty-state");
    if (msg.headline) block.append(el("p", "headline", msg.headline));
    block.append(el("p", "plain", msg.plain));
    viewEl.append(block);
    return;
  }
  // Global actions.
  const bar = el("div", "toolbar");
  const act = async (action, ids) => {
    try {
      await fetchJSON("/api/jobs/actions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ action, job_ids: ids || [], all: !ids || !ids.length }),
      });
      if (seq === queueRenderSeq) renderQueueView();
    } catch (err) {
      showError(err);
    }
  };
  bar.append(button("Pause all", "", () => act("pause_all")), button("Resume all", "", () => act("resume_all")), button("Clear completed", "", () => act("clear_completed")));
  viewEl.append(bar);
  const status = el("p", "status");
  viewEl.append(status);

  const table = el("table", "jobs");
  const head = el("tr");
  for (const label of ["Title", "State", "Progress", "Speed", "Error", "Actions"]) {
    head.append(el("th", "", label));
  }
  const thead = el("thead");
  thead.append(head);
  table.append(thead);
  const tbody = el("tbody");
  const live = new Map(); // job_id -> progress event
  for (const job of jobs) {
    const tr = el("tr");
    tr.append(el("td", "title", job.title));
    tr.append(el("td", "state", job.state));
    let progress = String(job.bytes_done);
    if (job.bytes_total) progress += " / " + job.bytes_total;
    const progressTd = el("td", "num", progress);
    tr.append(progressTd);
    const speedTd = el("td", "num", "");
    tr.append(speedTd);
    const msgTd = el("td", "msg", "");
    if (job.state === "paused") {
      const m = renderMessage("paused", undefined, playfulOn);
      if (m.headline) msgTd.append(el("span", "headline", m.headline + " · "));
      msgTd.append(document.createTextNode(m.plain));
    } else if (job.state === "completed" && job.relative_path) {
      const m = renderMessage("completed", { path: job.relative_path }, playfulOn);
      if (m.headline) msgTd.append(el("span", "headline", m.headline + " · "));
      msgTd.append(document.createTextNode(m.plain));
    } else if (job.state === "queued" && job.next_attempt_at && job.error) {
      const m = renderMessage("retry", { retry: job.attempts, error: job.error, delay: "in a moment" }, playfulOn);
      if (m.headline) msgTd.append(el("span", "headline", m.headline + " · "));
      msgTd.append(document.createTextNode(m.plain));
    } else {
      msgTd.textContent = job.error || "";
    }
    tr.append(msgTd);
    const actions = el("td", "actions");
    const one = (action, label) => button(label, "", () => act(action, [job.id]));
    actions.append(
      one("pause", "Pause"), one("resume", "Resume"), one("cancel", "Cancel"),
      one("retry", "Retry"), one("remove", "Remove"),
      one("move_top", "Move to top"), one("move_up", "Move up"), one("move_down", "Move down")
    );
    tr.append(actions);
    tbody.append(tr);
  }
  table.append(tbody);
  viewEl.append(table);

  // Live updates over SSE; the page recovers by refetching on reconnect.
  const es = new EventSource("/api/events");
  activeEventSource = es;
  es.addEventListener("progress", (ev) => {
    try {
      const p = JSON.parse(ev.data);
      const row = tbody.querySelectorAll("tr")[jobs.findIndex((j) => j.id === p.job_id)];
      if (!row) return;
      row.children[2].textContent = String(p.bytes_done) + (p.has_total ? " / " + p.bytes_total : "");
      row.children[3].textContent = p.speed ? formatSpeed(p.speed) : "";
    } catch {}
  });
  let stateTimer = null;
  es.addEventListener("state", () => {
    clearTimeout(stateTimer);
    stateTimer = setTimeout(() => renderQueueView(), 150);
  });
  es.addEventListener("disk_full", (ev) => {
    try {
      const d = JSON.parse(ev.data);
      const m = renderMessage("diskFull", { size: formatBytes(d.needed) }, playfulOn);
      status.textContent = "";
      if (m.headline) status.append(el("span", "headline", m.headline + " · "));
      status.append(document.createTextNode(m.plain));
    } catch {}
  });
  es.addEventListener("error", () => { /* reconnect is automatic */ });
  // renderView closes the EventSource when leaving the queue view.
  if (activeEventSource !== es) es.close();
}

function formatBytes(n) {
  if (!n) return "some space";
  if (n >= 1e9) return (n / 1e9).toFixed(1) + " GB";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + " MB";
  return n + " bytes";
}

function formatSpeed(bps) {
  if (bps >= 1e6) return (bps / 1e6).toFixed(1) + " MB/s";
  if (bps >= 1000) return (bps / 1000).toFixed(1) + " KB/s";
  return bps + " B/s";
}

// --------------------------------------------------------- sources

async function renderSourcesView() {
  viewEl.textContent = "";
  let data;
  try {
    data = await fetchJSON("/api/sources");
  } catch (err) {
    showError(err);
    return;
  }
  const sources = data.sources || [];

  if (sources.length > 0) {
    const table = el("table", "sources");
    const head = el("tr");
    for (const label of ["Name", "Kind", "Expires", "Last refresh", "Result", ""]) {
      head.append(el("th", "", label));
    }
    const thead = el("thead");
    thead.append(head);
    table.append(thead);
    for (const s of sources) {
      const tr = el("tr");
      tr.append(el("td", "", s.name));
      tr.append(el("td", "", s.kind));
      tr.append(el("td", "num", s.expires_at ? formatDate(s.expires_at) : "—"));
      tr.append(el("td", "num", s.last_refresh_at ? formatDate(s.last_refresh_at) : "never"));
      const result = el("td", "result");
      if (s.refreshing) {
        result.append(el("span", "", "refreshing…"));
      } else if (s.last_error) {
        result.append(el("span", "error", s.last_error));
      } else if (s.last_refresh_stats) {
        result.append(el("span", "", formatStats(s.kind, s.last_refresh_stats)));
      } else {
        result.append(el("span", "", "—"));
      }
      const actions = el("td", "actions");
      const refreshBtn = button("Refresh", "", () => doRefresh(s));
      refreshBtn.disabled = !!s.refreshing;
      const delBtn = button("Delete", "", () => doDelete(s));
      actions.append(refreshBtn, delBtn);
      tr.append(result, actions);
      table.append(tr);
    }
    viewEl.append(table);
  } else {
    viewEl.append(el("p", "empty", "No sources yet. Add one below."));
  }

  viewEl.append(buildAddSourceForm());
}

// formatStats renders the refresh counts of spec section 4.2.
function formatStats(kind, stats) {
  const parts = [];
  if (stats.movies != null) parts.push(stats.movies + " movies");
  if (stats.series != null) parts.push(stats.series + " series");
  if (stats.episodes != null) parts.push(stats.episodes + " episodes");
  if (stats.live_skipped != null) parts.push(stats.live_skipped + " live skipped");
  if (stats.unrecognized_skipped != null) parts.push(stats.unrecognized_skipped + " unrecognized skipped");
  if (stats.skipped_movies != null && stats.skipped_movies > 0) parts.push(stats.skipped_movies + " movies skipped");
  if (stats.skipped_series != null && stats.skipped_series > 0) parts.push(stats.skipped_series + " series skipped");
  return parts.join(" · ") || "refreshed";
}

async function doRefresh(s) {
  try {
    await fetchJSON("/api/sources/" + s.id + "/refresh", { method: "POST" });
  } catch (err) {
    showError(err);
    return;
  }
  // Poll until the refresh finishes, then show the counts.
  for (let i = 0; i < 300; i++) {
    await new Promise((r) => setTimeout(r, 1000));
    try {
      const data = await fetchJSON("/api/sources");
      const now = (data.sources || []).find((x) => x.id === s.id);
      if (!now || !now.refreshing) {
        renderSourcesView();
        return;
      }
    } catch {
      return;
    }
  }
  renderSourcesView();
}

function doDelete(s) {
  if (!window.confirm('Delete source "' + s.name + '"? Its unfinished jobs are cancelled and its items are hidden. This cannot be undone.')) {
    return;
  }
  fetchJSON("/api/sources/" + s.id, { method: "DELETE" })
    .then(renderSourcesView)
    .catch(showError);
}

function buildAddSourceForm() {
  const form = el("details", "add-source");
  form.append(el("summary", "", "Add a source"));
  const panel = el("div", "filter-panel");

  const name = el("input");
  name.placeholder = "Name";
  const kindSel = el("select");
  for (const [value, label] of [["xtream", "Xtream Codes"], ["m3u_url", "M3U playlist URL"]]) {
    const opt = el("option", "", label);
    opt.value = value;
    kindSel.append(opt);
  }

  const xtreamFields = el("div", "row");
  const baseURL = el("input");
  baseURL.placeholder = "Server URL";
  const username = el("input");
  username.placeholder = "Username";
  const password = el("input");
  password.type = "password";
  password.placeholder = "Password";
  xtreamFields.append(baseURL, username, password);

  const playlistURL = el("input");
  playlistURL.placeholder = "Playlist URL";
  const m3uFields = el("div", "row");
  m3uFields.append(playlistURL);

  const showFields = () => {
    xtreamFields.hidden = kindSel.value !== "xtream";
    m3uFields.hidden = kindSel.value !== "m3u_url";
  };
  kindSel.addEventListener("change", showFields);
  showFields();

  const status = el("p", "test-status");
  const testBtn = button("Test", "", async () => {
    status.textContent = "Testing…";
    try {
      const body = sourceBody();
      const out = await fetchJSON("/api/sources/test", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      let text = "Credentials work. Status: " + (out.status || "?");
      if (out.max_connections) text += ", max connections: " + out.max_connections;
      if (out.expires_at) text += ", expires: " + formatDate(out.expires_at);
      if (out.xtream_suggestion) {
        text +=
          ". This playlist looks like an Xtream get.php URL: adding it as Xtream would provide ratings, dates and series structure.";
      }
      status.textContent = text;
      status.className = "test-status ok";
    } catch (err) {
      status.textContent = String(err.message || err);
      status.className = "test-status error";
    }
  });
  const addBtn = button("Add source", "", async () => {
    try {
      await fetchJSON("/api/sources", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(sourceBody()),
      });
      renderSourcesView();
    } catch (err) {
      status.textContent = String(err.message || err);
      status.className = "test-status error";
    }
  });

  function sourceBody() {
    const body = { name: name.value.trim(), kind: kindSel.value };
    if (kindSel.value === "xtream") {
      body.base_url = baseURL.value.trim();
      body.username = username.value.trim();
      body.password = password.value;
    } else {
      body.playlist_url = playlistURL.value.trim();
    }
    return body;
  }

  panel.append(name, kindSel, xtreamFields, m3uFields, testBtn, addBtn, status);
  form.append(panel);
  return form;
}

// -------------------------------------------------------- settings

async function renderSettingsView() {
  viewEl.textContent = "";
  viewEl.append(el("h2", "", "Settings"));
  let settings = {};
  try {
    settings = (await fetchJSON("/api/settings")).settings || {};
  } catch {
    settings = {};
  }
  playfulOn = settings.playful_messages !== "false";
  localStorage.setItem("vodka.playful", playfulOn ? "1" : "0");
  const playful = el("label", "setting");
  const cb = el("input");
  cb.type = "checkbox";
  cb.checked = playfulOn;
  cb.addEventListener("change", async () => {
    playfulOn = cb.checked;
    localStorage.setItem("vodka.playful", playfulOn ? "1" : "0");
    try {
      await fetchJSON("/api/settings", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ playful_messages: playfulOn ? "true" : "false" }),
      });
    } catch (err) {
      showError(err);
    }
  });
  playful.append(cb, document.createTextNode(" Playful messages"));
  viewEl.append(playful);
  viewEl.append(el("p", "note", "Turn playful messages off to see only the plain explanations."));

  const saveStatus = el("p", "test-status");
  for (const [key, label, kind] of [
    ["movie_template", "Movie file name template", "movie"],
    ["episode_template", "Episode file name template", "episode"],
  ]) {
    const box = el("div", "filter-group");
    box.append(el("div", "filter-label", label));
    const input = el("input", "template-input");
    input.dataset.key = key;
    input.value = settings[key] || "";
    const preview = el("p", "preview", "");
    const previewPath = async () => {
      try {
        const data = await fetchJSON("/api/settings/preview", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ kind, template: input.value }),
        });
        preview.textContent = data.path;
      } catch (err) {
        preview.textContent = String(err.message || err);
      }
    };
    input.addEventListener("input", previewPath);
    box.append(input, preview);
    viewEl.append(box);
    await previewPath();
  }
  const extraFields = {};
  for (const [key, label] of [["global_max", "Maximum simultaneous downloads (1-10)"], ["download_dir", "Download folder (applies after restart)"]]) {
    const box = el("div", "filter-group");
    box.append(el("div", "filter-label", label));
    const input = el("input", "extra-input");
    input.dataset.key = key;
    input.value = settings[key] || "";
    box.append(input);
    viewEl.append(box);
    extraFields[key] = input;
  }
  const save = button("Save settings", "", async () => {
    try {
      const body = {};
      viewEl.querySelectorAll(".template-input").forEach((inp) => {
        body[inp.dataset.key] = inp.value;
      });
      for (const key in extraFields) {
        if (extraFields[key].value.trim() !== "") body[key] = extraFields[key].value.trim();
      }
      await fetchJSON("/api/settings", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      saveStatus.textContent = "Saved.";
      saveStatus.className = "test-status ok";
    } catch (err) {
      saveStatus.textContent = String(err.message || err);
      saveStatus.className = "test-status error";
    }
  });
  viewEl.append(save, saveStatus);
}

// Initial render.
renderView();