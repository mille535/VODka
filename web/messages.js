// All interface messages live in this file (spec section 14). A
// playful headline never appears without the plain explanation
// beside it; when playful messages are off, only the plain
// explanation is shown. Buttons, menus, settings, logs, API
// responses, error codes and job states stay literal and are not
// listed here.

const messages = {
  queueEmpty: () => ({
    headline: "Nothing on the bar. Go order something.",
    plain: "The download queue is empty.",
  }),
  itemsQueued: (n) =>
    n === 1
      ? { headline: "1 shot lined up", plain: "1 item added to the queue." }
      : { headline: `${n} shots lined up`, plain: `${n} items added to the queue.` },
  // When the total size is unknown, percent and time left are left
  // out (spec section 14).
  downloading: ({ percent, speed, remaining }) =>
    percent == null || remaining == null
      ? { headline: "Pouring…", plain: speed ? `Downloading: ${speed}.` : "Downloading." }
      : {
          headline: "Pouring…",
          plain: `Downloading: ${percent}, ${speed}, ${remaining} left.`,
        },
  retry: ({ retry, error, delay }) => ({
    headline: `One more shot (${retry} of 5)`,
    plain: `${error}. Retrying in ${delay}.`,
  }),
  paused: () => ({
    headline: "Pacing yourself",
    plain: "Paused. Resume to continue.",
  }),
  completed: ({ path }) => ({
    headline: "Bottoms up",
    plain: `Saved to ${path}.`,
  }),
  diskFull: ({ size }) => ({
    headline: "You're cut off",
    plain: `Not enough disk space. Free up ${size} to continue.`,
  }),
  // The headline changes with the limit (spec section 14).
  sourceLimit: ({ limit }) => ({
    headline: limit > 1 ? "Bartender says wait your turn" : "Bartender says one at a time",
    plain: `Waiting: this source allows ${limit} at once.`,
  }),
  cleared: (n) =>
    n === 1
      ? {
          headline: "Empties cleared",
          plain: "Removed 1 completed job from the list. Files were not deleted.",
        }
      : {
          headline: "Empties cleared",
          plain: `Removed ${n} completed jobs from the list. Files were not deleted.`,
        },
};

// render returns what to show for one message: the plain explanation
// always, the headline only when playful messages are on. Failed
// jobs, login problems and expired accounts get no headline at all —
// callers must not pass those through here.
export function render(name, args, playful = true) {
  const make = messages[name];
  if (!make) {
    throw new Error("unknown message: " + name);
  }
  const msg = make(args);
  return { headline: playful ? msg.headline : null, plain: msg.plain };
}

// keys lists every message, for tests.
export const messageKeys = Object.keys(messages);