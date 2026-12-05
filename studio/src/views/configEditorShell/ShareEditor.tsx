import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";

import { errorMessage } from "@/lib/errorHints";
import { ApiError } from "@/api/client";
import {
  getEditorConfig,
  patchEditorConfig,
  type EditorConfigResponse,
  type EditorShare,
} from "@/api/configEditor";
import { Button, Card, EmptyState, InlineBanner, Spinner } from "@/components/ui";
import { ErrorBoundary } from "@/components/shared/ErrorBoundary";
import { SettingsDetails } from "@/components/shared/SettingsDetails";

import {
  buildPatch,
  fieldChanged,
  initDraft,
  grantedFields,
  type Draft,
  type EditableField,
  type FieldValue,
} from "./fieldModel";
import { CadenceCard } from "./CadenceCard";
import { RecentRunsCard } from "./RecentRunsCard";
import { NativeShareFields } from "./ShareFields";
import { EditorialThread } from "./EditorialThread";
import { ConflictDialog } from "./ConflictDialog";

const JsonShareFields = lazy(() => import("./JsonShareFields"));

// ---------------------------------------------------------------------------
// ShareEditor — load one share's projected config, edit its fields, save.
// Remounted (key={share.id}) on selection so all state resets cleanly.
// ---------------------------------------------------------------------------

export type SaveStatus =
  | { kind: "idle" }
  | { kind: "saved"; changed: number }
  | { kind: "error"; message: string };

export function ShareEditor({ teamID, share, surface = "native" }: { teamID: string; share: EditorShare; surface?: "native" | "json" | "conversation" }) {
  const [meta, setMeta] = useState<EditorConfigResponse | null>(null);
  const [fields, setFields] = useState<EditableField[]>([]);
  const [baseline, setBaseline] = useState<Draft>({});
  const [draft, setDraft] = useState<Draft>({});
  const [sha, setSha] = useState("");
  const [loadError, setLoadError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [cadenceFeedback, setCadenceFeedback] = useState<string | null>(null);
  const [cadenceAvailable, setCadenceAvailable] = useState(false);
  const [activityAvailable, setActivityAvailable] = useState(false);
  const [accessDenied, setAccessDenied] = useState(false);
  const [status, setStatus] = useState<SaveStatus>({ kind: "idle" });
  const [conflict, setConflict] = useState<{ serverDraft: Draft; serverSha: string } | null>(
    null,
  );
  const bootRef = useRef(false);
  const saveInFlight = useRef(false);

  const bootstrap = useCallback(async (preserveDraft = false) => {
    setLoadError(null);
    try {
      const cfg = await getEditorConfig(teamID, share.id);
      const fs = grantedFields(cfg.config, cfg.allowed_paths);
      const d = initDraft(fs, cfg.config);
      setMeta(cfg);
      setFields(fs);
      setBaseline(d);
      const retained = { ...d };
      if (preserveDraft) {
        for (const field of fs) {
          if (fields.some(previous => previous.path === field.path && previous.kind === field.kind) && fieldChanged(field, draft, baseline)) retained[field.path] = draft[field.path]!;
        }
      }
      setDraft(retained);
      setSha(cfg.sha);
      return true;
    } catch (err) {
      if (preserveDraft) throw err;
      setLoadError(errorMessage(err));
      return false;
    }
  }, [teamID, share.id, fields, draft, baseline]);

  useEffect(() => {
    if (bootRef.current) return;
    bootRef.current = true;
    void bootstrap();
  }, [bootstrap]);

  const readOnly = accessDenied || (meta?.read_only ?? share.read_only);
  const dirty = useMemo(
    () => fields.some((f) => fieldChanged(f, draft, baseline)),
    [fields, draft, baseline],
  );

  const setField = useCallback((path: string, value: FieldValue) => {
    if (readOnly || saveInFlight.current || !fields.some((field) => field.path === path)) return;
    setDraft((prev) => ({ ...prev, [path]: value }));
    setStatus({ kind: "idle" });
  }, [readOnly, fields]);

  const onSave = useCallback(
    async (resolution?: { serverSha: string; serverDraft: Draft }) => {
      if (readOnly || saveInFlight.current) return;
      const patch = buildPatch(fields, draft, baseline);
      if (Object.keys(patch).length === 0) return;
      saveInFlight.current = true;
      setSaving(true);
      setStatus({ kind: "idle" });
      try {
        const result = await patchEditorConfig(teamID, share.id, {
          sha: resolution?.serverSha ?? sha,
          patch,
        });
        if (result.kind === "conflict") {
          const currentFields = grantedFields(result.config, result.allowed_paths);
          const serverDraft = initDraft(currentFields, result.config);
          const retainedDraft = { ...serverDraft };
          const retainedBaseline = { ...serverDraft };
          for (const field of currentFields) {
            if (fields.some(previous => previous.path === field.path && previous.kind === field.kind)) {
              retainedDraft[field.path] = draft[field.path]!;
              retainedBaseline[field.path] = baseline[field.path]!;
            }
          }
          setMeta(result);
          setFields(currentFields);
          setDraft(retainedDraft);
          setBaseline(retainedBaseline);
          setConflict({
            serverDraft,
            serverSha: result.sha,
          });
          setStatus({
            kind: "error",
            message: "Someone else edited this file — review the differences before saving.",
          });
          return;
        }
        if (result.kind === "not_editable") {
          setStatus({ kind: "error", message: result.message });
          return;
        }
        // A sparse overwrite only replaces locally changed leaves. Keep the
        // server's concurrent edits to every other leaf in the accepted view.
        const accepted = resolution ? { ...resolution.serverDraft } : { ...draft };
        if (resolution) {
          for (const field of fields) {
            if (fieldChanged(field, draft, baseline)) accepted[field.path] = draft[field.path]!;
          }
        }
        setDraft(accepted);
        setBaseline(accepted);
        setSha(result.sha);
        setStatus({ kind: "saved", changed: result.changed.length });
        setConflict(null);
      } catch (err) {
        if (err instanceof ApiError && (err.status === 403 || err.status === 404)) setAccessDenied(true);
        setStatus({ kind: "error", message: errorMessage(err) });
      } finally {
        saveInFlight.current = false;
        setSaving(false);
      }
    },
    [readOnly, fields, draft, baseline, teamID, share.id, sha],
  );

  if (loadError) {
    return (
      <InlineBanner tone="danger" layout="inline" title="Couldn't load this config-share">
        {loadError}
        <div className="mt-2">
          <Button
            variant="secondary"
            size="sm"
            onClick={() => {
              bootRef.current = false;
              void bootstrap();
            }}
          >
            Try again
          </Button>
        </div>
      </InlineBanner>
    );
  }

  if (!meta) {
    return (
      <div className="flex items-center gap-2 p-6 text-sm text-fg-muted">
        <Spinner /> Loading configuration…
      </div>
    );
  }

  const editorialField = fields.find(f => f.path === `categories.${share.category}.editorial` && f.kind === "string");
  const conversation = surface === "conversation" && editorialField;
  const otherDirty = fields.some(f => f !== editorialField && fieldChanged(f, draft, baseline));
  const nativeFields = <NativeShareFields fields={fields} draft={draft} disabled={readOnly || saving} onChange={setField} />;
  return (
    <div className={`flex flex-col ${conversation ? "gap-8" : "gap-6"}`}>
      {conversation ? <>
        <EditorialThread teamID={teamID} shareID={share.id} sha={sha}
          baseline={baseline[editorialField.path] as string} draft={draft[editorialField.path] as string}
          readOnly={readOnly || saving || otherDirty} onChange={value => setField(editorialField.path, value)}
          onReload={async () => { if (!await bootstrap(true)) throw new Error("Configuration unavailable"); }} />
        {otherDirty && <InlineBanner tone="warning" title="Autres modifications en attente">Enregistrez ou annulez les modifications de sources dans la configuration manuelle avant de poursuivre.</InlineBanner>}
        <aside aria-label="Vues complémentaires" className="divide-y divide-border-subtle border-t border-border-subtle">
          <details className="py-4"><summary className="cursor-pointer py-1 font-medium">Sources de cette veille</summary>
            <div className="mt-3"><NativeShareFields fields={fields.filter(f => f !== editorialField)} draft={baseline} disabled onChange={() => {}} /></div>
          </details>
          <details hidden={!cadenceAvailable} className="py-4"><summary className="cursor-pointer py-1 font-medium">Cadence <span className="ml-2 text-xs font-normal" role="status">{cadenceFeedback}</span></summary><div className="mt-3"><CadenceCard teamID={teamID} share={share} readOnly={readOnly} onFeedback={setCadenceFeedback} onAvailability={setCadenceAvailable} /></div></details>
          <details hidden={!activityAvailable} className="py-4"><summary className="cursor-pointer py-1 font-medium">Activité de la veille</summary><div className="mt-3"><RecentRunsCard teamID={teamID} share={share} onAvailability={setActivityAvailable} /></div></details>
          <details className="py-4"><summary className="cursor-pointer py-1 font-medium">Configuration de référence</summary><p className="mt-3 text-sm text-fg-muted">{share.category} · {meta.config_path} · révision {sha.slice(0, 12)}</p><p className="mt-3 whitespace-pre-wrap text-sm leading-relaxed">{baseline[editorialField.path] as string}</p></details>
        </aside>
      </> : <>
      <header className="space-y-2">
        <h2 className="text-base font-semibold">{share.label || share.bot_id || share.id}</h2>
        <p className="text-sm text-fg-muted">Only the fields below are editable. Changes apply to this shared configuration.</p>
      </header>

      {readOnly && (
        <InlineBanner tone="info" layout="inline" title="Read-only">
          You have read-only access to this share. You can review the values below but Save
          is disabled.
        </InlineBanner>
      )}

      {fields.length === 0 ? (
        <Card>
          <EmptyState
            title={meta.allowed_paths ? "Nothing to edit yet" : "Permission details unavailable"}
            message={!meta.allowed_paths ? "The server did not return writable-field permissions. Ask an administrator to update the server before editing this share." : `This ${
              share.category ? `"${share.category}" ` : ""
            }section isn't set up in the config file yet, so there are no fields to edit. Ask an administrator to add it.`}
          />
        </Card>
      ) : surface === "json" ? (
        <ErrorBoundary area="Config fields" fallback={<>
          <InlineBanner tone="warning" layout="inline" title="Standard presentation restored">Your draft is preserved. You can continue editing below.</InlineBanner>
          {nativeFields}
        </>}>
          <Suspense fallback={<Spinner />}>
            <JsonShareFields fields={fields} draft={draft} disabled={readOnly || saving} onChange={setField} />
          </Suspense>
        </ErrorBoundary>
      ) : (
        nativeFields
      )}

      <aside aria-label="Configuration details">
        <SettingsDetails title="Cadence" available={cadenceAvailable} feedback={cadenceFeedback}><CadenceCard teamID={teamID} share={share} readOnly={readOnly} onFeedback={setCadenceFeedback} onAvailability={setCadenceAvailable} /></SettingsDetails>
        <SettingsDetails title="Recent activity" available={activityAvailable}><RecentRunsCard teamID={teamID} share={share} onAvailability={setActivityAvailable} /></SettingsDetails>
        <SettingsDetails title="Configuration reference" description={share.category || undefined}>
          <p className="break-all text-sm text-fg-muted">{meta.config_path || share.config_path} · revision {sha.slice(0, 12)}</p>
        </SettingsDetails>
      </aside>

      {fields.length > 0 && (
        <div className="sticky bottom-0 -mx-4 border-t border-border-subtle bg-surface-0/95 px-4 py-3 backdrop-blur sm:-mx-6 sm:px-6">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <StatusLine status={status} readOnly={readOnly} dirty={dirty} />
            <div className="flex items-center gap-2">
              <Button
                variant="secondary"
                size="sm"
                className="min-h-11"
                disabled={saving || !dirty || readOnly}
                onClick={() => {
                  setDraft(baseline);
                  setStatus({ kind: "idle" });
                }}
              >
                Reset
              </Button>
              <Button
                variant="primary"
                size="md"
                className="min-h-11"
                loading={saving}
                disabled={saving || !dirty || readOnly}
                onClick={() => void onSave()}
              >
                Save changes
              </Button>
            </div>
          </div>
        </div>
      )}

      </>}
      {conflict && (
        <ConflictDialog
          fields={fields}
          yours={draft}
          server={conflict.serverDraft}
          busy={saving}
          readOnly={readOnly || !dirty}
          onCancel={() => { if (!saveInFlight.current) setConflict(null); }}
          onOverwrite={() => void onSave(conflict)}
          onAdoptServer={() => {
            if (saveInFlight.current) return;
            setDraft(conflict.serverDraft);
            setBaseline(conflict.serverDraft);
            setSha(conflict.serverSha);
            setConflict(null);
            setStatus({ kind: "idle" });
          }}
        />
      )}
    </div>
  );
}

function StatusLine({
  status,
  readOnly,
  dirty,
}: {
  status: SaveStatus;
  readOnly: boolean;
  dirty: boolean;
}) {
  if (readOnly) return <span className="text-xs text-fg-subtle">Read-only share</span>;
  if (status.kind === "saved") {
    return (
      <span className="text-xs text-success-fg">
        Saved · {status.changed} field{status.changed === 1 ? "" : "s"} updated
      </span>
    );
  }
  if (status.kind === "error") {
    return <span className="text-xs text-danger-fg">{status.message}</span>;
  }
  return (
    <span className="text-xs text-fg-subtle">{dirty ? "Unsaved changes" : "No changes"}</span>
  );
}
