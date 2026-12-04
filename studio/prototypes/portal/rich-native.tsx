import { Button } from "@/components/ui/Button";
import { Badge } from "@/components/ui/Badge";
import { Table, THead, Th, TBody, Tr, Td } from "@/components/ui/Table";
import { Panel, Metric, RichField } from "./rich-controls";
import { configFields, configGroups, filterFields, type RichProps } from "./rich-model";

export default function RichNative({ model, view, page }: RichProps) {
  if (page === "config") return <div className="rich-stack">
    {configGroups.filter(group => !group.detailed || view.detailed).map(group => <Panel key={group.id} title={group.title}><div className="rich-fields">{configFields.filter(field => (field.group ?? "mission") === group.id && (!field.weekly || view.weekly)).map(field =>
      <RichField key={field.key} field={field} value={view.draft[field.key] ?? ""} disabled={view.readOnly} error={view.errors[field.key]} onChange={value => model.set(`/draft/${field.key}`, value)} />)}</div></Panel>)}
    <Panel title="Enregistrement"><p>{view.configStatus}</p><div className="rich-actions">
      <Button variant="primary" disabled={!view.canSave} onClick={() => model.command("save")}>Enregistrer la configuration</Button>
      <Button onClick={() => model.command("reload")}>Recharger la version actuelle</Button>
    </div></Panel>
  </div>;
  return <div className="rich-stack">
    <div className="rich-metrics"><Metric label="Agents actifs" value={view.activeCount} /><Metric label="À valider" value={view.waitingCount} /><Metric label="Coût de la journée" value={view.totalCost} /></div>
    <Panel title="Équipe de veille"><div className="rich-filters">{filterFields.map(field => <RichField key={field.key} field={field} value={view[field.key as "query" | "filter" | "sort"]} onChange={value => model.set(`/${field.key}`, value)} />)}</div>
      <Table caption="Suivi des agents permanents"><THead><Th>Agent</Th><Th>État</Th><Th>Avancement</Th>{view.detailed && <><Th>Coût</Th><Th>Intervention humaine</Th></>}<Th>Actions</Th></THead><TBody>
        {view.rows.map(row => <Tr key={row.id}><Td><strong>{row.name}</strong><small className="agent-role">{row.role}</small></Td><Td><Badge size="md">{row.statusLabel}</Badge></Td><Td>{row.progressLabel}</Td>{view.detailed && <><Td>{row.costLabel}</Td><Td>{row.humanLabel}</Td></>}<Td><div className="rich-actions">
          <Button size="sm" onClick={() => model.command("select", { id: row.id })}>{row.detailLabel}</Button>
          <Button size="sm" disabled={view.readOnly} onClick={() => model.command("request", { id: row.id, revision: row.revision, kind: row.actionKind })}>{row.actionLabel}</Button>
        </div></Td></Tr>)}
      </TBody></Table>{view.empty && <p>Aucun agent ne correspond aux filtres.</p>}
    </Panel>
    {view.hasSelection && <Panel title={view.selectedTitle}><p>{view.selectedBody}</p></Panel>}
    {view.hasPending && <Panel title="Confirmer l’action"><p>{view.pendingText}</p><div className="rich-actions"><Button variant="primary" disabled={view.readOnly} onClick={() => model.command("confirm")}>Confirmer l’action</Button><Button onClick={() => model.command("cancel")}>Annuler</Button></div></Panel>}
  </div>;
}
