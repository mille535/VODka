import { test } from "node:test";
import assert from "node:assert/strict";
import { parseHash, formatHash, filterKey, isFilterChange, DEFAULTS } from "./urlstate.js";

test("empty hash is the default state", () => {
  const s = parseHash("");
  assert.equal(s.view, "movies");
  assert.equal(s.q, "");
  assert.equal(s.sort, "title");
  assert.equal(s.order, "asc");
  assert.equal(s.page, 1);
  assert.equal(s.added, "any");
  assert.equal(s.status, "any");
  assert.deepEqual(s.src, []);
  assert.deepEqual(s.cat, []);
  assert.deepEqual(s.ext, []);
});

test("unknown views fall back to movies", () => {
  assert.equal(parseHash("#/bogus?q=x").view, "movies");
  assert.equal(parseHash("#").view, "movies");
});

test("episodes view carries the series id", () => {
  const s = parseHash("#/episodes/42");
  assert.equal(s.view, "episodes");
  assert.equal(s.seriesId, 42);
  assert.equal(parseHash("#/episodes").seriesId, null);
});

test("parses every filter parameter", () => {
  const s = parseHash(
    "#/movies?q=cafe+film&src=1,2&cat=5&yfrom=1990&yto=2010&rmin=7&added=30&ext=mkv,mp4&status=queued&sort=rating&order=desc&page=3"
  );
  assert.equal(s.view, "movies");
  assert.equal(s.q, "cafe film");
  assert.deepEqual(s.src, [1, 2].map(String));
  assert.deepEqual(s.src, ["1", "2"]);
  assert.deepEqual(s.cat, ["5"]);
  assert.equal(s.yfrom, "1990");
  assert.equal(s.yto, "2010");
  assert.equal(s.rmin, "7");
  assert.equal(s.added, "30");
  assert.deepEqual(s.ext, ["mkv", "mp4"]);
  assert.equal(s.status, "queued");
  assert.equal(s.sort, "rating");
  assert.equal(s.order, "desc");
  assert.equal(s.page, 3);
});

test("invalid page and list values are handled", () => {
  assert.equal(parseHash("#/movies?page=0").page, 1);
  assert.equal(parseHash("#/movies?page=-4").page, 1);
  assert.equal(parseHash("#/movies?page=abc").page, 1);
  assert.deepEqual(parseHash("#/movies?src=").src, []);
  assert.deepEqual(parseHash("#/movies?src=1,,2,").src, ["1", "2"]);
});

test("formatHash leaves out defaults", () => {
  assert.equal(formatHash(parseHash("")), "#/movies");
  assert.equal(formatHash(parseHash("#/series")), "#/series");
  // A state with only defaults formats to the bare view.
  const s = parseHash("#/movies?q=&sort=title&order=asc&page=1&added=any&status=any");
  assert.equal(formatHash(s), "#/movies");
});

test("formatHash writes non-default values", () => {
  const s = {
    view: "movies",
    q: "cafe film",
    src: ["1", "2"],
    cat: [],
    yfrom: "",
    yto: "",
    rmin: "",
    added: "any",
    ext: [],
    status: "any",
    sort: "title",
    order: "asc",
    page: 4,
  };
  assert.equal(formatHash(s), "#/movies?q=cafe+film&src=1%2C2&page=4");
});

test("round trip keeps the state", () => {
  const states = [
    parseHash("#/series"),
    parseHash("#/queue"),
    parseHash("#/sources"),
    parseHash("#/settings"),
    parseHash("#/episodes/7?sort=added&order=desc"),
    parseHash("#/movies?q=a+b&status=downloaded&sort=rating&order=desc&page=12"),
  ];
  for (const s of states) {
    assert.deepEqual(parseHash(formatHash(s)), s, "round trip of " + formatHash(s));
  }
});

test("filterKey ignores the page but not the filters", () => {
  const a = parseHash("#/movies?q=x&page=1");
  const b = parseHash("#/movies?q=x&page=5");
  const c = parseHash("#/movies?q=y&page=1");
  const d = parseHash("#/movies?q=x&status=queued&page=1");
  assert.equal(isFilterChange(a, b), false, "page change is not a filter change");
  assert.equal(isFilterChange(a, c), true);
  assert.equal(isFilterChange(a, d), true);
  assert.equal(filterKey(a), filterKey(b));
});

test("DEFAULTS are not mutated by parseHash", () => {
  parseHash("#/movies?q=x");
  assert.deepEqual(DEFAULTS.src, []);
  assert.equal(DEFAULTS.q, "");
});