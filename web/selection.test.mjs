import { test } from "node:test";
import assert from "node:assert/strict";
import { createSelection } from "./selection.js";

test("plain click toggles a row", () => {
  const sel = createSelection();
  const page = [10, 11, 12];
  sel.click(10, 0, page, false);
  assert.equal(sel.size(), 1);
  assert.ok(sel.has(10));
  sel.click(10, 0, page, false);
  assert.equal(sel.size(), 0, "clicking again deselects");
  sel.click(11, 1, page, false);
  sel.click(12, 2, page, false);
  assert.deepEqual(sel.ids().sort(), [11, 12]);
});

test("shift-click selects the range between the clicks", () => {
  const sel = createSelection();
  const page = ["a", "b", "c", "d", "e"];
  sel.click("a", 0, page, false); // anchor at a
  sel.click("e", 4, page, true); // range a..e
  assert.deepEqual(sel.ids().sort(), ["a", "b", "c", "d", "e"]);
});

test("shift-click works backwards and keeps the anchor", () => {
  const sel = createSelection();
  const page = ["a", "b", "c", "d", "e"];
  sel.click("e", 4, page, false); // anchor at e
  sel.click("b", 1, page, true); // range b..e
  assert.deepEqual(sel.ids().sort(), ["b", "c", "d", "e"]);
  // The anchor stays at e, so a further shift-click extends from there.
  sel.click("a", 0, page, true);
  assert.deepEqual(sel.ids().sort(), ["a", "b", "c", "d", "e"]);
});

test("shift-click without an anchor behaves like a plain click", () => {
  const sel = createSelection();
  const page = ["a", "b"];
  sel.click("a", 0, page, true);
  assert.equal(sel.size(), 1);
  assert.ok(sel.has("a"));
});

test("selection persists while changing pages", () => {
  const sel = createSelection();
  sel.click("a", 0, ["a", "b"], false);
  // The user moves to page 2: different IDs, selection untouched.
  sel.click("c", 0, ["c", "d"], false);
  sel.click("d", 1, ["c", "d"], false);
  assert.deepEqual(sel.ids().sort(), ["a", "c", "d"]);
});

test("clear empties everything", () => {
  const sel = createSelection();
  sel.click("a", 0, ["a", "b"], false);
  sel.click("b", 1, ["a", "b"], false);
  sel.clear();
  assert.equal(sel.size(), 0);
  // After clearing, a shift-click has no anchor again.
  sel.click("b", 1, ["a", "b"], true);
  assert.equal(sel.size(), 1);
});

test("selectAll adds many IDs at once", () => {
  const sel = createSelection();
  sel.click("a", 0, ["a", "b"], false);
  sel.selectAll(["b", "c", "d"]);
  assert.equal(sel.size(), 4);
  assert.ok(sel.has("a"));
  assert.ok(sel.has("d"));
});

test("select all matching on top of a partial selection does not duplicate", () => {
  const sel = createSelection();
  sel.click("a", 0, ["a", "b", "c"], false);
  sel.selectAll(["a", "b", "c"]);
  assert.equal(sel.size(), 3);
});

test("remove deselects one row", () => {
  const sel = createSelection();
  sel.selectAll([1, 2, 3]);
  sel.remove(2);
  assert.equal(sel.size(), 2);
  assert.ok(!sel.has(2));
});