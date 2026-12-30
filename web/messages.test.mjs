import { test } from "node:test";
import assert from "node:assert/strict";
import { render, messageKeys } from "./messages.js";

test("every section 14 moment has a message", () => {
  const expected = [
    "queueEmpty",
    "itemsQueued",
    "downloading",
    "retry",
    "paused",
    "completed",
    "diskFull",
    "sourceLimit",
    "cleared",
  ];
  for (const name of expected) {
    assert.ok(messageKeys.includes(name), "missing message: " + name);
  }
});

test("empty queue", () => {
  const m = render("queueEmpty");
  assert.equal(m.headline, "Nothing on the bar. Go order something.");
  assert.equal(m.plain, "The download queue is empty.");
});

test("items queued: singular and plural", () => {
  const one = render("itemsQueued", 1);
  assert.equal(one.headline, "1 shot lined up");
  assert.equal(one.plain, "1 item added to the queue.");
  const many = render("itemsQueued", 7);
  assert.equal(many.headline, "7 shots lined up");
  assert.equal(many.plain, "7 items added to the queue.");
});

test("downloading with and without a known total", () => {
  const known = render("downloading", { percent: "42%", speed: "10 MB/s", remaining: "1:20" });
  assert.equal(known.headline, "Pouring…");
  assert.equal(known.plain, "Downloading: 42%, 10 MB/s, 1:20 left.");
  // Unknown total: no percentage, no time left.
  const unknown = render("downloading", { percent: null, speed: "10 MB/s", remaining: null });
  assert.equal(unknown.plain, "Downloading: 10 MB/s.");
  assert.ok(!unknown.plain.includes("%"));
});

test("waiting to retry", () => {
  const m = render("retry", { retry: 2, error: "connection reset", delay: "30 s" });
  assert.equal(m.headline, "One more shot (2 of 5)");
  assert.equal(m.plain, "connection reset. Retrying in 30 s.");
});

test("paused and completed", () => {
  const p = render("paused");
  assert.equal(p.headline, "Pacing yourself");
  assert.equal(p.plain, "Paused. Resume to continue.");
  const c = render("completed", { path: "Movies/Film (2020)/Film (2020).mkv" });
  assert.equal(c.headline, "Bottoms up");
  assert.equal(c.plain, "Saved to Movies/Film (2020)/Film (2020).mkv.");
});

test("disk full", () => {
  const m = render("diskFull", { size: "2 GB" });
  assert.equal(m.headline, "You're cut off");
  assert.equal(m.plain, "Not enough disk space. Free up 2 GB to continue.");
});

test("source download limit changes the headline", () => {
  const one = render("sourceLimit", { limit: 1 });
  assert.equal(one.headline, "Bartender says one at a time");
  assert.equal(one.plain, "Waiting: this source allows 1 at once.");
  const many = render("sourceLimit", { limit: 3 });
  assert.equal(many.headline, "Bartender says wait your turn");
  assert.equal(many.plain, "Waiting: this source allows 3 at once.");
});

test("completed jobs cleared: singular and plural", () => {
  const one = render("cleared", 1);
  assert.equal(one.headline, "Empties cleared");
  assert.equal(one.plain, "Removed 1 completed job from the list. Files were not deleted.");
  const many = render("cleared", 4);
  assert.equal(many.plain, "Removed 4 completed jobs from the list. Files were not deleted.");
});

test("playful off shows only the plain explanation", () => {
  for (const name of messageKeys) {
    const m = render(name, sampleArgs(name), false);
    assert.equal(m.headline, null, name + " must have no headline when playful is off");
    assert.ok(m.plain && m.plain.length > 0, name + " lost its plain explanation");
  }
});

test("playful headline never appears without the plain explanation", () => {
  for (const name of messageKeys) {
    const args = sampleArgs(name);
    const m = render(name, args, true);
    assert.ok(m.headline, name + " lost its headline");
    assert.ok(m.plain, name + " has no plain explanation");
  }
});

// sampleArgs provides arguments every message needs.
function sampleArgs(name) {
  switch (name) {
    case "itemsQueued":
    case "cleared":
      return 3;
    case "downloading":
      return { percent: "10%", speed: "1 MB/s", remaining: "2:00" };
    case "retry":
      return { retry: 1, error: "e", delay: "10 s" };
    case "completed":
      return { path: "p" };
    case "diskFull":
      return { size: "1 GB" };
    case "sourceLimit":
      return { limit: 2 };
    default:
      return undefined;
  }
}

test("unknown messages are refused", () => {
  assert.throws(() => render("nope"));
});