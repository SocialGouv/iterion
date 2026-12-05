/** One relevance policy for Studio catalogs. Each tier outranks every lower
 * tier: a long description cannot bury a matching title by repeating a word. */
export interface CatalogSearchEntry {
  name: string;
  display_name?: string;
  description?: string;
  tags?: string[];
}

const normalize = (value: string) => value.trim().toLowerCase().replace(/\s+/g, " ");

export function titleRelevance(entry: CatalogSearchEntry, query: string): number {
  const q = normalize(query);
  if (!q) return 0;
  const titles = [entry.display_name ?? "", entry.name].map(normalize);
  if (titles.some((title) => title === q)) return 4;
  if (titles.some((title) => title.startsWith(q))) return 3;
  if (titles.some((title) => title.includes(q))) return 2;
  return [entry.description ?? "", ...(entry.tags ?? [])].some((text) => normalize(text).includes(q)) ? 1 : 0;
}

/** Stable ties preserve the catalog's order (or the server's popularity order).
 * Does not filter: the caller owns membership, including server-side search. */
export function rankCatalog<T extends CatalogSearchEntry>(entries: readonly T[], query: string): T[] {
  return entries.map((entry, index) => ({ entry, index, score: titleRelevance(entry, query) }))
    .sort((a, b) => b.score - a.score || a.index - b.index)
    .map(({ entry }) => entry);
}
