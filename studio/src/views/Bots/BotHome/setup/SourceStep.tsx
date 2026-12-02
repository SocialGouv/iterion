import type { BotEntryWithSchema } from "@/api/bots";
import type { BotSetup } from "@/api/botSetup";
import { Button, InlineBanner } from "@/components/ui";

import { useBotSourceActions } from "../useBotSourceActions";

/** Source: where the bot comes from, and how to change it — edit a team bot,
 *  duplicate a catalog one, or replace it with an upload. */
export default function SourceStep({
  setup,
  entry,
  launchFile,
  onReplace,
}: {
  setup: BotSetup;
  entry: BotEntryWithSchema;
  launchFile: string | null;
  onReplace: (slug: string) => void;
}) {
  const { isTenantBot, canEdit, canFork, onEdit, onFork, promptDialog } = useBotSourceActions(
    entry,
    launchFile,
  );
  const src = setup.source;
  const warnings = src.invocation_warnings ?? [];
  return (
    <>
      {promptDialog}
      <p className="text-xs text-fg-muted">
        {setup.origin === "tenant"
          ? `Team bot${src.version ? ` · v${src.version}` : ""} — stored in this team's bot store.`
          : setup.origin === "platform"
            ? "Platform bot — pushed for the whole deployment."
            : "Catalog bot — read-only here; duplicate it to change it."}
      </p>
      {src.schema_error && (
        <InlineBanner tone="warning" layout="inline" title="The workflow failed to parse">
          {src.schema_error}
        </InlineBanner>
      )}
      {warnings.length > 0 && (
        <InlineBanner tone="warning" layout="inline" title="Invocation warnings">
          <ul className="list-disc pl-4">
            {warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        </InlineBanner>
      )}
      <div className="flex flex-wrap gap-2">
        {canEdit && isTenantBot && src.editable && (
          <Button variant="secondary" size="sm" onClick={onEdit}>
            Edit
          </Button>
        )}
        {canFork && (
          <Button variant="secondary" size="sm" onClick={() => void onFork()}>
            Duplicate & edit
          </Button>
        )}
        {setup.origin === "tenant" && src.editable && (
          <Button variant="secondary" size="sm" onClick={() => onReplace(src.slug || entry.name)}>
            Replace…
          </Button>
        )}
      </div>
    </>
  );
}
