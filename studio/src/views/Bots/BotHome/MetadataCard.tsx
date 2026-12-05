// Extracted from BotHome/index.tsx to keep that file focused.
// Metadata card — the existing BotMetadataForm, standalone; loose .bot
// files (no manifest.yaml) get an explainer instead.

import { useState } from "react";
import type { BotEntryWithSchema } from "@/api/bots";
import BotMetadataForm from "@/components/Panels/BotMetadataForm";
import { SettingsDetails } from "@/components/shared/SettingsDetails";


export default function MetadataCard({ entry }: { entry: BotEntryWithSchema }) {
  const [feedback, setFeedback] = useState<string | null>(null);
  return (
    <SettingsDetails title="Metadata" description="Identity and catalog information" feedback={feedback}>
      {entry.is_bundle ? (
        // key re-seeds the form draft when navigating between bots.
        <BotMetadataForm key={entry.name} bot={entry} onFeedback={setFeedback} />
      ) : (
        <p className="px-4 pb-4 text-xs text-fg-muted">
          This is a loose <code>.bot</code> file — it has no manifest.yaml to edit. Package it as a
          bundle to give it a persona, description and catalog metadata.
        </p>
      )}
    </SettingsDetails>
  );
}
