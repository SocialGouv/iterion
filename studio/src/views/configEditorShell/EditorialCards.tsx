import { Card } from "@/components/ui";
import type { EditorialTurn } from "@/api/configEditor";

export interface EditorialCardsProps {
  baseline: string;
  draft: string;
  disabled: boolean;
  onChange: (value: string) => void;
  preview?: EditorialTurn;
}

export function EditorialComparison({ baseline, draft, disabled, onChange }: EditorialCardsProps) {
  return <Card>
    <h3 className="mb-3 font-semibold">Comparer la consigne</h3>
    <div className="grid gap-4 lg:grid-cols-2">
      <div><h4 className="mb-2 text-sm text-fg-muted">Actuelle</h4><p className="whitespace-pre-wrap text-sm">{baseline || "Aucune consigne"}</p></div>
      <label className="block text-sm">Proposition ajustable
        <textarea className="mt-2 min-h-48 w-full rounded border border-border-control bg-surface-0 p-3 text-fg-default" value={draft} disabled={disabled} onChange={event => onChange(event.target.value)} maxLength={16000} />
      </label>
    </div>
  </Card>;
}

export function EditorialPreview({ preview }: EditorialCardsProps) {
  if (!preview?.result) return null;
  return <Card>
    <h3 className="font-semibold">Effet sur votre exemple</h3>
    <p className="my-2 text-sm text-fg-muted">Même extrait, deux consignes. Illustration générée, sans collecte ni publication ; le prochain résultat réel pourra différer.</p>
    <div className="grid gap-4 lg:grid-cols-2">
      <div><h4 className="mb-2 text-sm font-medium">Avec la consigne actuelle</h4><p className="whitespace-pre-wrap text-sm">{preview.result.before}</p></div>
      <div><h4 className="mb-2 text-sm font-medium">Avec votre proposition</h4><p className="whitespace-pre-wrap text-sm">{preview.result.after}</p></div>
    </div>
  </Card>;
}

export function NativeEditorialCards(props: EditorialCardsProps) {
  return <div className="flex flex-col gap-3"><EditorialComparison {...props} /><EditorialPreview {...props} /></div>;
}
