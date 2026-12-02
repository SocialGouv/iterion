import { useCallback, useMemo } from "react";
import { useDocumentStore } from "@/store/document";
import { useSelectionStore } from "@/store/selection";
import { useSchemaPromptCreators } from "@/hooks/useSchemaPromptCreators";
import { effortBackendKey, useEffortCapabilities } from "@/hooks/useEffortCapabilities";
import { usePromptEditorMount } from "@/hooks/usePromptEditorMount";
import type { AgentDecl, JudgeDecl, AwaitMode, InteractionMode, ReasoningEffort } from "@/api/types";
import { useResolvedModel } from "@/hooks/useResolvedModel";
import { envDefault } from "@/lib/modelLabel";
import { getAllNodeNames } from "@/lib/defaults";
import {
  AWAIT_HELP,
  AWAIT_OPTIONS,
  BACKEND_HELP,
  BACKEND_OPTIONS,
  INTERACTION_HELP,
  INTERACTION_OPTIONS,
  PERMISSION_HELP,
  PERMISSION_OPTIONS,
  PERMISSION_RULES_HELP,
  REASONING_EFFORT_HELP,
  REASONING_EFFORT_OPTIONS,
  SESSION_HELP,
  SESSION_OPTIONS,
} from "@/lib/dslOptions";
import { NODE_COLORS } from "@/lib/constants";
import { TextField, CommittedTextField, NumberField, CheckboxField, SelectField, SelectFieldWithCreate, TagListField, PromptPickerField, NodeFormHeader } from "./FormField";
import { ProviderIcon, ProviderLabel } from "@/components/icons/ProviderIcon";
import { detectProvider } from "@/components/icons/providerDetect";
import CompactionFields from "./CompactionFields";
import CursorsFields from "./CursorsFields";
import FallbacksFields from "./FallbacksFields";
import MCPConfigFields from "./MCPConfigFields";
import { toolsFieldHelp } from "./toolsFieldHelp";
import { dslDeclNameError, dslNameError } from "@/lib/dslName";

interface Props {
  decl: AgentDecl | JudgeDecl;
  kind: "agent" | "judge";
}

export default function AgentForm({ decl, kind }: Props) {
  const document = useDocumentStore((s) => s.document);
  const updateAgent = useDocumentStore((s) => s.updateAgent);
  const updateJudge = useDocumentStore((s) => s.updateJudge);
  const renameNode = useDocumentStore((s) => s.renameNode);
  const setSelectedNode = useSelectionStore((s) => s.setSelectedNode);
  const { createSchema, createPrompt } = useSchemaPromptCreators();

  const update = useCallback(
    (updates: Partial<AgentDecl>) => {
      if (kind === "agent") updateAgent(decl.name, updates);
      else updateJudge(decl.name, updates);
    },
    [kind, decl.name, updateAgent, updateJudge],
  );

  const schemaOptions = (document?.schemas ?? []).map((s) => ({ value: s.name, label: s.name }));
  const promptOptions = (document?.prompts ?? []).map((p) => ({ value: p.name, label: p.name }));
  const { openPromptEditor, lookupBody, promptModal } = usePromptEditorMount();

  // Effort levels are model+backend-dependent (per Anthropic docs:
  // Opus 4.7 has xhigh; Opus 4.6 / Sonnet 4.6 don't; Haiku has nothing).
  const effortBackend = effortBackendKey(decl.backend);
  const { capabilities: effortCaps, loading: effortLoading } = useEffortCapabilities(
    effortBackend,
    decl.model,
  );
  // Authors can write "${VAR:-default}" instead of an enum literal so a
  // workflow can flex effort via env. Surface such values as a synthetic
  // option matching the literal so the native <select> doesn't fall
  // through to the placeholder ("default") and mislead the user.
  const envSubstEffort =
    decl.reasoning_effort && decl.reasoning_effort.includes("$")
      ? decl.reasoning_effort
      : null;
  const effortOptions = useMemo(() => {
    let base: { value: string; label: string }[];
    if (effortLoading || !effortCaps) {
      base = REASONING_EFFORT_OPTIONS;
    } else {
      const supported = effortCaps.supported ?? [];
      base =
        supported.length === 0
          ? []
          : [
              {
                value: "",
                label: effortCaps.default
                  ? `(default: ${effortCaps.default})`
                  : "(default)",
              },
              ...supported.map((s) => ({ value: s, label: s })),
            ];
    }
    if (envSubstEffort) {
      return [{ value: envSubstEffort, label: envSubstEffort }, ...base];
    }
    return base;
  }, [effortCaps, effortLoading, envSubstEffort]);
  const effortNotSupported =
    !effortLoading &&
    effortCaps !== null &&
    (effortCaps.supported ?? []).length === 0;
  const effortHelp = useMemo(() => {
    if (envSubstEffort) {
      return `Env-substituted at runtime. Pick a literal level to drop the substitution.`;
    }
    if (effortLoading) return REASONING_EFFORT_HELP;
    if (!effortCaps) return REASONING_EFFORT_HELP;
    if (effortNotSupported) {
      return `${decl.model || "This model"} does not support reasoning_effort.`;
    }
    return `${REASONING_EFFORT_HELP} Levels available for ${decl.model}: ${(effortCaps.supported ?? []).join(", ")}.`;
  }, [effortLoading, effortCaps, effortNotSupported, decl.model, envSubstEffort]);

  const resolvedModel = useResolvedModel(decl.model);
  const modelHint = (() => {
    const live = resolvedModel?.trim();
    const def = envDefault(decl.model);
    if (live && decl.model && live !== decl.model.trim()) return live;
    if (def && def !== decl.model) return def;
    return undefined;
  })();
  const headerColor = NODE_COLORS[kind];
  const headerIcon = kind === "agent" ? "\u{1F916}" : "\u{2696}\u{FE0F}";
  const headerLabel = kind === "agent" ? "Agent" : "Judge";

  return (
    <div className="space-y-1">
      <NodeFormHeader color={headerColor} icon={headerIcon} label={headerLabel} />
      <CommittedTextField
        label="Name"
        value={decl.name}
        onChange={(v) => renameNode(decl.name, v)}
        onCommit={(v) => setSelectedNode(v)}
        validate={(v) => {
          if (!v.trim()) return "Name cannot be empty";
          if (dslDeclNameError(v)) return dslDeclNameError(v);
          const names = getAllNodeNames(document!);
          names.delete(decl.name);
          if (names.has(v)) return "Name already exists";
          return null;
        }}
      />
      {detectProvider(resolvedModel || envDefault(decl.model) || decl.model, decl.backend) && (
        <div className="flex items-center gap-1.5 px-2 py-1 mb-1 bg-surface-1/50 rounded text-caption text-fg-subtle">
          <ProviderIcon model={resolvedModel || envDefault(decl.model) || decl.model} delegate={decl.backend} size={14} />
          <span><ProviderLabel model={resolvedModel || envDefault(decl.model) || decl.model} delegate={decl.backend} /></span>
        </div>
      )}
      <TextField
        label="Model"
        value={decl.model}
        onChange={(v) => update({ model: v })}
        placeholder="e.g. ${ANTHROPIC_MODEL}"
        help="LLM model identifier. Use ${ENV_VAR} for environment variable substitution. Required unless backend is set."
      />
      {modelHint && (
        <p className="text-caption text-fg-muted -mt-1 mb-2 px-2" data-testid="resolved-model-hint">
          resolves to <span className="font-mono">{modelHint}</span>
        </p>
      )}
      <SelectField
        label="Backend"
        value={decl.backend ?? ""}
        onChange={(v) => update({ backend: v || undefined })}
        options={BACKEND_OPTIONS}
        help={BACKEND_HELP}
      />
      <NumberField
        label="Max Tokens"
        value={decl.max_tokens}
        onChange={(v) => update({ max_tokens: v || undefined })}
        min={1}
        help="Per-LLM-call output cap. 0/empty inherits the backend default."
      />
      {(!effortNotSupported || decl.reasoning_effort) && (
        <SelectField
          label="Reasoning Effort"
          value={decl.reasoning_effort ?? ""}
          onChange={(v) => update({ reasoning_effort: (v || undefined) as ReasoningEffort | undefined })}
          options={effortOptions}
          help={effortHelp}
        />
      )}
      <SelectFieldWithCreate
        label="Input Schema"
        value={decl.input}
        onChange={(v) => update({ input: v })}
        options={schemaOptions}
        allowEmpty
        emptyLabel="-- select schema --"
        onCreate={createSchema}
      />
      <SelectFieldWithCreate
        label="Output Schema"
        value={decl.output}
        onChange={(v) => update({ output: v })}
        options={schemaOptions}
        allowEmpty
        emptyLabel="-- select schema --"
        onCreate={createSchema}
      />
      <TextField
        label="Publish"
        value={decl.publish ?? ""}
        onChange={(v) => update({ publish: v || undefined })}
        error={dslNameError(decl.publish ?? "") ?? undefined}
        placeholder="Artifact name"
        help="Publish this node's output as a persistent artifact, accessible downstream via {{artifacts.name}}."
      />
      <PromptPickerField
        label="System Prompt"
        value={decl.system}
        onChange={(v) => update({ system: v })}
        options={promptOptions}
        onCreate={createPrompt}
        onEdit={openPromptEditor}
        body={lookupBody(decl.system)}
        allowEmpty
      />
      <PromptPickerField
        label="User Prompt"
        value={decl.user}
        onChange={(v) => update({ user: v })}
        options={promptOptions}
        onCreate={createPrompt}
        onEdit={openPromptEditor}
        body={lookupBody(decl.user)}
        allowEmpty
      />
      <SelectField
        label="Session"
        value={decl.session}
        onChange={(v) => update({ session: v as AgentDecl["session"] })}
        options={SESSION_OPTIONS}
        help={SESSION_HELP}
      />
      <SelectField
        label="Await"
        value={decl.await ?? ""}
        onChange={(v) => update({ await: (v || undefined) as AwaitMode | undefined })}
        options={AWAIT_OPTIONS}
        allowEmpty
        emptyLabel="-- no await (default) --"
        help={AWAIT_HELP}
      />
      <TagListField
        label="Tools"
        values={decl.tools ?? []}
        onChange={(v) => update({ tools: v })}
        placeholder="Add tool..."
        help={toolsFieldHelp(decl.tools)}
      />
      <NumberField
        label="Tool Max Steps"
        value={decl.tool_max_steps}
        onChange={(v) => update({ tool_max_steps: v })}
        min={1}
        help="Maximum number of tool-use iterations the agent can perform before returning."
      />
      <TagListField
        label="Tool Policy"
        values={decl.tool_policy ?? []}
        onChange={(v) => update({ tool_policy: v.length > 0 ? v : undefined })}
        placeholder="Add allow/deny pattern..."
      />
      {/* Tool-permission gate (docs/permissions.md). An emptied list is
          written back as `undefined`, never `[]`: `[]` reaches the save as a
          non-nil empty slice, which `ir.SameProgram` reads as a different
          program, so the file cannot be saved at all — 422, with a message
          that names only the node. */}
      <SelectField
        label="Permission"
        // C110 accepts the mode case-insensitively and whitespace-trimmed,
        // and the writer puts it back verbatim, so `permission: Deny` is a
        // legal, diagnostic-free spelling. Matched raw it falls through to
        // the empty option and the inspector would report a hard-denying
        // node as inheriting its workflow.
        value={(decl.permission ?? "").trim().toLowerCase()}
        onChange={(v) => update({ permission: v || undefined })}
        options={PERMISSION_OPTIONS}
        allowEmpty
        emptyLabel="-- inherit workflow --"
        help={PERMISSION_HELP}
      />
      <TagListField
        label="Allow"
        values={decl.allow ?? []}
        onChange={(v) => update({ allow: v.length > 0 ? v : undefined })}
        literalValues
        placeholder="Add allow rule, e.g. Read(**)..."
        help={PERMISSION_RULES_HELP}
      />
      <TagListField
        label="Ask"
        values={decl.ask ?? []}
        onChange={(v) => update({ ask: v.length > 0 ? v : undefined })}
        literalValues
        placeholder="Add ask rule, e.g. Bash(git push:*)..."
        help={PERMISSION_RULES_HELP}
      />
      <TagListField
        label="Deny"
        values={decl.deny ?? []}
        onChange={(v) => update({ deny: v.length > 0 ? v : undefined })}
        literalValues
        placeholder="Add deny rule, e.g. Read(.env*)..."
        help={PERMISSION_RULES_HELP}
      />
      <TagListField
        label="Needs (resources)"
        values={decl.needs ?? []}
        onChange={(v) => update({ needs: v.length > 0 ? v : undefined })}
        validate={dslNameError}
        placeholder="Add resource name (e.g. godot)..."
      />
      <CheckboxField
        label="Readonly"
        checked={!!decl.readonly}
        onChange={(v) => update({ readonly: v || undefined })}
        help="When true, the runtime treats this node as non-mutating — multiple readonly branches can run concurrently."
      />
      <SelectField
        label="Interaction"
        value={decl.interaction ?? "none"}
        onChange={(v) =>
          update({ interaction: (v === "none" ? undefined : v) as InteractionMode | undefined })
        }
        options={INTERACTION_OPTIONS}
        help={INTERACTION_HELP}
      />
      {decl.interaction === "llm" || decl.interaction === "llm_or_human" ? (
        <>
          <PromptPickerField
            label="Interaction Prompt"
            value={decl.interaction_prompt ?? ""}
            onChange={(v) => update({ interaction_prompt: v || undefined })}
            options={promptOptions}
            onCreate={createPrompt}
            onEdit={openPromptEditor}
            body={lookupBody(decl.interaction_prompt)}
            allowEmpty
          />
          <TextField
            label="Interaction Model"
            value={decl.interaction_model ?? ""}
            onChange={(v) => update({ interaction_model: v || undefined })}
            placeholder="(falls back to Model)"
          />
        </>
      ) : null}
      <FallbacksFields
        value={decl.fallbacks}
        onChange={(fallbacks) => update({ fallbacks })}
      />
      <CompactionFields
        value={decl.compaction}
        onChange={(c) => update({ compaction: c })}
      />
      <CursorsFields
        value={decl.cursors}
        onChange={(c) => update({ cursors: c })}
      />
      <MCPConfigFields
        scope="node"
        value={decl.mcp}
        onChange={(c) => update({ mcp: c })}
      />
      {promptModal}
    </div>
  );
}
