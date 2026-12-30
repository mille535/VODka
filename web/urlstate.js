// URL state for the library views (spec section 5: filters, sort and
// page are kept in the browser URL, so reload and back work). The
// state lives in the hash: #/movies?q=...&sort=title&page=2. Pure
// logic, tested without a browser (web/*.test.mjs).

export const VIEWS = ["movies", "series", "episodes", "queue", "sources", "settings"];

// Defaults: values that are not written into the URL.
export const DEFAULTS = {
  q: "",
  src: [],
  cat: [],
  yfrom: "",
  yto: "",
  rmin: "",
  added: "any",
  ext: [],
  country: [],
  status: "any",
  sort: "title",
  order: "asc",
  page: 1,
};

function listParam(p, name) {
  const v = p.get(name);
  if (!v) return [];
  return v
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s !== "");
}

// parseHash turns a location.hash into the full state object.
export function parseHash(hash) {
  let h = String(hash || "").replace(/^#\/?/, "");
  const qi = h.indexOf("?");
  const path = qi >= 0 ? h.slice(0, qi) : h;
  const query = qi >= 0 ? h.slice(qi + 1) : "";
  const parts = path.split("/").filter((s) => s !== "");

  let view = parts[0] || "movies";
  if (!VIEWS.includes(view)) {
    view = "movies";
  }
  const state = { view };
  if (view === "episodes") {
    state.seriesId = parseInt(parts[1], 10) || null;
  }

  const p = new URLSearchParams(query);
  state.q = p.get("q") || DEFAULTS.q;
  state.src = listParam(p, "src");
  state.cat = listParam(p, "cat");
  state.yfrom = p.get("yfrom") || DEFAULTS.yfrom;
  state.yto = p.get("yto") || DEFAULTS.yto;
  state.rmin = p.get("rmin") || DEFAULTS.rmin;
  state.added = p.get("added") || DEFAULTS.added;
  state.ext = listParam(p, "ext");
  state.country = listParam(p, "country");
  state.status = p.get("status") || DEFAULTS.status;
  state.sort = p.get("sort") || DEFAULTS.sort;
  state.order = p.get("order") || DEFAULTS.order;
  const page = parseInt(p.get("page"), 10);
  state.page = Number.isFinite(page) && page >= 1 ? page : 1;
  return state;
}

// formatHash turns the state back into a hash. Defaults are left
// out, so the URL stays short and comparable.
export function formatHash(state) {
  const p = new URLSearchParams();
  if (state.q) p.set("q", state.q);
  if (state.src && state.src.length) p.set("src", state.src.join(","));
  if (state.cat && state.cat.length) p.set("cat", state.cat.join(","));
  if (state.yfrom) p.set("yfrom", String(state.yfrom));
  if (state.yto) p.set("yto", String(state.yto));
  if (state.rmin) p.set("rmin", String(state.rmin));
  if (state.added && state.added !== "any") p.set("added", state.added);
  if (state.ext && state.ext.length) p.set("ext", state.ext.join(","));
  if (state.country && state.country.length) p.set("country", state.country.join(","));
  if (state.status && state.status !== "any") p.set("status", state.status);
  if (state.sort && state.sort !== "title") p.set("sort", state.sort);
  if (state.order && state.order !== "asc") p.set("order", state.order);
  if (state.page && state.page > 1) p.set("page", String(state.page));

  let path = "#/" + (state.view || "movies");
  if (state.view === "episodes" && state.seriesId) {
    path += "/" + state.seriesId;
  }
  const qs = p.toString();
  return qs ? path + "?" + qs : path;
}

// filterKey covers everything that counts as a filter. When it
// changes, the selection clears (spec section 5); the page does not
// belong to it, so changing pages keeps the selection.
export function filterKey(state) {
  return JSON.stringify([
    state.view || "",
    state.seriesId || 0,
    state.q || "",
    (state.src || []).join(","),
    (state.cat || []).join(","),
    state.yfrom || "",
    state.yto || "",
    state.rmin || "",
    state.added || "any",
    (state.ext || []).join(","),
    (state.country || []).join(","),
    state.status || "any",
    state.sort || "title",
    state.order || "asc",
  ]);
}

// isFilterChange reports whether moving from one state to the other
// changes a filter (selection must clear) as opposed to only the page.
export function isFilterChange(oldState, newState) {
  return filterKey(oldState) !== filterKey(newState);
}