import { useCallback, useMemo } from "react";
import { useDocumentStore } from "@/store/document";
import type { Edge, WhenClause, LoopClause, WithEntry } from "@/api/types";
import { TextField, NumberField, CheckboxField, SelectField, CommittedTextField } from "./FormField";
import type { RefContext } from "@/lib/refCompletion";
import { dslLoopNameError, dslNameError, dslWhenConditionError } from "@/lib/dslName";
import { useConfirm } from "@/hooks/useConfirm";
import { Button, HelpHint, IconButton, Tooltip } from "@/components/ui";
import { Cross2Icon } from "@radix-ui/react-icons";

interface Props {
  edge: Edge;
  edgeIndex: number;
  workflowName: string;
}

export default function EdgeForm({ edge, edgeIndex, workflowName }: Props) {
  const document = useDocumentStore((s) => s.document);
  const updateEdge = useDocumentStore((s) => s.updateEdge);
  const removeEdge = useDocumentStore((s) => s.removeEdge);
  const { confirm, dialog: confirmDialog } = useConfirm();

  const setWhen = useCallback(
    (when: WhenClause | undefined) => updateEdge(workflowName, edgeIndex, { when }),
    [workflowName, edgeIndex, updateEdge],
  );

  const setLoop = useCallback(
    (loop: LoopClause | undefined) => updateEdge(workflowName, edgeIndex, { loop }),
    [workflowName, edgeIndex, updateEdge],
  );

  const setWith = useCallback(
    (withEntries: WithEntry[] | undefined) => updateEdge(workflowName, edgeIndex, { with: withEntries }),
    [workflowName, edgeIndex, updateEdge],
  );

  // Get boolean fields from source node's output schema for condition suggestions
  const boolFieldOptions = useMemo(() => {
    if (!document) return [];
    const sourceNode = edge.from;
    // Find the source node's output schema
    let outputSchemaName = "";
    for (const a of document.agents) { if (a.name === sourceNode) { outputSchemaName = a.output; break; } }
    if (!outputSchemaName) for (const j of document.judges) { if (j.name === sourceNode) { outputSchemaName = j.output; break; } }
    if (!outputSchemaName) for (const h of document.humans) { if (h.name === sourceNode) { outputSchemaName = h.output; break; } }
    if (!outputSchemaName) for (const t of document.tools) { if (t.name === sourceNode) { outputSchemaName = t.output; break; } }
    if (!outputSchemaName) return [];
    // Find the schema and filter bool fields
    const schema = document.schemas.find((s) => s.name === outputSchemaName);
    if (!schema) return [];
    return schema.fields
      .filter((f) => f.type === "bool")
      .map((f) => ({ value: f.name, label: f.name }));
  }, [document, edge.from]);

  // Build enum hints for target node's input schema fields
  const targetEnumMap = useMemo(() => {
    if (!document) return new Map<string, string[]>();
    const map = new Map<string, string[]>();
    const targetNode = edge.to;
    let inputSchemaName = "";
    for (const a of document.agents) { if (a.name === targetNode) { inputSchemaName = a.input; break; } }
    if (!inputSchemaName) for (const j of document.judges) { if (j.name === targetNode) { inputSchemaName = j.input; break; } }
    if (!inputSchemaName) for (const h of document.humans) { if (h.name === targetNode) { inputSchemaName = h.input; break; } }
    if (inputSchemaName) {
      const schema = document.schemas.find((s) => s.name === inputSchemaName);
      if (schema) {
        for (const f of schema.fields) {
          if (f.enum_values && f.enum_values.length > 0) {
            map.set(f.name, f.enum_values);
          }
        }
      }
    }
    return map;
  }, [document, edge.to]);

  const refContext = useMemo<RefContext>(
    () => ({ kind: "edge-with", edgeFrom: edge.from, edgeTo: edge.to }),
    [edge.from, edge.to],
  );

  const when = edge.when;
  const loop = edge.loop;
  const withEntries = edge.with ?? [];

  return (
    <div className="space-y-3">
      <div>
        <p className="text-xs text-fg-subtle mb-1">Connection</p>
        <p className="text-sm text-fg-default">
          {edge.from} <span className="text-fg-subtle">-&gt;</span> {edge.to}
        </p>
      </div>

      {/* When clause */}
      <div className="border-t border-border-default pt-2">
        <div className="flex items-center justify-between mb-1">
          <span className="text-xs text-fg-subtle font-semibold">When Condition <HelpHint text="Boolean field from the source node's output schema. Controls whether this edge is followed." /></span>
          {!when ? (
            <Button
              variant="ghost"
              size="sm"
              className="text-accent-text hover:text-accent-text"
              aria-label="Add when condition"
              onClick={() => setWhen({ condition: "", negated: false })}
            >
              + Add
            </Button>
          ) : (
            <Button
              variant="ghost"
              size="sm"
              className="text-danger hover:text-danger-fg"
              aria-label="Remove when clause"
              onClick={() => setWhen(undefined)}
            >
              Remove
            </Button>
          )}
        </div>
        {when && (
          <>
            <div className="flex gap-2">
              <Button
                variant={!when.expr ? "primary" : "secondary"}
                size="sm"
                onClick={() =>
                  setWhen({
                    condition: when.condition ?? "",
                    negated: when.negated ?? false,
                  })
                }
              >
                Field
              </Button>
              <Tooltip content="Switch to a raw boolean expression (e.g. approved && loop.l.previous_output.x)">
                <Button
                  variant={when.expr ? "primary" : "secondary"}
                  size="sm"
                  onClick={() => setWhen({ expr: when.expr ?? "" })}
                >
                  Expression
                </Button>
              </Tooltip>
            </div>
            {when.expr !== undefined ? (
              <TextField
                label="Expression"
                value={when.expr}
                onChange={(v) => setWhen({ expr: v })}
                placeholder="e.g. approved && loop.l.previous_output.x"
              />
            ) : boolFieldOptions.length > 0 ? (
              <>
                <SelectField
                  label="Condition (bool field)"
                  value={when.condition ?? ""}
                  onChange={(v) => setWhen({ ...when, condition: v })}
                  options={boolFieldOptions}
                  allowEmpty
                  emptyLabel="-- select field --"
                  error={dslWhenConditionError(when.condition ?? "", when.negated ?? false) ?? undefined}
                />
                <CheckboxField
                  label="Negated (when not)"
                  checked={when.negated ?? false}
                  onChange={(v) => setWhen({ ...when, negated: v })}
                  help="Invert the condition: follow this edge when the field is false."
                />
              </>
            ) : (
              <>
                <TextField
                  label="Condition"
                  value={when.condition ?? ""}
                  onChange={(v) => setWhen({ ...when, condition: v })}
                  placeholder="e.g. approved"
                  error={dslWhenConditionError(when.condition ?? "", when.negated ?? false) ?? undefined}
                />
                <CheckboxField
                  label="Negated (when not)"
                  checked={when.negated ?? false}
                  onChange={(v) => setWhen({ ...when, negated: v })}
                  help="Invert the condition: follow this edge when the field is false."
                />
              </>
            )}
          </>
        )}
      </div>

      {/* Loop clause */}
      <div className="border-t border-border-default pt-2">
        <div className="flex items-center justify-between mb-1">
          <span className="text-xs text-fg-subtle font-semibold">Loop <HelpHint text="Creates a named loop through this edge, repeating up to max_iterations times. Use {{outputs.node.history}} to access previous iterations." /></span>
          {!loop ? (
            <Button
              variant="ghost"
              size="sm"
              className="text-accent-text hover:text-accent-text"
              aria-label="Add loop"
              onClick={() => setLoop({ name: "", max_iterations: 3 })}
            >
              + Add
            </Button>
          ) : (
            <Button
              variant="ghost"
              size="sm"
              className="text-danger hover:text-danger-fg"
              aria-label="Remove loop"
              onClick={() => setLoop(undefined)}
            >
              Remove
            </Button>
          )}
        </div>
        {loop && (
          <>
            <TextField
              label="Loop Name"
              value={loop.name}
              onChange={(v) => setLoop({ ...loop, name: v })}
              placeholder="e.g. refine_loop"
              error={dslLoopNameError(loop.name) ?? undefined}
            />
            {loop.max_iterations_expr ? (
              <TextField
                label="Max Iterations (expression)"
                value={loop.max_iterations_expr}
                onChange={(v) => setLoop({ ...loop, max_iterations_expr: v })}
                placeholder="{{outputs.node.field}}"
                help="Template bound resolved at run time. Clear the text to switch back to a literal number."
              />
            ) : loop.max_iterations === undefined ? (
              <NumberField
                label="Max Iterations"
                value={undefined}
                onChange={(v) => setLoop({ ...loop, max_iterations: v })}
                min={1}
                placeholder="unbounded"
                help="No upper bound is set (unbounded form): the loop runs until a when-exit fires, capped by fuel. Enter a number to bound it."
              />
            ) : (
              <NumberField
                label="Max Iterations"
                value={loop.max_iterations}
                onChange={(v) => setLoop({ ...loop, max_iterations: v ?? 3 })}
                min={1}
              />
            )}
          </>
        )}
      </div>

      {/* With entries */}
      <div className="border-t border-border-default pt-2">
        <div className="flex items-center justify-between mb-1">
          <span className="text-xs text-fg-subtle font-semibold">With (data mapping) <HelpHint text="Map data to the target node's input fields. Use {{outputs.node.field}}, {{vars.name}}, or {{artifacts.name}} as values." /></span>
          <Button
            variant="ghost"
            size="sm"
            className="text-accent-text hover:text-accent-text"
            aria-label="Add with entry"
            onClick={() => setWith([...withEntries, { key: "", value: "" }])}
          >
            + Add
          </Button>
        </div>
        {withEntries.map((entry, i) => (
          <WithEntryRow
            key={i}
            entry={entry}
            index={i}
            withEntries={withEntries}
            setWith={setWith}
            refContext={refContext}
            enumValues={targetEnumMap.get(entry.key)}
          />
        ))}
      </div>

      {/* Delete edge */}
      <div className="border-t border-border-default pt-2">
        <Button
          variant="danger"
          size="sm"
          className="w-full"
          onClick={async () => {
            const ok = await confirm({
              title: "Delete this edge?",
              message: `Remove the connection from "${edge.from}" to "${edge.to}". The nodes themselves are kept.`,
              confirmLabel: "Delete",
              confirmVariant: "danger",
            });
            if (!ok) return;
            removeEdge(workflowName, edgeIndex, edge.from, edge.to);
          }}
        >
          Delete Edge
        </Button>
      </div>
      {confirmDialog}
    </div>
  );
}

function WithEntryRow({
  entry,
  index,
  withEntries,
  setWith,
  refContext,
  enumValues,
}: {
  entry: WithEntry;
  index: number;
  withEntries: WithEntry[];
  setWith: (w: WithEntry[] | undefined) => void;
  refContext: RefContext;
  enumValues?: string[];
}) {
  const updateValue = useCallback(
    (v: string) => {
      const next = [...withEntries];
      next[index] = { key: entry.key, value: v };
      setWith(next.length > 0 ? next : undefined);
    },
    [withEntries, index, entry.key, setWith],
  );

  return (
    <div className="mb-2 p-1.5 bg-surface-1/50 rounded border border-border-default">
      <div className="flex gap-1 items-end">
        <div className="flex-1">
          <CommittedTextField
            label="Key"
            value={entry.key}
            onChange={(v) => {
              const next = [...withEntries];
              next[index] = { key: v, value: entry.value };
              setWith(next.length > 0 ? next : undefined);
            }}
            placeholder="target_field"
            validate={(v) => (!v.trim() ? "Key cannot be empty" : dslNameError(v))}
          />
        </div>
        <IconButton
          variant="danger"
          size="sm"
          // Sibling rows repeat the same cross; the mapping key is what a
          // screen reader needs to tell them apart.
          label={`Remove mapping ${entry.key || index + 1}`}
          className="mb-2 shrink-0"
          onClick={() => {
            const next = withEntries.filter((_, j) => j !== index);
            setWith(next.length > 0 ? next : undefined);
          }}
        >
          <Cross2Icon />
        </IconButton>
      </div>
      <TextField
        label="Value"
        value={entry.value}
        onChange={updateValue}
        placeholder="{{outputs.node.field}}"
        refContext={refContext}
        help="Type {{ to autocomplete from inputs, vars, outputs, and artifacts in scope."
      />
      {enumValues && enumValues.length > 0 && (
        <div className="mt-0.5">
          <span className="text-[9px] text-fg-subtle">Allowed values: </span>
          <div className="flex flex-wrap gap-1 mt-0.5">
            {enumValues.map((v) => (
              <Tooltip key={v} content={`Set value to "${v}"`}>
                <button
                  className="text-caption bg-surface-2 hover:bg-surface-3 text-warning-fg px-1.5 py-0.5 rounded cursor-pointer"
                  onClick={() => updateValue(`"${v}"`)}
                >
                  {v}
                </button>
              </Tooltip>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}
