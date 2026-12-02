import { useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useLocation } from "wouter";

import { invalidateBotSetup } from "@/api/botSetup";
import { importBotSource, listBotSources } from "@/api/botSources";
import { ApiError } from "@/api/client";
import { HiddenFileInput } from "@/components/shared/HiddenFileInput";
import { Button, Dialog, InlineBanner, Input } from "@/components/ui";
import { useConfirm } from "@/hooks/useConfirm";
import { errorMessage } from "@/lib/errorHints";
import { useBotsStore } from "@/store/bots";
import { useUIStore } from "@/store/ui";

import { SLUG_RE, type UploadSource, readFolder, slugFrom } from "./uploadBundle";

/**
 * UploadBotDialog — brings a bot into the team's bot store (cloud): a .botz
 * archive or a folder, both through the import endpoint, whose bundle reader
 * and compile are the editor's. The server's diagnostics are shown here. An
 * existing bot id is replaced only after the operator confirms it.
 */
export default function UploadBotDialog({
  open,
  onOpenChange,
  teamID,
  fixedSlug,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  teamID: string;
  /** Replace flow: the bot being replaced; its id is not editable. */
  fixedSlug?: string;
}) {
  const [, navigate] = useLocation();
  const queryClient = useQueryClient();
  const addToast = useUIStore((s) => s.addToast);
  const refetchBots = useBotsStore((s) => s.refetch);
  const { confirm, dialog } = useConfirm();
  const fileRef = useRef<HTMLInputElement | null>(null);
  const folderRef = useRef<HTMLInputElement | null>(null);

  const [source, setSource] = useState<UploadSource | null>(null);
  // The id typed or derived for a NEW upload. A replace names its bot
  // through fixedSlug, read on every render: the dialog stays mounted across
  // replaces of different bots, so a value captured in state would be the
  // previous bot's.
  const [draftSlug, setDraftSlug] = useState("");
  const slug = fixedSlug ?? draftSlug;
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Closing forgets the pick: the next opening starts clean.
  const setOpen = (next: boolean) => {
    if (!next) {
      setSource(null);
      setDraftSlug("");
      setError(null);
    }
    onOpenChange(next);
  };

  const sourcesQuery = useQuery({
    queryKey: ["bot-sources", teamID],
    queryFn: () => listBotSources(teamID),
    enabled: open,
  });
  const exists = (sourcesQuery.data ?? []).some((s) => s.slug === slug);

  const pick = (next: UploadSource) => {
    setSource(next);
    setError(null);
    if (fixedSlug) return;
    const name = next.kind === "botz" ? next.file.name : (next.manifestName ?? next.name);
    setDraftSlug(slugFrom(name));
  };

  const onFile = (file: File | undefined) => {
    if (file) pick({ kind: "botz", file });
  };

  const upload = async () => {
    if (!source || !SLUG_RE.test(slug)) return;
    // Whether the id exists is read again now: the list shown may predate
    // another member's upload. The row read here is the one the operator
    // confirms replacing: its version and id go with the upload, so a write
    // landing while the dialog is open makes the replace a conflict.
    let existing: { id: string; version: number } | undefined;
    try {
      const fresh = await listBotSources(teamID);
      existing = fresh.find((s) => s.slug === slug);
    } catch (e) {
      setError(errorMessage(e));
      return;
    }
    const replace = existing !== undefined;
    if (replace) {
      const ok = await confirm({
        title: `Replace ${slug}?`,
        message: `A team bot with the id “${slug}” exists. Uploading replaces its files with this bundle; runs already started keep the version they launched.`,
        confirmLabel: "Replace",
        confirmVariant: "danger",
      });
      if (!ok) return;
    }
    setBusy(true);
    setError(null);
    try {
      const res = await importBotSource(
        teamID,
        slug,
        source.kind === "botz"
          ? { kind: "archive", file: source.file }
          : { kind: "folder", entries: source.entries },
        existing ? { replace, version: existing.version, id: existing.id } : { replace },
      );
      const warnings = res.warnings ?? [];
      addToast(
        warnings.length > 0
          ? `${slug} uploaded — ${warnings.join(" · ")}`
          : `${slug} uploaded`,
        warnings.length > 0 ? "warning" : "success",
      );
      void queryClient.invalidateQueries({ queryKey: ["bot-sources", teamID] });
      invalidateBotSetup(queryClient, teamID);
      await refetchBots();
      setOpen(false);
      navigate(`/bots/${encodeURIComponent(slug)}`);
    } catch (e) {
      // The server's compile diagnostics are the message: shown whole.
      setError(e instanceof ApiError && e.detail ? e.detail : errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const slugValid = SLUG_RE.test(slug);
  const picked =
    source?.kind === "botz"
      ? source.file.name
      : source?.kind === "folder"
        ? `${source.name || "folder"}/ — ${source.entries.length} files`
        : null;

  return (
    <>
      {dialog}
      <Dialog
        open={open}
        onOpenChange={setOpen}
        title={fixedSlug ? `Replace ${fixedSlug}` : "Upload a bot"}
        description="A .botz archive or a bot folder. The bundle is compiled before it is stored."
        footer={
          <>
            <Button variant="ghost" onClick={() => setOpen(false)}>
              Cancel
            </Button>
            <Button
              variant="primary"
              onClick={() => void upload()}
              disabled={busy || !source || !slugValid}
              loading={busy}
            >
              {busy ? "Uploading…" : "Upload"}
            </Button>
          </>
        }
      >
        <div className="space-y-3">
          <HiddenFileInput
            inputRef={fileRef}
            accept=".botz,.zip,.tgz,.tar.gz"
            onChange={(e) => {
              onFile(e.target.files?.[0]);
              e.target.value = "";
            }}
          />
          <HiddenFileInput
            inputRef={folderRef}
            accept=""
            directory
            onChange={(e) => {
              const list = e.target.files;
              if (!list || list.length === 0) return;
              void readFolder(list).then(
                (r) => pick({ kind: "folder", ...r }),
                (err: unknown) => setError(errorMessage(err)),
              );
              e.target.value = "";
            }}
          />
          <div
            className="flex flex-col items-center gap-2 rounded-[var(--radius-lg)] border border-dashed border-border-default bg-surface-2 px-4 py-6 text-center"
            onDragOver={(e) => e.preventDefault()}
            onDrop={(e) => {
              e.preventDefault();
              onFile(e.dataTransfer.files[0]);
            }}
          >
            <span className="text-xs text-fg-muted">Drop a .botz file here, or</span>
            <span className="flex flex-wrap justify-center gap-2">
              <Button variant="secondary" size="sm" onClick={() => fileRef.current?.click()}>
                Choose file
              </Button>
              <Button variant="secondary" size="sm" onClick={() => folderRef.current?.click()}>
                Choose folder
              </Button>
            </span>
            {picked && <span className="font-mono text-xs text-fg-default">{picked}</span>}
          </div>

          <label className="block text-xs text-fg-muted">
            Bot id
            <Input
              value={slug}
              onChange={(e) => setDraftSlug(e.target.value)}
              disabled={!!fixedSlug}
              className="font-mono"
              aria-invalid={!!slug && !slugValid}
            />
          </label>
          {slug && !slugValid && (
            <p className="text-caption text-danger">Use lowercase letters, digits, - or _.</p>
          )}
          {slugValid && exists && (
            <InlineBanner tone="warning" layout="inline">
              “{slug}” exists — uploading replaces it (you will be asked to confirm).
            </InlineBanner>
          )}
          {error && (
            <InlineBanner tone="danger" layout="inline" title="Upload failed">
              <pre className="whitespace-pre-wrap font-mono text-xs">{error}</pre>
            </InlineBanner>
          )}
        </div>
      </Dialog>
    </>
  );
}
