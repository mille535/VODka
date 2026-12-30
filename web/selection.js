// Checkbox selection for the table (spec section 5): a checkbox per
// row, Shift-click for a range, the selection persists while changing
// pages and clears when filters change. Pure logic, tested without a
// browser (web/*.test.mjs).

export function createSelection() {
  const selected = new Set();
  // anchorIndex is the row index of the last plain click within its
  // page; Shift-click extends from it.
  let anchorIndex = null;

  return {
    size() {
      return selected.size;
    },
    has(id) {
      return selected.has(id);
    },
    ids() {
      return Array.from(selected);
    },
    // clear empties the selection; the app calls it when the filters
    // change.
    clear() {
      selected.clear();
      anchorIndex = null;
    },
    // click handles one checkbox click. pageIds is the ordered list
    // of row IDs on the current page. A plain click toggles the row
    // and sets the anchor; a Shift-click with an anchor selects the
    // whole range between the two rows (inclusive) without changing
    // the anchor.
    click(id, index, pageIds, shift) {
      if (shift && anchorIndex !== null) {
        const a = Math.min(anchorIndex, index);
        const b = Math.max(anchorIndex, index);
        for (let i = a; i <= b && i < pageIds.length; i++) {
          selected.add(pageIds[i]);
        }
        return;
      }
      if (selected.has(id)) {
        selected.delete(id);
      } else {
        selected.add(id);
      }
      anchorIndex = index;
    },
    // selectAll adds many IDs, for "select all N matching".
    selectAll(ids) {
      for (const id of ids) {
        selected.add(id);
      }
    },
    remove(id) {
      selected.delete(id);
    },
    // resetAnchor forgets the Shift-click anchor without clearing
    // the selection (used when the page changes).
    resetAnchor() {
      anchorIndex = null;
    },
  };
}