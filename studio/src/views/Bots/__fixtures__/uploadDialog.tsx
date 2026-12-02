// Mounting helpers for the upload dialog tests: the dialog open in a
// router and a query client, and the two hidden pickers it drives.
import { render } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import UploadBotDialog from "../UploadBotDialog";

export function mountUpload(fixedSlug?: string) {
  const loc = memoryLocation({ path: "/bots", record: true });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook} searchHook={loc.searchHook}>
        <UploadBotDialog open onOpenChange={() => {}} teamID="t1" fixedSlug={fixedSlug} />
      </Router>
    </QueryClientProvider>,
  );
  return loc;
}

export const fileInput = () =>
  document.querySelector('input[type="file"]:not([webkitdirectory])') as HTMLInputElement;
export const folderInput = () =>
  document.querySelector('input[type="file"][webkitdirectory]') as HTMLInputElement;

/** A file as a folder pick yields it: with its path under the folder. */
export function folderFile(rel: string, content: string | Uint8Array<ArrayBuffer>): File {
  const f = new File([content], rel.split("/").pop() ?? rel);
  Object.defineProperty(f, "webkitRelativePath", { value: rel });
  return f;
}

export const last = (h: string[] | undefined) => h?.[h.length - 1];
