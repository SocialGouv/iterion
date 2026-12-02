// A name the .bot syntax reads, as its lexer scans one (pkg/dsl/parser,
// isIdentStart / isIdentPart, MaxIdentifierRunes): a letter or _, then
// letters, digits and _, at most DSL_NAME_MAX_RUNES runes. Letters and
// digits are Unicode's, as Go's unicode.IsLetter / IsDigit. The writer puts
// every node, loop, schema field, vars field, prompt and workflow name down
// bare, so a name outside this shape — a space, a hyphen, a quote — tears
// the saved file apart. The rule is asserted against the parser's verdicts
// (pkg/dsl/unparse/testdata/dsl_names.json, see dslName.test.ts).
const DSL_NAME = /^[\p{L}_][\p{L}\p{Nd}_]*$/u;

/** The lexer's identifier cap (parser.MaxIdentifierRunes). */
export const DSL_NAME_MAX_RUNES = 1024;

const runeCount = (s: string) => [...s].length;

export function isDslName(name: string): boolean {
  return DSL_NAME.test(name) && runeCount(name) <= DSL_NAME_MAX_RUNES;
}

/**
 * dslNameProblem says why the lexer does not read name as one name, null
 * when it does — the same reasons the writer's refusal gives
 * (pkg/dsl/unparse nameProblem).
 */
export function dslNameProblem(name: string): string | null {
  if (name === "") return "it is empty";
  const n = runeCount(name);
  if (n > DSL_NAME_MAX_RUNES) return `it runs ${n} runes`;
  let first = true;
  for (const ch of name) {
    if (first && /\p{Nd}/u.test(ch)) return "it starts with a digit";
    if (!/[\p{L}\p{Nd}_]/u.test(ch)) return `it holds ${JSON.stringify(ch)}`;
    first = false;
  }
  return null;
}

/**
 * dslNameError is the message a name field shows for a name the .bot syntax
 * does not read: why, and the spelling that works; null when the name is
 * fine. Empty names are the caller's to word (some fields allow none).
 */
export function dslNameError(name: string): string | null {
  if (name === "") return null;
  const why = dslNameProblem(name);
  if (why === null) return null;
  return `Not a .bot name (${why}): use letters, digits and _ only, starting with a letter or _ — e.g. ${suggestDslName(name)}`;
}

/**
 * suggestDslName turns every character a name cannot hold into _, prefixes
 * a leading digit with one, and cuts the result to the lexer's cap.
 */
export function suggestDslName(name: string): string {
  const out: string[] = [];
  for (const ch of name) {
    if (/[\p{L}\p{Nd}_]/u.test(ch)) {
      if (out.length === 0 && /\p{Nd}/u.test(ch)) out.push("_");
      out.push(ch);
    } else {
      out.push("_");
    }
  }
  if (out.length === 0) return "_";
  return out.slice(0, DSL_NAME_MAX_RUNES).join("");
}

/**
 * The reserved targets (pkg/dsl/ast ReservedTargets): no node, prompt or
 * schema may be named after them — the parser refuses them as most
 * declarations' names (E011) and the compiler as every node's. Asserted
 * against the fixture's `reserved.declaration`, which the parser writes.
 */
export const DECLARATION_RESERVED: readonly string[] = ["done", "fail"];

/** dslDeclNameError is dslNameError for a node's, a prompt's or a schema's name. */
export function dslDeclNameError(name: string): string | null {
  if (DECLARATION_RESERVED.includes(name)) {
    return `"${name}" is a reserved target and cannot name a declaration — e.g. ${name}_`;
  }
  return dslNameError(name);
}

/**
 * The words an edge clause reads itself at a name's place (pkg/dsl/parser
 * parseEdge): a loop named `foreach` is read as `as foreach …`, a plain
 * `when` condition named `not` as the negation. Asserted against the
 * fixture's `reserved`, which the parser writes.
 */
export const EDGE_CLAUSE_RESERVED: { loop: readonly string[]; when: readonly string[] } = {
  loop: ["foreach"],
  when: ["not"],
};

/** dslLoopNameError is dslNameError for a loop's name. */
export function dslLoopNameError(name: string): string | null {
  if (EDGE_CLAUSE_RESERVED.loop.includes(name)) {
    return `Not a loop name: \`as ${name}\` opens an iteration — e.g. ${name}_`;
  }
  return dslNameError(name);
}

/** dslWhenConditionError is dslNameError for a plain `when` condition. */
export function dslWhenConditionError(name: string, negated: boolean): string | null {
  if (!negated && EDGE_CLAUSE_RESERVED.when.includes(name)) {
    return `Not a condition name: \`when ${name}\` reads as the negation of what follows — e.g. ${name}_`;
  }
  return dslNameError(name);
}
