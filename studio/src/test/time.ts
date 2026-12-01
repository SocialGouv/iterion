// The expiry of something a test needs LIVE — a session, a token, a grant —
// is computed. A written date is in the future only until it passes: the code
// under test then reads it as expired, and the test goes red on that day,
// wherever it runs. The guard over the written ones is ./time.test.ts.
const TEN_YEARS_MS = 10 * 365.25 * 24 * 60 * 60 * 1000;

/** The ISO instant ten years after `now` (the clock, by default). */
export function aLiveExpiry(now: number = Date.now()): string {
  return new Date(now + TEN_YEARS_MS).toISOString();
}
