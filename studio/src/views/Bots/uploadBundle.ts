// Pure helpers of the bot upload: the picked source, the bot id derived
// from it, and the folder pick.

/** One file of a folder pick: its path under the picked folder, and the
 *  file itself, sent as raw bytes. */
export interface FolderEntry {
  path: string;
  file: File;
}

/** What the operator picked: a .botz archive, or a folder sent file by file.
 *  Both go to the import endpoint, whose bundle reader is the one definition
 *  of what a bundle contains (skipped trees, UTF-8 refusal naming the file). */
export type UploadSource =
  | { kind: "botz"; file: File }
  | { kind: "folder"; name: string; entries: FolderEntry[]; manifestName: string | null };

export const SLUG_RE = /^[a-z0-9_-]+$/;

/** A bot id from any name: lowercase, `-` for anything outside [a-z0-9_-]. */
export function slugFrom(name: string): string {
  return name
    .toLowerCase()
    .replace(/\.(botz|zip|tgz|tar\.gz)$/, "")
    .replace(/[^a-z0-9_-]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

/** The `name:` at the top level of a manifest's text, when there is one. */
export function manifestNameOf(manifest: string): string | null {
  const m = /^name:\s*["']?([^"'\s#]+)/m.exec(manifest);
  return m?.[1] ?? null;
}

// Trees the server's bundle reader drops (botsource skipBundleEntry). They
// are left out of the request only to keep it small — a .git/ or
// node_modules/ can outweigh the upload limit; the server stays the
// authority on what a bundle contains.
const DROPPED_TREES = new Set([".git", ".devbox", ".iterion", "node_modules", "__pycache__"]);

/**
 * A folder pick as upload entries: paths relative to the picked folder (its
 * own name is the first segment of every webkitRelativePath), file contents
 * untouched. Only the root manifest is read, to propose the bot id.
 */
export async function readFolder(list: FileList | File[]): Promise<{
  name: string;
  entries: FolderEntry[];
  manifestName: string | null;
}> {
  const entries: FolderEntry[] = [];
  let name = "";
  let manifest: File | null = null;
  for (const f of Array.from(list)) {
    const rel = (f as File & { webkitRelativePath?: string }).webkitRelativePath || f.name;
    const parts = rel.split("/");
    if (parts.length > 1) {
      name = name || parts[0] || "";
      parts.shift();
    }
    if (parts.slice(0, -1).some((p) => DROPPED_TREES.has(p))) continue;
    const path = parts.join("/");
    entries.push({ path, file: f });
    if (path === "manifest.yaml" || (path === "manifest.yml" && !manifest)) manifest = f;
  }
  const manifestName = manifest ? manifestNameOf(await manifest.text()) : null;
  return { name, entries, manifestName };
}
