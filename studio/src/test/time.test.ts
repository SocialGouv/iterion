// A written timestamp that is still in the future is a time bomb in a test:
// whatever reads it as the expiry of something live refuses it the day it
// passes, and the test goes red everywhere it runs. This guard reads every
// test source of the studio and refuses each such literal by its place. A
// past timestamp is a fixture and stays; a future one is computed (./time).
import { describe, expect, it } from "vitest";

import { allFiles } from "@/__tests__/a11y/_scanner";

const THIS_FILE = "/src/test/time.test.ts";

// A quoted timestamp: a date, then a time and its zone. Built from pieces so
// that the fixtures below are the only written timestamps in this file, and
// this file is outside its own sweep.
const TIMESTAMP = new RegExp(
  `["'\`](20\\d\\d-\\d\\d-\\d\\dT\\d\\d:\\d\\d(?::\\d\\d)?(?:\\.\\d+)?(?:Z|[+-]\\d\\d:\\d\\d))["'\`]`,
  "g",
);

const isTestSource = (path: string): boolean => /__tests__|\.test\.|\.spec\.|\/test\//.test(path);

/** `path:line  timestamp`, for every quoted timestamp of `files` that is after `now`. */
export function futureTimestamps(files: [string, string][], now: number): string[] {
  const hits: string[] = [];
  for (const [path, src] of files) {
    if (path === THIS_FILE || !isTestSource(path)) continue;
    src.split("\n").forEach((line, i) => {
      for (const [, stamp] of line.matchAll(TIMESTAMP)) {
        // An unparsable stamp is NaN, and NaN is never after `now`.
        if (stamp !== undefined && Date.parse(stamp) > now) hits.push(`${path}:${i + 1}  ${stamp}`);
      }
    });
  }
  return hits;
}

describe("a test source of the studio holds no written timestamp that is still in the future", () => {
  const now = Date.parse("2026-12-01T08:00:00.000Z");

  it("refuses a future timestamp wherever a test writes one, and nothing else", () => {
    const written: [string, string][] = [
      ["/src/x/a.test.ts", `const E = "2031-01-01T00:00:00.000Z";`],
      ["/src/x/__tests__/b.test.tsx", `meExpiresAt = "2030-06-01T00:00:00Z";`],
    ];
    expect(futureTimestamps(written, now)).toEqual([
      "/src/x/a.test.ts:1  2031-01-01T00:00:00.000Z",
      "/src/x/__tests__/b.test.tsx:1  2030-06-01T00:00:00Z",
    ]);
    // A past timestamp is a fixture, and a production source is out of scope.
    const allowed: [string, string][] = [
      ["/src/x/a.test.ts", `stale.expires_at = "2020-01-01T00:00:00.000Z";`],
      ["/src/x/api.ts", `const E = "2031-01-01T00:00:00.000Z";`],
    ];
    expect(futureTimestamps(allowed, now)).toEqual([]);
  });

  it("finds none", () => {
    // The sweep is not blind: it reads the sign-out machine's tests.
    expect(allFiles.map(([path]) => path)).toEqual(
      expect.arrayContaining([
        "/src/__tests__/signOutMachineTransitions.test.tsx",
        "/src/__tests__/signOutMachineModel.test.tsx",
      ]),
    );
    expect(futureTimestamps(allFiles, Date.now())).toEqual([]);
  });
});
