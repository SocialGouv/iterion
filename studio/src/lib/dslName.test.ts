import { readFileSync } from "node:fs";

import { describe, expect, it } from "vitest";

import {
  DECLARATION_RESERVED,
  DSL_NAME_MAX_RUNES,
  EDGE_CLAUSE_RESERVED,
  dslDeclNameError,
  dslLoopNameError,
  dslNameError,
  dslNameProblem,
  dslWhenConditionError,
  isDslName,
  suggestDslName,
} from "./dslName";

// The parser's verdict on every name of the corpus — keywords, Unicode
// letters and digits, leading digits, dashes, dots, quotes, the length cap —
// written by pkg/dsl/unparse TestTheNameFixtureIsTheParsersVerdict, which
// asserts it against a real unparse -> parse round trip.
interface NameFixture {
  max_runes: number;
  names: { name: string; reads: boolean }[];
  reserved: { declaration: string[]; loop: string[]; when: string[] };
}
const fixture: NameFixture = JSON.parse(
  readFileSync(new URL("../../../pkg/dsl/unparse/testdata/dsl_names.json", import.meta.url), "utf8"),
);

// The studio's name fields hold the .bot lexer's rule: a field that took
// `fix loop` or `user-input` produced a file the save then refused with the
// parser's errors at columns the author never wrote.
describe("dslName", () => {
  it("is the parser's rule on every name of the corpus", () => {
    expect(fixture.names.length).toBeGreaterThan(100);
    expect(DSL_NAME_MAX_RUNES).toBe(fixture.max_runes);
    for (const { name, reads } of fixture.names) {
      expect(isDslName(name), JSON.stringify(name.slice(0, 40))).toBe(reads);
      expect(dslNameProblem(name) === null, JSON.stringify(name.slice(0, 40))).toBe(reads);
    }
  });

  it("refuses the reserved targets as a declaration's name, as the parser does", () => {
    expect([...DECLARATION_RESERVED]).toEqual(fixture.reserved.declaration);
    for (const word of fixture.reserved.declaration) {
      expect(dslDeclNameError(word), word).toContain("reserved target");
      // Elsewhere — a schema field, a loop — the word is a name.
      expect(dslNameError(word), word).toBeNull();
    }
    expect(dslDeclNameError("review")).toBeNull();
    expect(dslDeclNameError("code-review")).toContain("code_review");
  });

  it("refuses the words an edge clause reads itself, as the parser does", () => {
    expect([...EDGE_CLAUSE_RESERVED.loop]).toEqual(fixture.reserved.loop);
    expect([...EDGE_CLAUSE_RESERVED.when]).toEqual(fixture.reserved.when);
    for (const word of fixture.reserved.loop) {
      expect(dslLoopNameError(word), word).toContain("Not a loop name");
      expect(isDslName(dslLoopNameError(word)?.split("e.g. ")[1] ?? ""), word).toBe(true);
    }
    for (const word of fixture.reserved.when) {
      expect(dslWhenConditionError(word, false), word).toContain("Not a condition name");
      // Negated, the word is the name after `when not`, which reads.
      expect(dslWhenConditionError(word, true), word).toBeNull();
    }
    expect(dslLoopNameError("fix_loop")).toBeNull();
    expect(dslLoopNameError("fix loop")).toContain("fix_loop");
    expect(dslWhenConditionError("approved", false)).toBeNull();
  });

  it("says why a name is refused and offers one that works", () => {
    expect(dslNameError("fix loop")).toContain("fix_loop");
    expect(dslNameError("fix loop")).toContain('it holds " "');
    expect(dslNameError("2nd")).toContain("_2nd");
    expect(dslNameError("2nd")).toContain("it starts with a digit");
    expect(dslNameError("n".repeat(DSL_NAME_MAX_RUNES + 1))).toContain(`it runs ${DSL_NAME_MAX_RUNES + 1} runes`);
    expect(dslNameError("fix_loop")).toBeNull();
    // Empty is the caller's to word: some fields allow none while typing.
    expect(dslNameError("")).toBeNull();
  });

  it("suggests a spelling the parser reads", () => {
    const names = ["fix loop", "user-input", '"quoted"', "2nd", "цикл правок", "", "n".repeat(DSL_NAME_MAX_RUNES + 5)];
    for (const { name } of fixture.names) names.push(name);
    for (const name of names) {
      expect(isDslName(suggestDslName(name)), JSON.stringify(name.slice(0, 40))).toBe(true);
    }
  });
});
