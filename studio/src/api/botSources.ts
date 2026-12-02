// Bot-sources client — team-authored bot bundles under
// /api/teams/{id}/bot-sources/*. This is the writable, tenant-scoped bot store
// that makes cloud bot editing possible: the studio editor persists here (via
// the botsource:// virtual path in client.ts openFile/saveFile), and the Bots
// gallery uses fork/create/delete through this module.
//
// Cookie-session-authed like the config-editor client — rides the shared
// apiRequest so refresh + 401 handling apply.

import { apiRequest, guard404 } from "./client";

export interface BotSourceMeta {
  id: string;
  slug: string;
  origin?: string;
  version: number;
  created_by?: string;
  updated_by?: string;
  created_at?: string;
  updated_at?: string;
}

export interface BotSourceFull extends BotSourceMeta {
  files: Record<string, string>;
  /** sha256 of each file's content as answered — what a raw edit of one
   *  presents back to replace exactly that text. */
  file_sha256?: Record<string, string>;
}

function base(teamID: string): string {
  return `/api/teams/${encodeURIComponent(teamID)}/bot-sources`;
}

// listBotSources returns the team's authored bots (metadata only). 404 (feature
// off) surfaces as a typed FeatureUnavailableError.
export function listBotSources(teamID: string): Promise<BotSourceMeta[]> {
  return guard404("bot-sources", async () => {
    const r = await apiRequest<{ bot_sources: BotSourceMeta[] }>(base(teamID));
    return r.bot_sources ?? [];
  });
}

export function getBotSource(teamID: string, slug: string): Promise<BotSourceFull> {
  return apiRequest<BotSourceFull>(`${base(teamID)}/${encodeURIComponent(slug)}`);
}

// putBotSource creates or replaces a whole bundle. The server compiles it and
// returns 400 with diagnostics if it doesn't compile. `claim` is the digest
// rule's whole-bundle form — the id, the version and, per file the push
// REPLACES or OMITS, the digest the read that seeded it issued; a creation
// (no version) decides on the bot's absence and carries none.
export function putBotSource(
  teamID: string,
  slug: string,
  files: Record<string, string>,
  version?: number,
  claim?: { id: string; storedSha256?: Record<string, string> },
): Promise<BotSourceFull> {
  return apiRequest<BotSourceFull>(`${base(teamID)}/${encodeURIComponent(slug)}`, {
    method: "PUT",
    body: JSON.stringify({
      files,
      version,
      ...(version && claim ? { id: claim.id } : {}),
      ...(claim?.storedSha256 ? { stored_sha256: claim.storedSha256 } : {}),
    }),
  });
}

// BotSourceView is what a bundle write answers (PUT and import): the stored
// bundle plus the warnings the write raised (a slug that differs from the
// manifest name, …).
export interface BotSourceView extends BotSourceFull {
  warnings?: string[];
}

// What importBotSource sends: a .botz archive (zip or tar.gz) as the `file`
// part, or a folder as one `files` part per file, named by its path under the
// folder. Contents go as raw bytes: the server's bundle reader decides what a
// bundle contains and refuses a non-UTF-8 file by name.
export type BotSourceUpload =
  | { kind: "archive"; file: File }
  | { kind: "folder"; entries: Array<{ path: string; file: File }> };

// importBotSource uploads a bundle into the team store under `slug`, through
// the same compile the editor's writes pass. An existing slug is refused
// (409) unless `replace` is set. `version` and `id` are the stored row the
// caller read before deciding to replace it: a row at another version or
// identity, or none, is a 409 rather than overwritten. The browser types the
// multipart body itself (apiRequest leaves FormData's Content-Type alone).
export function importBotSource(
  teamID: string,
  slug: string,
  upload: BotSourceUpload,
  opts: { replace?: boolean; version?: number; id?: string } = {},
): Promise<BotSourceView> {
  const form = new FormData();
  if (upload.kind === "archive") {
    form.append("file", upload.file);
  } else {
    for (const e of upload.entries) form.append("files", e.file, e.path);
  }
  if (opts.replace) form.append("replace", "true");
  if (opts.version !== undefined) form.append("version", String(opts.version));
  if (opts.id !== undefined) form.append("id", opts.id);
  return apiRequest<BotSourceView>(`${base(teamID)}/${encodeURIComponent(slug)}/import`, {
    method: "POST",
    body: form,
  });
}

// forkBotSource copies a read-only baked catalog bot into the team store under a
// new slug, so it becomes editable.
export function forkBotSource(
  teamID: string,
  slug: string,
  from: string,
): Promise<BotSourceFull> {
  return apiRequest<BotSourceFull>(`${base(teamID)}/${encodeURIComponent(slug)}/fork`, {
    method: "POST",
    body: JSON.stringify({ from }),
  });
}

// The if-match token every per-file write of a bundle presents: the
// `version` of the bundle the caller READ. The store rejects a write whose
// token no longer matches (409), so a second editor's change is a refusal
// rather than a silent overwrite. Omitting it is last-write-wins — a
// `version` of 0 means "no if-match" in both store twins
// (pkg/botsource/memory.go, mongo.go), which is why the parameter is
// required rather than optional: a caller that has no token has to say so
// in its own words.
export type BotSourceVersion = number | "unchecked";

function ifMatch(version: BotSourceVersion): number | undefined {
  return version === "unchecked" ? undefined : version;
}

// ifMatchQuery is how a BODYLESS write of the family presents its tokens: a
// DELETE body is legal but not reliably forwarded, so the version and the
// bot's identity ride the query. One helper for every such route — the
// `?version=${token ?? ""}` an empty-string token produces is what the
// server refuses rather than reads as absent, so no caller may build this
// string its own way.
function ifMatchQuery(version: BotSourceVersion, id?: string): string {
  const match = ifMatch(version);
  if (match === undefined) {
    return "";
  }
  return `?version=${encodeURIComponent(String(match))}&bot_id=${encodeURIComponent(id ?? "")}`;
}

// deleteBotSource removes a WHOLE bot. It carries the same two tokens the
// per-file delete does — the version the caller READ and the bot's id —
// because the heaviest write of the family cannot be the one with the
// weakest guarantee: a bot deleted and re-created is v1 again, so a version
// alone cannot tell one incarnation of a slug from another. "unchecked" is
// last-write-wins, said in the caller's own words.
export function deleteBotSource(
  teamID: string,
  slug: string,
  version: BotSourceVersion,
  id?: string,
): Promise<void> {
  const query = ifMatchQuery(version, id);
  return apiRequest<void>(`${base(teamID)}/${encodeURIComponent(slug)}${query}`, {
    method: "DELETE",
  });
}

// putBotSourceFile writes one raw file into an existing bundle (skills/*.md,
// manifest.yaml, …). Distinct from the editor's document save path (which
// unparses a .bot document first) — this takes verbatim text. The server
// re-validates the whole bundle and returns 400 if it no longer compiles.
//
// storedSha256 is the digest of the stored text the edit was made from
// (BotSourceFull.file_sha256 of the read that seeded it): the write's claim
// that it replaces exactly those bytes, which the server checks (409 when
// they differ). It is also what lets a raw edit replace a `.bot` the
// server's reader refuses as stored (past its read budget) — a write
// without it is refused there (422), since the editor's document of such a
// file is a salvage. Omitted for a file that does not exist yet.
export function putBotSourceFile(
  teamID: string,
  slug: string,
  rel: string,
  content: string,
  version: BotSourceVersion,
  storedSha256?: string,
  id?: string,
): Promise<BotSourceFull> {
  const path = rel.split("/").map(encodeURIComponent).join("/");
  return apiRequest<BotSourceFull>(
    `${base(teamID)}/${encodeURIComponent(slug)}/files/${path}`,
    {
      method: "PUT",
      body: JSON.stringify({
        content,
        version: ifMatch(version),
        // The digest rule: the bot's identity as the read answered it, with
        // its version — a bot deleted and re-created is a new id, and takes
        // no old client's write.
        ...(ifMatch(version) !== undefined && id ? { id } : {}),
        ...(storedSha256 ? { stored_sha256: storedSha256 } : {}),
      }),
    },
  );
}

// deleteBotSourceFile removes one file from an existing bundle. The token
// travels in the query rather than the body: a DELETE body is legal but not
// reliably forwarded, and this is the one route of the family with no body
// of its own. The bot's id rides beside the version — the same identity the
// PUTs present: a bot deleted and re-created is a new id, and takes no old
// client's delete.
export function deleteBotSourceFile(
  teamID: string,
  slug: string,
  rel: string,
  version: BotSourceVersion,
  id?: string,
): Promise<BotSourceFull> {
  const path = rel.split("/").map(encodeURIComponent).join("/");
  return apiRequest<BotSourceFull>(
    `${base(teamID)}/${encodeURIComponent(slug)}/files/${path}${ifMatchQuery(version, id)}`,
    { method: "DELETE" },
  );
}
