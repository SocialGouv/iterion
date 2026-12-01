// Package ir defines the canonical Intermediate Representation (IR)
// produced by compiling an AST. The IR is the sole source of truth
// for the runtime — it is execution-oriented, fully resolved, and
// independent of the DSL authoring surface.
package ir

import (
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/dsl/expr"
	"github.com/SocialGouv/iterion/pkg/dsl/secretsink"
	"github.com/SocialGouv/iterion/pkg/dsl/types"
	"github.com/SocialGouv/iterion/pkg/dsl/workflowfile"
)

// ---------------------------------------------------------------------------
// Workflow — compiled, execution-ready workflow
// ---------------------------------------------------------------------------

// Workflow is the top-level IR unit. It contains everything needed to
// execute a workflow: resolved nodes, edges, schemas, prompts, vars,
// loops and budget.
type Workflow struct {
	// SourceSnapshot is captured by the source compiler, before execution.
	SourceSnapshot  *workflowfile.Snapshot
	Name            string
	Entry           string                 // entry node ID
	Nodes           map[string]Node        // node ID → node
	Edges           []*Edge                // ordered list of edges
	Schemas         map[string]*Schema     // schema name → resolved schema
	Prompts         map[string]*Prompt     // prompt name → resolved prompt
	Vars            map[string]*Var        // var name → resolved variable
	Secrets         map[string]*Secret     // secret name → resolved secret declaration
	Presets         map[string]Preset      // preset name → resolved preset values (var name → typed value)
	Attachments     map[string]*Attachment // attachment name → resolved attachment
	BusinessStores  []BusinessStore        // expected stores, normalized by the launch authority
	Loops           map[string]*Loop       // loop name → loop definition
	Foreaches       map[string]*Foreach    // foreach name → sequential-iteration definition
	Budget          *Budget                // workflow budget (nil if not set)
	Resources       map[string]int         // named counting semaphores (resource name → capacity); nil = none
	ResourceMembers map[string][]string    // resource name → named-instance lease pool (capacity = len); nil = counting-only
	Compaction      *Compaction            // workflow-level compaction overrides (nil = no override)
	MCP             *MCPConfig             // workflow-level MCP activation/filtering
	DefaultBackend  string                 // workflow-level default backend (empty = not set)
	ToolPolicy      []string               // workflow-level tool policy patterns (nil = open)
	Capabilities    []string               // workflow-level default host capabilities (nil = none; a declared `capabilities: []` round-trips as declared)
	Skills          []string               // workflow-level default skill-library references (nil = none)
	Interaction     *InteractionMode       // workflow-level default interaction mode (nil = not set)
	// Contracts are the unit's `contract` declarations by name, each bound
	// to this program (ADR-099); Contract is the one the workflow names by
	// `contract:` (nil = none).
	Contracts      map[string]*PublicContract
	Contract       *PublicContract
	Worktree       string // "auto" runs in a per-run git worktree; "" or "none" runs in-place
	Compress       string // compress output-compression mode: on|ultra|off ("" = unset)
	AutoMemory     string // backend auto-memory (MEMORY.md) switch: on|off ("" = unset → off)
	AmbientContext string // ambient context default for agent/judge nodes: none|workspace|operator|all ("" = unset)
	Codemode       string // codemode tool loop default for agent/judge nodes: on|off, lowercased and trimmed at the carry ("" = unset → off; no environment rung, ADR-132)
	// CodemodeDefer is the workflow-level default for deferring a node's own
	// `tools:` list to the codemode catalogue: on|off, normalized like
	// Codemode ("" = unset → off). A node that turns codemode on itself
	// inherits it, the way it inherits the workflow's bounds. ADDITIVE on the
	// compiled form: a consumer built before the field existed reads nothing
	// here and serves today's declared-tools behaviour, which is the safe
	// fallback — deferral is an optimization over the same tool set, never a
	// capability a stale reader would lose.
	CodemodeDefer string
	// CodemodeBounds is the workflow-level DEFAULT bound set its agent and
	// judge nodes inherit field by field (ResolveCodemodeBounds). nil = none
	// declared, which leaves every field to scripthost.DefaultLimits.
	CodemodeBounds *CodemodeBounds
	// CodemodeSubagents is the workflow-level DEFAULT sub-agent reserve its
	// agent and judge nodes inherit field by field
	// (ResolveCodemodeSubagents). nil = none declared: the agent tool stays
	// withheld from every node's scripts that declares none of its own.
	CodemodeSubagents *CodemodeSubagents
	// LoopBudgetGuard switches the back-edge affordability guard — the
	// refusal to start a loop iteration the budget cannot fund: on|off
	// ("" = unset → ITERION_LOOP_BUDGET_GUARD → on).
	LoopBudgetGuard string
	// RepoDevbox switches provisioning of the TARGET REPO's devbox.json —
	// the toolchain that repo pins to build ITSELF: on|off ("" = unset →
	// ITERION_REPO_DEVBOX → on). The BOT's own devbox.json is unaffected.
	RepoDevbox string
	// WorkspaceCheckpoint switches the mid-run preservation of a copy-based
	// sandbox's workspace — the periodic commit-and-push of the pod's tree
	// to `iterion/run-<id>-checkpoint` on the run's OWN remote: on|off
	// ("" = unset → ITERION_WORKSPACE_CHECKPOINT → on).
	//
	// Off is for the run that produces no commit for the repo it reads: the
	// net would hold nothing, and it writes a branch to a repository the
	// operator may only have meant to read.
	WorkspaceCheckpoint string
	Permission          string       // permission gate mode: off|ask|deny ("" = unset → off)
	PermissionAllow     []string     // allow rules (Claude-Code `Tool(pattern)` syntax, e.g. "Bash(go test:*)")
	PermissionAsk       []string     // ask rules
	PermissionDeny      []string     // deny rules
	Sandbox             *SandboxSpec // workflow-level sandbox spec (nil = inherit global / no sandbox)
	// Cursors map of cursor name → resolved definition. Populated from
	// top-level `cursor NAME:` declarations. Agent/judge `cursors:`
	// invocations are resolved against this map at runtime.
	Cursors map[string]*CursorDef
	// Supervisors are top-level `supervisor NAME:` declarations: concurrent
	// node-watchers the engine spawns at run start (not graph nodes). See
	// docs/supervisors.md.
	Supervisors []*Supervisor
	// MCPServers contains the explicit top-level declarations from the .bot file.
	MCPServers map[string]*MCPServer
	// ActiveMCPServers and ResolvedMCPServers are populated after project config
	// resolution, not by the compiler itself.
	ActiveMCPServers   []string
	ResolvedMCPServers map[string]*MCPServer
	// MCPPrepared records the resolution that filled the two fields above
	// (mcp.PrepareWorkflow). Nil when no resolution ran: the catalog then
	// holds only what its builder put there by hand.
	MCPPrepared *MCPPreparation
}

// MCPPreparation is what one MCP resolution decided.
type MCPPreparation struct {
	// Trust is the workspace trust the catalog was resolved for — the string
	// form of store.RunTrust (this package does not import store), "" for
	// the trusted default.
	Trust string
	// Withdrawn is what the workspace-trust floor withheld from the catalog:
	// ambient sources (the checkout's .mcp.json, plugin-contributed servers)
	// an untrusted run is not booted with. The launcher announces it once.
	Withdrawn []WithdrawnMCPServer
}

// WithdrawnMCPServer names one MCP server source the workspace-trust floor
// withheld. Name is empty for the checkout's .mcp.json: its server names are
// the checkout's text, and the source alone says what was withheld.
type WithdrawnMCPServer struct {
	Name   string
	Source string
}

// BusinessStore is a workflow declaration, independent of a storage backend.
type BusinessStore struct {
	ID        string
	Kind      string
	Namespace string
	Required  bool
}

// ---------------------------------------------------------------------------
// Node — interface with concrete types per kind
// ---------------------------------------------------------------------------

// NodeKind discriminates the type of node.
type NodeKind int

const (
	NodeAgent        NodeKind = iota // LLM agent
	NodeJudge                        // verdict-producing LLM node
	NodeRouter                       // deterministic routing (no LLM)
	NodeHuman                        // human pause/resume
	NodeTool                         // direct command execution (no LLM)
	NodeCompute                      // deterministic expression evaluation (no LLM, no shell)
	NodeEmit                         // publishes a run-scoped event (no LLM, no shell)
	NodeWait                         // blocks until a run-scoped event (no LLM, no shell)
	NodeAwaitAnswers                 // blocks until pending async human questions are answered (no LLM, no shell)
	NodeSubbot                       // runs another .bot as a nested run
	NodeDone                         // terminal: success
	NodeFail                         // terminal: failure
)

func (k NodeKind) String() string {
	switch k {
	case NodeAgent:
		return "agent"
	case NodeJudge:
		return "judge"
	case NodeRouter:
		return "router"
	case NodeHuman:
		return "human"
	case NodeTool:
		return "tool"
	case NodeCompute:
		return "compute"
	case NodeEmit:
		return "emit"
	case NodeWait:
		return "wait"
	case NodeAwaitAnswers:
		return "await_answers"
	case NodeSubbot:
		return "subbot"
	case NodeDone:
		return "done"
	case NodeFail:
		return "fail"
	default:
		return "unknown"
	}
}

// Node is the IR node interface. Concrete types: AgentNode, JudgeNode,
// RouterNode, HumanNode, ToolNode, DoneNode, FailNode.
type Node interface {
	NodeID() string
	NodeKind() NodeKind
}

// NodeNeeds returns the resource names a node acquires before running (the
// `needs:` property). Nodes without a `needs:` declaration — and node kinds
// that don't support it (human/compute/done/fail) — return nil.
func NodeNeeds(n Node) []string {
	switch x := n.(type) {
	case *AgentNode:
		return x.Needs
	case *JudgeNode:
		return x.Needs
	case *RouterNode:
		return x.Needs
	case *ToolNode:
		return x.Needs
	case *SubbotNode:
		return x.Needs
	default:
		return nil
	}
}

// BaseNode provides the common fields embedded in every concrete node.
type BaseNode struct {
	ID          string // unique identifier (= DSL name)
	Description string // optional human-readable label (surfaced in the run console)
}

// NodeID implements Node.
func (b BaseNode) NodeID() string { return b.ID }

// NodeDescription returns the node's optional human-readable label.
// Promoted onto every concrete node type via embedding.
func (b BaseNode) NodeDescription() string { return b.Description }

// ---------------------------------------------------------------------------
// Shared field groups (embedded in concrete node types)
// ---------------------------------------------------------------------------

// LLMFields groups fields shared by LLM-capable nodes (Agent, Judge, Router-LLM).
type LLMFields struct {
	Model           string   // model identifier (env refs already noted)
	Backend         string   // execution backend name (empty = direct LLM call); may contain ${VAR} env refs
	Provider        string   // credential routing hint(s): single ("anthropic"/"zai"/"moonshot"/"openai"/""=auto) or an ordered fallback chain ("anthropic,zai,openai"); may contain ${VAR} env refs
	Command         string   // per-node CLI binary override, honored by claude_code; may contain ${VAR}
	SystemPrompt    string   // prompt reference name
	UserPrompt      string   // prompt reference name
	MaxTokens       int      // per-node cap on output tokens (0 = backend default)
	ReasoningEffort string   // reasoning effort level: "none", "low", "medium", "high", "xhigh", "max"
	Timeout         string   // per-node wall-clock timeout as a Go duration ("20m", "1200s"); empty = no per-node bound; may contain ${VAR} env refs
	Readonly        bool     // when true, node is not considered mutating for workspace safety
	FullAccess      bool     // when true, lift the codex backend sandbox to danger-full-access (network + out-of-workspace writes); off by default; other backends ignore it
	Images          []string // node-level `images:` — input image paths (templated) forwarded to the codex backend as `-i` for image-to-image; other backends ignore it
}

// SchemaFields groups input/output schema references.
type SchemaFields struct {
	InputSchema  string // schema reference name (empty if not set)
	OutputSchema string // schema reference name (empty if not set)
}

// InteractionFields groups interaction-related fields.
type InteractionFields struct {
	Interaction       InteractionMode // interaction handling mode
	InteractionPrompt string          // prompt reference guiding LLM for llm_or_human decisions
	InteractionModel  string          // model for llm/llm_or_human modes (fallback to Model)
}

// ---------------------------------------------------------------------------
// Concrete node types
// ---------------------------------------------------------------------------

// AgentNode is an LLM agent node with tools, structured I/O, and optional delegation.
type AgentNode struct {
	BaseNode
	LLMFields
	SchemaFields
	InteractionFields
	MCP              *MCPConfig // node-level MCP activation/filtering
	ActiveMCPServers []string   // populated after project config resolution
	Publish          string     // persistent artifact name (empty if not set)
	PublishLabels    []string   // DSL artifact_labels: applied to the published artifact
	Deliverables     []string   // DSL deliverables: files the run collects at node end
	Session          SessionMode
	SessionSlot      string
	Tools            []string // tool capability names
	ToolPolicy       []string // per-node tool policy patterns (nil = inherit workflow)
	Capabilities     []string // host-side capabilities (e.g. board.create); nil = inherit workflow, a declared `capabilities: []` = no grant (#1801)
	Skills           []string // skill-library references; resolved names mirrored into .claude/skills/ (nil = inherit workflow)
	ToolMaxSteps     int      // max tool-use iterations (0 = not set)
	AwaitMode        AwaitMode
	Compaction       *Compaction  // per-node compaction overrides (nil = inherit workflow)
	Memory           *Memory      // per-node workspace memory opt-in (nil = disabled)
	Sandbox          *SandboxSpec // node-level sandbox override (nil = inherit workflow)
	Cursors          *CursorInvocation
	Fallbacks        []Fallback
	Compress         string // compress output-compression mode: on|ultra|off ("" = inherit)
	AutoMemory       string // backend auto-memory (MEMORY.md) switch: on|off ("" = inherit workflow)
	AmbientContext   string // ambient context inherited besides the prompt: none|workspace|operator|all ("" = inherit workflow)
	Codemode         string // codemode tool loop: on|off, lowercased and trimmed at the carry ("" = inherit workflow)
	// CodemodeDefer defers this node's own `tools:` list to the codemode
	// catalogue: on|off, normalized like Codemode ("" = inherit workflow).
	// ADDITIVE on the compiled form: a consumer built before the field
	// existed reads nothing here and serves today's declared-tools
	// behaviour, which is the safe fallback — deferral is an optimization
	// over the same tool set, never a capability a stale reader loses.
	CodemodeDefer string
	// CodemodeBounds is this node's declared bound set; nil inherits the
	// workflow's, field by field. Clamped to scripthost.Ceiling in the
	// parent at spawn, with C347 at compile where a value is above it.
	//
	// No LLMNode getter, deliberately: every reader reaches it through the
	// struct (extractBackendFields), and an interface method nobody calls
	// is a seam that rots untested. One line adds it back the day a reader
	// holds an LLMNode rather than the node.
	CodemodeBounds *CodemodeBounds
	// CodemodeSubagents is this node's declared sub-agent reserve; nil
	// inherits the workflow's, field by field. Arming it is what makes the
	// agent tool callable from this node's programs (CM-13).
	CodemodeSubagents *CodemodeSubagents
	Permission        string // permission gate mode override: off|ask|deny ("" = inherit workflow)
	// PermissionAllow/Ask/Deny are the node's own permission rule lists.
	// A non-empty list REPLACES the workflow list of the SAME kind; an
	// empty one inherits it. Read through EffectivePermissionRules —
	// never paired with a workflow list by hand.
	PermissionAllow []string
	PermissionAsk   []string
	PermissionDeny  []string
	Needs           []string // resource names this node acquires before running (counting semaphores)
}

// NodeKind implements Node.
func (n *AgentNode) NodeKind() NodeKind { return NodeAgent }

// JudgeNode is a verdict-producing LLM node (typically no tools).
type JudgeNode struct {
	BaseNode
	LLMFields
	SchemaFields
	InteractionFields
	MCP              *MCPConfig
	ActiveMCPServers []string
	Publish          string
	Deliverables     []string // DSL deliverables: files the run collects at node end
	Session          SessionMode
	SessionSlot      string
	Tools            []string
	ToolPolicy       []string // per-node tool policy patterns (nil = inherit workflow)
	Capabilities     []string // host-side capabilities (e.g. board.read); nil = inherit workflow, a declared `capabilities: []` = no grant (#1801)
	Skills           []string // skill-library references; resolved names mirrored into .claude/skills/ (nil = inherit workflow)
	ToolMaxSteps     int
	AwaitMode        AwaitMode
	Compaction       *Compaction  // per-node compaction overrides (nil = inherit workflow)
	Memory           *Memory      // per-node workspace memory opt-in (nil = disabled)
	Sandbox          *SandboxSpec // node-level sandbox override (nil = inherit workflow)
	Cursors          *CursorInvocation
	Fallbacks        []Fallback
	Compress         string // compress output-compression mode: on|ultra|off ("" = inherit)
	AutoMemory       string // backend auto-memory (MEMORY.md) switch: on|off ("" = inherit workflow)
	AmbientContext   string // ambient context inherited besides the prompt: none|workspace|operator|all ("" = inherit workflow)
	Codemode         string // codemode tool loop: on|off, lowercased and trimmed at the carry ("" = inherit workflow)
	// CodemodeDefer defers this node's own `tools:` list to the codemode
	// catalogue: on|off, normalized like Codemode ("" = inherit workflow).
	// ADDITIVE on the compiled form: a consumer built before the field
	// existed reads nothing here and serves today's declared-tools
	// behaviour, which is the safe fallback — deferral is an optimization
	// over the same tool set, never a capability a stale reader loses.
	CodemodeDefer string
	// CodemodeBounds is this node's declared bound set; nil inherits the
	// workflow's, field by field. Clamped to scripthost.Ceiling in the
	// parent at spawn, with C347 at compile where a value is above it.
	CodemodeBounds *CodemodeBounds
	// CodemodeSubagents is this node's declared sub-agent reserve; nil
	// inherits the workflow's, field by field. Arming it is what makes the
	// agent tool callable from this node's programs (CM-13).
	CodemodeSubagents *CodemodeSubagents
	Permission        string // permission gate mode override: off|ask|deny ("" = inherit workflow)
	// PermissionAllow/Ask/Deny are the node's own permission rule lists.
	// A non-empty list REPLACES the workflow list of the SAME kind; an
	// empty one inherits it. Read through EffectivePermissionRules —
	// never paired with a workflow list by hand.
	PermissionAllow []string
	PermissionAsk   []string
	PermissionDeny  []string
	Needs           []string // resource names this node acquires before running (counting semaphores)
}

// NodeKind implements Node.
func (n *JudgeNode) NodeKind() NodeKind { return NodeJudge }

// RouterNode is a routing node with 4 modes: fan_out_all, condition, round_robin, llm.
// LLMFields are only populated when RouterMode == RouterLLM.
type RouterNode struct {
	BaseNode
	LLMFields              // only populated for RouterLLM mode
	RouterMode  RouterMode // fan_out_all, condition, round_robin, llm, or fan_out_each
	RouterMulti bool       // LLM router: select multiple targets (default: one)

	// Data-driven fan-out (RouterFanOutEach only). At runtime the engine
	// resolves Over to an array and re-executes the single outgoing
	// template subgraph once per element, binding the element (and its
	// index) onto this router's per-branch output under ItemBinding /
	// "item" / "index" / "count".
	Over        string // raw array-source template, e.g. "{{outputs.decompose.tickets}}"
	OverRefs    []*Ref // parsed refs from Over (resolved at runtime)
	ItemBinding string // per-item binding name (default "item")

	// Optional DAG scheduling (RouterFanOutEach only). When KeyField is set,
	// each item is identified by item[KeyField] and depends on the ids listed
	// in item[DepsField]; the engine schedules branches in topological order,
	// running independent items in parallel (bounded by max_parallel_branches)
	// and holding a dependent until all its deps have finished. Empty deps =>
	// fully parallel (identical to plain fan_out_each); a linear chain => fully
	// sequential. Empty KeyField => no DAG, plain fan-out.
	KeyField  string // item field holding its unique id
	DepsField string // item field holding the array of ids it depends on

	Needs []string // resource names this node acquires before running (counting semaphores)
}

// NodeKind implements Node.
func (n *RouterNode) NodeKind() NodeKind { return NodeRouter }

// HumanNode is a human pause/resume node.
type HumanNode struct {
	BaseNode
	SchemaFields
	InteractionFields
	Publish       string
	PublishLabels []string // DSL artifact_labels: applied to the published artifact
	MinAnswers    int      // minimum answers required
	Instructions  string   // prompt reference for human instructions
	Model         string   // model for LLM-based interaction modes
	SystemPrompt  string   // prompt reference for LLM-based interaction modes
	AwaitMode     AwaitMode

	// Review-gate fields (interaction: review). The gate runs a
	// companion-driven multi-turn dialogue that walks the human through
	// testing the change, then squash-merges the worktree during the pause.
	ReviewURL     string // raw template (e.g. "{{outputs.provision.url}}") for the review env; resolved at runtime
	ReviewURLRefs []*Ref // parsed refs in ReviewURL (compile-time validation)
	Posture       string // PostureHumanRequired (default) | PostureAgentVerdictOK
	MergeStrategy string // "squash" (default) | "merge"
	MergeInto     string // "current" (default) | "none" | <branch>
	MaxTurns      int    // dialogue asymptote backstop (0 → DefaultReviewMaxTurns)
}

// NodeKind implements Node.
func (n *HumanNode) NodeKind() NodeKind { return NodeHuman }

// ToolNode executes a shell command or higher-level script directly (no LLM).
//
// A node carries EITHER Command (raw shell snippet, executed via `sh -c`)
// OR Script (interpreter snippet, written to a temp file and executed
// via the interpreter named by Language). Setting both is a compile-time
// validation error; setting neither is also an error.
type ToolNode struct {
	BaseNode
	SchemaFields
	Command     string // command to execute, may contain {{...}} template refs
	CommandRefs []*Ref // parsed template references in Command (resolved at runtime)
	Script      string // script body (interpreter snippet); mutually exclusive with Command
	ScriptRefs  []*Ref // parsed template references in Script
	Language    string // interpreter for Script: "js"|"py"|"sh"|"bash" (empty defaults to "sh")

	// Connector action (ADR-098) — the third recipe, exclusive with Command
	// and Script. Action names `<connector>.<resource>.<verb>`; Connection is
	// the binding alias that authenticates it; Params are the arguments, each
	// value carrying its own parsed template refs.
	//
	// Unlike the other two recipes, this path is certified to involve NO LLM:
	// the operation, its arguments and the reading of the answer are all
	// decided by the connector package. That is why an action node refuses
	// ADR-044's recovery ladder and a postcondition — both are ways for a
	// model, or a shell, to overrule what the vendor actually answered.
	Action      string
	Connection  string
	Params      []ActionParam
	RetryPolicy string
	CallTimeout string

	Publish       string   // persistent artifact name (empty = not published)
	PublishLabels []string // DSL artifact_labels: applied to the published artifact
	Deliverables  []string // DSL deliverables: files the run collects at node end
	Session       SessionMode
	AwaitMode     AwaitMode
	Sandbox       *SandboxSpec // node-level sandbox override (nil = inherit workflow)
	Compress      string       // compress output-compression mode: on|ultra|off ("" = inherit)
	Permission    string       // permission gate mode override: off|ask|deny ("" = inherit workflow)

	// Capabilities are the host capabilities granted to the node (ADR-151,
	// #78=A) — declared exactly like on an agent/judge: nil = inherit the
	// workflow's, a declared `capabilities: []` = no grant (#1801). The
	// `action:` recipe's native transport and a registry recipe naming an
	// iterion host tool read them (model.nodeCapabilities); a command:/script:
	// node has no consumer for them (C332 warns).
	Capabilities []string

	// Verified Action quad (ADR-044). All optional; a node with an empty
	// Postcondition runs the recipe with exit-code = success (unchanged).
	Goal          string        // natural-language outcome (fuel for recovery rungs)
	Postcondition string        // cheap deterministic check (shell, exit 0 = met); single source of truth
	PostcondRefs  []*Ref        // parsed template refs in Postcondition (resolved at runtime)
	Policy        string        // "required" | "recover" | "best_effort" (defaulted at compile time)
	Recovery      *RecoverySpec // bounded recovery rung config (nil = no rungs)

	Needs []string // resource names this node acquires before running (counting semaphores)

	// ParallelSafe asserts that concurrent fan-out replays of this tool write
	// only to disjoint, item-keyed targets and never race one another on the
	// shared workspace, letting the workspace-safety guard fan the tool out in
	// parallel (max_parallel_branches > 1). It is scoped to a fan_out_each
	// template — the one place a single node is replayed over items; it has no
	// effect on a static fan_out_all / llm-router (distinct branches, no item
	// key). Unlike a subbot's Isolated, the tool still writes to the shared
	// workspace — it just partitions those writes; unlike an agent/judge
	// Readonly, it is not read-only. Default false = conservatively mutating.
	ParallelSafe bool

	// EnvExpansion is what the engine expands in this node's bodies before
	// they run (ADR-130): EnvExpansionBraced — the braced environment forms,
	// which an empty value also means — or EnvExpansionNone, which hands the
	// authored `${…}` text to the body's reader untouched. The compiler
	// refuses any other word, so nothing downstream reads a third state. It
	// is read through ExpandsBracedEnv alone — the chokepoint that prepares a
	// body (model.ToolBodyEnv) and the lint that names a defeated assignment
	// (C188) ask that one predicate — and the decline is env-scoped: `{{…}}`
	// template substitution runs after the reading either way.
	EnvExpansion string
}

// Values of a tool node's `env_expansion:` (ADR-130). Only EnvExpansionNone
// changes what the engine does; an absent property is EnvExpansionBraced,
// which is why the reading tests for `none` rather than for `braced`.
const (
	EnvExpansionBraced = "braced" // the engine answers the body's braced env forms (the default)
	EnvExpansionNone   = "none"   // the engine answers none of them: the body's env text is the author's
)

// ExpandsBracedEnv reports whether the engine answers the braced environment
// forms of this node's bodies before their reader runs (ADR-130). It is the
// one predicate every reader asks, so the declaration cannot be honoured at
// one site and ignored at another.
//
// It fails CLOSED: only EnvExpansionBraced and the empty string an absent
// property leaves expand. A nil node — no declaration carrier at all — and
// any word the compiler would have refused answer false, because the
// alternative is to rewrite a body the author may have declared verbatim,
// which is the one outcome the record exists to refuse. The compiler keeps
// both of those out of a run (C004 on an unknown word, a non-nil node at
// every call site), so the floor costs nothing and holds the day a new
// caller appears.
func (n *ToolNode) ExpandsBracedEnv() bool {
	if n == nil {
		return false
	}
	switch n.EnvExpansion {
	case EnvExpansionBraced, "":
		return true
	default:
		return false
	}
}

// ActionParam is one compiled argument of a connector action: the public key
// the operation declares, the authored value, and the template refs inside it.
type ActionParam struct {
	Key   string
	Value string
	Refs  []*Ref
}

// Verified Action policy values (ADR-044).
const (
	PolicyRequired   = "required"    // fail (resumable) if postcondition unmet; no recovery rungs
	PolicyRecover    = "recover"     // run recovery rungs, then fail if still unmet
	PolicyBestEffort = "best_effort" // warn + continue if postcondition unmet
)

// RecoverySpec is the compiled bound on a Verified Action node's recovery
// rungs (ADR-044). Rungs only run under Policy == "recover".
type RecoverySpec struct {
	MaxRepairAttempts int      // rung 3 (self-repair) bound
	MaxAgentAttempts  int      // rung 4 (agent recovery) bound; 0 = OFF
	Model             string   // recovery LLM spec (empty = ITERION_VERIFIED_ACTION_MODEL, else the engine's default)
	AgentTools        []string // rung-4 toolset, handed verbatim as the synthetic recovery agent's `tools:` (empty = on claw no tool at all, or `codemode` alone under the workflow's `codemode: on`, C352; the backend's own roster elsewhere)
}

// SubbotNode runs another .bot as a nested run. The runtime resolves With into
// the child's input vars, invokes the host-supplied SubbotRunner (which
// compiles + runs the child in the same store), and maps the child's terminal
// output to outputs.<subbot>.<field>. The child is a real run, so unlike a
// fan-out branch it may contain loops.
type SubbotNode struct {
	BaseNode
	Source       string         // path/ref to the child .bot (relative to the parent workdir)
	With         []*DataMapping // vars passed to the child run (key = child var name)
	OutputSchema string         // schema reference describing the child's terminal output
	Needs        []string       // resource names acquired before running the child
	// Isolated asserts the child does NOT mutate the parent's shared workspace,
	// letting the workspace-safety guard fan this subbot out in parallel. Mirror
	// of AgentNode/JudgeNode Readonly. Default false = conservatively mutating.
	Isolated bool
	// AutoMerge arms the child's worktree-finalization landing: when the
	// child's own workflow completes, its own worktree finalization merges
	// its branch (the same launch-intent vocabulary the runs API carries).
	// The child is the only actor: no bank ever writes a subbot child's
	// branch, so a launch whose plane leaves the child without a worktree
	// (`worktree: none` in the child .bot, or a run store with no
	// filesystem root) refuses the landing fields outright. Requires
	// Isolated: a child running in the parent's workspace has no
	// finalization of its own.
	AutoMerge bool
	// MergeInto is the child's landing target ("current" default, "none", or a
	// branch name); MergeStrategy is "squash" (default) or "merge". Both are
	// read only when AutoMerge arms the landing.
	MergeInto     string
	MergeStrategy string
}

// NodeKind implements Node.
func (n *SubbotNode) NodeKind() NodeKind { return NodeSubbot }

// NodeKind implements Node.
func (n *ToolNode) NodeKind() NodeKind { return NodeTool }

// GetPermission returns the node-level permission gate mode override
// ("" = inherit workflow). ToolNode does not implement LLMNode, but
// exposes this accessor for symmetry with AgentNode/JudgeNode.
func (n *ToolNode) GetPermission() string { return n.Permission }

// ComputeNode evaluates a set of named expressions over the standard
// reference namespaces (vars, input, outputs, artifacts, loop, run) and
// returns them as a structured output. It performs no LLM call and no
// shell-out; expressions are parsed at compile time and re-evaluated on
// each visit.
type ComputeNode struct {
	BaseNode
	SchemaFields
	Exprs         []*ComputeExpr // ordered field-name → parsed AST pairs
	Publish       string         // persistent artifact name (empty = not published)
	PublishLabels []string       // DSL artifact_labels: applied to the published artifact
	AwaitMode     AwaitMode
}

// ComputeExpr is a single field expression in a ComputeNode.
type ComputeExpr struct {
	Key string    // output field name
	AST *expr.AST // parsed expression
	Raw string    // original source for diagnostics / unparse
}

// NodeKind implements Node.
func (n *ComputeNode) NodeKind() NodeKind { return NodeCompute }

// EmitNode publishes a named event with an immutable payload into the
// run-scoped event registry (ADR-051). It performs no LLM call and no shell-out;
// the payload is resolved from the With data-mappings on each visit.
type EmitNode struct {
	BaseNode
	Event string         // event name to publish
	With  []*DataMapping // payload fields (immutable, resolved per visit)
}

// NodeKind implements Node.
func (n *EmitNode) NodeKind() NodeKind { return NodeEmit }

// WithNode is implemented by every node kind carrying a `with { ... }`
// payload. The seam exists so the passes that must read those mappings —
// reference validation above all — ask one question instead of naming each
// kind: a `with:` value is a template like any other, and a kind whose
// mappings no pass reads is a kind whose typos surface at run time.
//
// Its blind spot, stated rather than hidden: a future kind that grows a
// `with:` and does not implement this is invisible here. The list to check
// when adding one is every construction of a [DataMapping], and there are
// three: compileWithMappings serves the two node kinds below, compileEdges
// hand-rolls its own — the older and more visible pattern an author is likely
// to copy — and a fail node's `message:` is a mapping of one, walked
// separately.
type WithNode interface {
	Node
	WithMappings() []*DataMapping
}

// WithMappings implements WithNode.
func (n *SubbotNode) WithMappings() []*DataMapping { return n.With }

// WithMappings implements WithNode.
func (n *EmitNode) WithMappings() []*DataMapping { return n.With }

// WaitNode blocks its branch until the named event is emitted in the same run,
// then completes with the event payload as its output (ADR-051). The Timeout is
// mandatory (the "no silent infinity" invariant) and bounds the wait.
type WaitNode struct {
	BaseNode
	SchemaFields               // optional OutputSchema typing the received payload
	Event        string        // event name to wait for
	Timeout      time.Duration // mandatory bound on the wait
}

// NodeKind implements Node.
func (n *WaitNode) NodeKind() NodeKind { return NodeWait }

// AwaitAnswersNode blocks its branch until every pending async human question
// (posted via the ask_user_async tool by the From node — or by any node in the
// run when From is empty) has been answered, then completes with the collected
// answers as its output: {answers: [{interaction_id, node, question, answer}]}.
// The Timeout is mandatory (the "no silent infinity" invariant) and bounds the
// wait. The predicate is level-triggered against the interaction store, so
// answers that arrived while the process was down are honoured on resume.
type AwaitAnswersNode struct {
	BaseNode
	From    string        // optional node ref: only await questions posted by this node ("" = whole run)
	Timeout time.Duration // mandatory bound on the wait
}

// NodeKind implements Node.
func (n *AwaitAnswersNode) NodeKind() NodeKind { return NodeAwaitAnswers }

// DoneNode is a terminal success node.
type DoneNode struct {
	BaseNode
	AwaitMode AwaitMode // convergence strategy when multiple branches arrive
}

// NodeKind implements Node.
func (n *DoneNode) NodeKind() NodeKind { return NodeDone }

// FailNode is a terminal failure node.
//
// The implicit `fail` target carries none of the fields below and keeps
// the engine's generic outcome. A `fail <name>:` declaration fills them,
// which is what puts the bot's own diagnosis on the RUN — its
// `failure_code` and `error` — instead of leaving every deliberate
// refusal indistinguishable from every other.
type FailNode struct {
	BaseNode
	AwaitMode AwaitMode // convergence strategy when multiple branches arrive
	// Code is the UPPER_SNAKE failure code stamped on the run
	// (store.FailureCode). Empty = the generic FAIL_NODE.
	Code string
	// Message is the operator-facing reason, resolved against the run's
	// namespaces at fail time. Empty = the generic wording.
	Message *DataMapping
	// Resumable parks the run failed_resumable (checkpoint kept, the
	// retry machinery may pick it up) instead of terminal failed. Opt-in:
	// a fail node is intentional termination by default.
	Resumable bool
}

// NodeKind implements Node.
func (n *FailNode) NodeKind() NodeKind { return NodeFail }

// ---------------------------------------------------------------------------
// LLMNode — shared accessor interface for the two full LLM node kinds
// ---------------------------------------------------------------------------

// LLMNode is satisfied by *AgentNode and *JudgeNode — the two node kinds
// that carry the complete LLM field set (LLMFields, SchemaFields,
// InteractionFields plus tools, capabilities, MCP, memory, compaction,
// cursors, compress). It lets the field accessors below and the validators in
// validate*.go / mermaid.go iterate over both uniformly instead of
// repeating a `case *AgentNode … case *JudgeNode …` ladder at every read
// site.
//
// RouterNode embeds LLMFields too but deliberately does NOT satisfy
// LLMNode (it has no Publish/Session/Memory/…); call sites that also
// handle RouterLLM keep an explicit `case *RouterNode`. HumanNode keeps
// its own explicit branches as well. Because the methods are declared on
// *AgentNode / *JudgeNode (not on an embedded carrier), adding LLMNode
// changes neither the struct layout nor the JSON encoding — the
// field-literal construction used across the test suite keeps compiling.
type LLMNode interface {
	Node
	GetLLMFields() *LLMFields
	GetSchemaFields() *SchemaFields
	GetInteractionFields() *InteractionFields
	GetAwaitMode() AwaitMode
	GetSession() SessionMode
	GetSessionSlot() string
	GetPublish() string
	GetTools() []string
	GetToolMaxSteps() int
	GetCapabilities() []string
	GetSkills() []string
	GetActiveMCPServers() []string
	// GetMCP returns the node's own `mcp:` block, nil when it has none.
	// ActiveMCPServers is the RESOLVED set — ambient servers the node
	// inherited and servers it named, merged — so it cannot answer "did
	// this node ask for that server", and a reader that needs the
	// difference (the degrade event's `source`) must read the declaration.
	GetMCP() *MCPConfig
	GetCompaction() *Compaction
	GetMemory() *Memory
	GetCursors() *CursorInvocation
	// GetFallbacks returns the node's ordered `fallbacks:` routes. It is
	// on the interface — rather than executor-private state — because
	// three PRE-RUN analyses read a node's backend and would otherwise
	// be computed from the head element alone: the sandbox's iterion
	// bind-mount (containsClawNode), parallel-branch admission
	// (unrestrictedRouteWriteReason), and the fan_out_each mutation
	// guard. See ADR-087 decision 1.
	GetFallbacks() []Fallback
	GetCompress() string
	GetAutoMemory() string
	GetAmbientContext() string
	GetCodemode() string
	GetPermission() string
	GetPermissionAllow() []string
	GetPermissionAsk() []string
	GetPermissionDeny() []string
}

var (
	_ LLMNode = (*AgentNode)(nil)
	_ LLMNode = (*JudgeNode)(nil)
)

// LLMNode accessor methods on *AgentNode.
func (n *AgentNode) GetLLMFields() *LLMFields                 { return &n.LLMFields }
func (n *AgentNode) GetSchemaFields() *SchemaFields           { return &n.SchemaFields }
func (n *AgentNode) GetInteractionFields() *InteractionFields { return &n.InteractionFields }
func (n *AgentNode) GetAwaitMode() AwaitMode                  { return n.AwaitMode }
func (n *AgentNode) GetSession() SessionMode                  { return n.Session }
func (n *AgentNode) GetSessionSlot() string                   { return n.SessionSlot }
func (n *AgentNode) GetPublish() string                       { return n.Publish }
func (n *AgentNode) GetTools() []string                       { return n.Tools }
func (n *AgentNode) GetToolMaxSteps() int                     { return n.ToolMaxSteps }
func (n *AgentNode) GetCapabilities() []string                { return n.Capabilities }
func (n *AgentNode) GetSkills() []string                      { return n.Skills }
func (n *AgentNode) GetActiveMCPServers() []string            { return n.ActiveMCPServers }
func (n *AgentNode) GetMCP() *MCPConfig                       { return n.MCP }
func (n *AgentNode) GetCompaction() *Compaction               { return n.Compaction }
func (n *AgentNode) GetMemory() *Memory                       { return n.Memory }
func (n *AgentNode) GetCursors() *CursorInvocation            { return n.Cursors }
func (n *AgentNode) GetFallbacks() []Fallback                 { return n.Fallbacks }
func (n *AgentNode) GetCompress() string                      { return n.Compress }
func (n *AgentNode) GetAutoMemory() string                    { return n.AutoMemory }
func (n *AgentNode) GetAmbientContext() string                { return n.AmbientContext }
func (n *AgentNode) GetCodemode() string                      { return n.Codemode }
func (n *AgentNode) GetPermission() string                    { return n.Permission }
func (n *AgentNode) GetPermissionAllow() []string             { return n.PermissionAllow }
func (n *AgentNode) GetPermissionAsk() []string               { return n.PermissionAsk }
func (n *AgentNode) GetPermissionDeny() []string              { return n.PermissionDeny }

// LLMNode accessor methods on *JudgeNode.
func (n *JudgeNode) GetLLMFields() *LLMFields                 { return &n.LLMFields }
func (n *JudgeNode) GetSchemaFields() *SchemaFields           { return &n.SchemaFields }
func (n *JudgeNode) GetInteractionFields() *InteractionFields { return &n.InteractionFields }
func (n *JudgeNode) GetAwaitMode() AwaitMode                  { return n.AwaitMode }
func (n *JudgeNode) GetSession() SessionMode                  { return n.Session }
func (n *JudgeNode) GetSessionSlot() string                   { return n.SessionSlot }
func (n *JudgeNode) GetPublish() string                       { return n.Publish }
func (n *JudgeNode) GetTools() []string                       { return n.Tools }
func (n *JudgeNode) GetToolMaxSteps() int                     { return n.ToolMaxSteps }
func (n *JudgeNode) GetCapabilities() []string                { return n.Capabilities }
func (n *JudgeNode) GetSkills() []string                      { return n.Skills }
func (n *JudgeNode) GetActiveMCPServers() []string            { return n.ActiveMCPServers }
func (n *JudgeNode) GetMCP() *MCPConfig                       { return n.MCP }
func (n *JudgeNode) GetCompaction() *Compaction               { return n.Compaction }
func (n *JudgeNode) GetMemory() *Memory                       { return n.Memory }
func (n *JudgeNode) GetCursors() *CursorInvocation            { return n.Cursors }
func (n *JudgeNode) GetFallbacks() []Fallback                 { return n.Fallbacks }
func (n *JudgeNode) GetCompress() string                      { return n.Compress }
func (n *JudgeNode) GetAutoMemory() string                    { return n.AutoMemory }
func (n *JudgeNode) GetAmbientContext() string                { return n.AmbientContext }
func (n *JudgeNode) GetCodemode() string                      { return n.Codemode }
func (n *JudgeNode) GetPermission() string                    { return n.Permission }
func (n *JudgeNode) GetPermissionAllow() []string             { return n.PermissionAllow }
func (n *JudgeNode) GetPermissionAsk() []string               { return n.PermissionAsk }
func (n *JudgeNode) GetPermissionDeny() []string              { return n.PermissionDeny }

// ---------------------------------------------------------------------------
// Node field accessors — exported helpers that extract fields from concrete
// node types via the Node interface. Consumers should use these instead of
// writing their own type switches. The Agent/Judge arms collapse to a
// single `case LLMNode` branch.
// ---------------------------------------------------------------------------

// NodeAwaitMode returns the AwaitMode for nodes that support it, or AwaitNone.
func NodeAwaitMode(n Node) AwaitMode {
	switch n := n.(type) {
	case LLMNode:
		return n.GetAwaitMode()
	case *HumanNode:
		return n.AwaitMode
	case *ToolNode:
		return n.AwaitMode
	case *ComputeNode:
		return n.AwaitMode
	case *DoneNode:
		return n.AwaitMode
	case *FailNode:
		return n.AwaitMode
	}
	return AwaitNone
}

// NodeImplicitOutputFields returns the FIXED output field names of node
// kinds whose output shape is built in rather than schema-declared
// (await_answers → {answers}). nil for every other kind. Reference
// validation accepts exactly these fields and hard-errors on any other,
// keeping the per-kind knowledge here instead of inside the validators.
func NodeImplicitOutputFields(n Node) []string {
	if _, ok := n.(*AwaitAnswersNode); ok {
		return []string{"answers"}
	}
	return nil
}

// NodeOutputSchema returns the OutputSchema for nodes that support it, or "".
func NodeOutputSchema(n Node) string {
	switch n := n.(type) {
	case LLMNode:
		return n.GetSchemaFields().OutputSchema
	case *HumanNode:
		return n.OutputSchema
	case *ToolNode:
		return n.OutputSchema
	case *ComputeNode:
		return n.OutputSchema
	case *SubbotNode:
		return n.OutputSchema
	case *WaitNode:
		return n.OutputSchema
	}
	return ""
}

// NodeInputSchema returns the InputSchema for nodes that support it, or "".
func NodeInputSchema(n Node) string {
	switch n := n.(type) {
	case LLMNode:
		return n.GetSchemaFields().InputSchema
	case *HumanNode:
		return n.InputSchema
	case *ToolNode:
		return n.InputSchema
	case *ComputeNode:
		return n.InputSchema
	}
	return ""
}

// NodePublish returns the Publish field for nodes that support it, or "".
func NodePublish(n Node) string {
	switch n := n.(type) {
	case LLMNode:
		return n.GetPublish()
	case *HumanNode:
		return n.Publish
	case *ToolNode:
		return n.Publish
	case *ComputeNode:
		return n.Publish
	}
	return ""
}

// NodePublishLabels returns the DSL `artifact_labels:` list for the
// publish-capable node types (Agent/Human/Tool/Compute), or nil. Judge
// nodes don't publish, so they're excluded.
func NodePublishLabels(n Node) []string {
	switch n := n.(type) {
	case *AgentNode:
		return n.PublishLabels
	case *HumanNode:
		return n.PublishLabels
	case *ToolNode:
		return n.PublishLabels
	case *ComputeNode:
		return n.PublishLabels
	}
	return nil
}

// NodeDeliverables returns the DSL `deliverables:` list of the node kinds
// that run something in a workspace (agent, judge, tool), or nil.
//
// It is the ONE reader of the declaration: the collector, a validator and a
// report ask here instead of type-switching again, so a node kind that
// gains the property is served everywhere at once — and the handle a
// deliverable is served under is its base name, decided here with
// DeliverableName rather than re-derived per reader.
//
// A human node's file comes from the operator's upload and a compute node
// writes nothing, so neither accepts the property: the parser refuses it by
// name there, which is a typed refusal rather than a silent drop.
func NodeDeliverables(n Node) []string {
	switch n := n.(type) {
	case *AgentNode:
		return n.Deliverables
	case *JudgeNode:
		return n.Deliverables
	case *ToolNode:
		return n.Deliverables
	}
	return nil
}

// DeliverableName is the handle a declared deliverable is served under: its
// base name, extension included (`out/report.md` is served as `report.md`,
// which is what G119 settled and what the download route addresses). Empty
// when the path names no file.
func DeliverableName(declared string) string {
	cleaned := strings.TrimSpace(declared)
	if cleaned == "" || strings.HasSuffix(cleaned, "/") {
		return ""
	}
	base := path.Base(path.Clean(cleaned))
	switch base {
	case ".", "..", "/":
		return ""
	}
	return base
}

// DeliverableRefusal is why a declared deliverable cannot be resolved inside
// the node's workspace — empty when it can: non-empty, relative, naming a
// file rather than a directory, and not escaping upwards. The collector
// reads the file from the workspace, so a path outside it is a promise no
// run can keep — C317 refuses it where it is written, with this reason.
//
// A template (`{{…}}`) or an environment form (`${…}`) is judged like any
// other text: no rendering can make `/tmp/report.md` relative, so a
// templated entry is held to the same shape. Only what a template renders
// TO escapes this answer, and that is the collector's to refuse where it
// resolves the path.
func DeliverableRefusal(declared string) string {
	cleaned := strings.TrimSpace(declared)
	switch {
	case cleaned == "":
		return "empty"
	case strings.HasPrefix(cleaned, "/"):
		return "absolute"
	}
	normalised := path.Clean(cleaned)
	if normalised == ".." || strings.HasPrefix(normalised, "../") {
		return "climbs out of the workspace"
	}
	if normalised == "." || DeliverableName(cleaned) == "" {
		return "a directory"
	}
	return ""
}

// DeliverableIsWorkspacePath answers whether a declared deliverable can be
// resolved inside the node's workspace: DeliverableRefusal has nothing to
// say against it.
func DeliverableIsWorkspacePath(declared string) bool {
	return DeliverableRefusal(declared) == ""
}

// NodeInteraction returns the Interaction field for nodes that support it, or InteractionNone.
func NodeInteraction(n Node) InteractionMode {
	switch n := n.(type) {
	case LLMNode:
		return n.GetInteractionFields().Interaction
	case *HumanNode:
		return n.Interaction
	}
	return InteractionNone
}

// NodeActiveMCPServers returns the ActiveMCPServers list for nodes that support it, or nil.
func NodeActiveMCPServers(n Node) []string {
	if ln, ok := n.(LLMNode); ok {
		return ln.GetActiveMCPServers()
	}
	return nil
}

// DeclaresMCPServer reports whether the node's own `mcp: servers:` block, or
// the workflow-level one, names `server` — the half of a node's active set
// the BOT asked for, as opposed to the ambient servers it inherited from the
// target repository's `.mcp.json` or the plugin catalog. ActiveMCPServers
// holds both, merged, so this is the only place the difference survives.
//
// Both blocks count, and the workflow one is not optional: `mcp: servers:`
// at workflow level is the documented spelling for "these servers, on every
// node", and PrepareWorkflow folds it into each node's active set while
// leaving the node's own config nil. Reading the node alone therefore called
// a server the bot declared "ambient".
func DeclaresMCPServer(n Node, wfMCP *MCPConfig, server string) bool {
	if mcpConfigNames(wfMCP, server) {
		return true
	}
	ln, ok := n.(LLMNode)
	if !ok {
		return false
	}
	return mcpConfigNames(ln.GetMCP(), server)
}

func mcpConfigNames(cfg *MCPConfig, server string) bool {
	if cfg == nil {
		return false
	}
	for _, name := range cfg.Servers {
		if name == server {
			return true
		}
	}
	return false
}

// IsTerminalNode returns true if the node is a DoneNode or FailNode.
func IsTerminalNode(n Node) bool {
	switch n.(type) {
	case *DoneNode, *FailNode:
		return true
	}
	return false
}

// NodePromptRefs returns all prompt reference names used by a node.
func NodePromptRefs(node Node) []string {
	var refs []string
	// Extract LLMFields prompts if applicable.
	switch n := node.(type) {
	case LLMNode:
		refs = appendLLMPromptRefs(refs, n.GetLLMFields())
		if p := n.GetInteractionFields().InteractionPrompt; p != "" {
			refs = append(refs, p)
		}
	case *RouterNode:
		refs = appendLLMPromptRefs(refs, &n.LLMFields)
	case *HumanNode:
		if n.SystemPrompt != "" {
			refs = append(refs, n.SystemPrompt)
		}
		if n.InteractionPrompt != "" {
			refs = append(refs, n.InteractionPrompt)
		}
		if n.Instructions != "" {
			refs = append(refs, n.Instructions)
		}
	}
	return refs
}

// NodeArtifactRefs returns every logical artifact name that can feed a node,
// either directly from its body/prompts or through an incoming edge mapping.
// Runtime callers that know which incoming edges fired should use
// NodeArtifactRefsForEdges to exclude unselected alternatives.
func NodeArtifactRefs(w *Workflow, nodeID string) []string {
	return NodeArtifactRefsForEdges(w, nodeID, nil)
}

// NodeArtifactRefsForEdges is NodeArtifactRefs with an optional incoming-edge
// predicate. A nil predicate includes all incoming mappings.
func NodeArtifactRefsForEdges(w *Workflow, nodeID string, includeIncoming func(*Edge) bool) []string {
	if w == nil || nodeID == "" {
		return nil
	}
	seen := make(map[string]struct{})
	addArtifactRef := func(ref *Ref) {
		if ref == nil || ref.Kind != RefArtifacts {
			return
		}
		if len(ref.Path) > 0 {
			seen[ref.Path[0]] = struct{}{}
			return
		}
		// Expressions may index the namespace dynamically (`artifacts[name]`)
		// or consume it wholesale. The exact key is then a runtime value, so
		// conservatively bind the produced artifact revisions that are present
		// when the node executes. artifactContractFor applies that presence
		// filter; enumerating names here keeps the immutable contract complete.
		for _, producer := range w.Nodes {
			if name := NodePublish(producer); name != "" {
				seen[name] = struct{}{}
			}
		}
	}
	// Artifact dependency discovery needs reference ownership, not source
	// positions. The compiler supplies span maps for diagnostics; nil maps keep
	// this runtime-facing helper independent of parser metadata.
	for _, rc := range collectAllRefs(w, nil, nil, nil) {
		if rc.NodeID != nodeID || rc.EdgeTo != "" {
			continue
		}
		addArtifactRef(rc.Ref)
	}
	// A human node's `review_url:` sits outside collectAllRefs' compiler
	// diagnostics — C101 owns its unknown-output verdict — but it consumes
	// the same artifact values and therefore belongs in the producer's
	// durable dependency contract. An LLM node's `images:` needs no arm
	// here: collectAllRefs walks it, so the loop above already carries its
	// artifact dependencies.
	addArtifactRefs := func(refs []*Ref) {
		for _, ref := range refs {
			addArtifactRef(ref)
		}
	}
	switch node := w.Nodes[nodeID].(type) {
	case *ToolNode:
		addArtifactRefs(node.PostcondRefs)
	case *HumanNode:
		addArtifactRefs(node.ReviewURLRefs)
	}
	for _, edge := range w.Edges {
		if edge == nil || edge.To != nodeID || (includeIncoming != nil && !includeIncoming(edge)) {
			continue
		}
		for _, mapping := range edge.With {
			for _, ref := range mapping.Refs {
				addArtifactRef(ref)
			}
		}
	}
	refs := make([]string, 0, len(seen))
	for ref := range seen {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
}

// appendLLMPromptRefs appends SystemPrompt and UserPrompt from LLMFields if set.
func appendLLMPromptRefs(refs []string, f *LLMFields) []string {
	if f.SystemPrompt != "" {
		refs = append(refs, f.SystemPrompt)
	}
	if f.UserPrompt != "" {
		refs = append(refs, f.UserPrompt)
	}
	return refs
}

// ---------------------------------------------------------------------------
// Session, Router, Await, Interaction modes (mirrored from AST for IR independence)
// ---------------------------------------------------------------------------

type SessionMode = types.SessionMode

const (
	SessionFresh              = types.SessionFresh
	SessionInherit            = types.SessionInherit
	SessionInheritIfAvailable = types.SessionInheritIfAvailable
	SessionArtifactsOnly      = types.SessionArtifactsOnly
	SessionFork               = types.SessionFork
	SessionPersist            = types.SessionPersist
)

type RouterMode = types.RouterMode

const (
	RouterFanOutAll  = types.RouterFanOutAll
	RouterCondition  = types.RouterCondition
	RouterRoundRobin = types.RouterRoundRobin
	RouterLLM        = types.RouterLLM
	RouterFanOutEach = types.RouterFanOutEach
)

// AwaitMode determines how a convergence point handles multiple incoming branches.
type AwaitMode = types.AwaitMode

const (
	AwaitNone       = types.AwaitNone
	AwaitWaitAll    = types.AwaitWaitAll
	AwaitBestEffort = types.AwaitBestEffort
)

// InteractionMode controls how a node handles user interaction requests.
// Available on agent, judge, and human nodes.
type InteractionMode = types.InteractionMode

const (
	InteractionNone        = types.InteractionNone
	InteractionHuman       = types.InteractionHuman
	InteractionLLM         = types.InteractionLLM
	InteractionLLMOrHuman  = types.InteractionLLMOrHuman
	InteractionReview      = types.InteractionReview
	InteractionAsync       = types.InteractionAsync
	InteractionHumanOrHost = types.InteractionHumanOrHost
)

// Review-gate posture values (interaction: review).
const (
	PostureHumanRequired  = "human_required"   // always wait for the human's merge action (default)
	PostureAgentVerdictOK = "agent_verdict_ok" // a high-confidence companion approval may auto-merge
)

// DefaultReviewMaxTurns bounds the companion↔human dialogue so it always
// converges to an asymptote rather than re-pausing forever.
const DefaultReviewMaxTurns = 8

// ---------------------------------------------------------------------------
// MCP
// ---------------------------------------------------------------------------

// MCPTransport identifies the transport used by an MCP server.
type MCPTransport = types.MCPTransport

const (
	MCPTransportUnknown = types.MCPTransportUnknown
	MCPTransportStdio   = types.MCPTransportStdio
	MCPTransportHTTP    = types.MCPTransportHTTP
	MCPTransportSSE     = types.MCPTransportSSE
)

// MCPServer is a reusable MCP server declaration or resolved catalog entry.
type MCPServer struct {
	Name      string
	Transport MCPTransport
	Command   string
	Args      []string
	URL       string
	Headers   map[string]string
	// Env carries extra environment variables for a stdio server process.
	// The DSL `mcp_server` block has no `env:`; this is populated only for
	// plugin-contributed servers (e.g. firecrawl's FIRECRAWL_API_URL /
	// FIRECRAWL_API_KEY), whose manifest env is resolved at catalog-build
	// time. Without threading it here the self-host routing is lost and the
	// server would fall back to its public API.
	Env  map[string]string
	Auth *MCPAuth
	// Origin records who controls this server's definition — the
	// workflow's source tree, the bot author, or the operator's plugin
	// root. Resolved when the catalog is built (pkg/backend/mcp), it is
	// a plain string here so the IR keeps no dependency on the MCP
	// package. Empty means unknown, which downstream treats as
	// untrusted.
	Origin string
}

// MCPAuth describes how to authenticate against an MCP server.
// Only the OAuth2 authorization-code + PKCE flow is wired today;
// `Type` is reserved for future schemes (bearer, mTLS, ...).
type MCPAuth struct {
	// Type is the authentication scheme. The only supported value is
	// "oauth2"; other values produce a C-code diagnostic.
	Type string

	// AuthURL is the OAuth authorization endpoint the user's browser
	// visits to consent.
	AuthURL string

	// TokenURL is the back-channel endpoint that issues access and
	// refresh tokens.
	TokenURL string

	// RevokeURL is the optional RFC 7009 revocation endpoint.
	RevokeURL string

	// ClientID is the OAuth client identifier registered with the
	// provider.
	ClientID string

	// Scopes is the set of OAuth scopes requested at authorization.
	Scopes []string
}

// MCPConfig represents workflow-level or node-level MCP activation/filtering.
type MCPConfig struct {
	AutoloadProject *bool
	Inherit         *bool
	Servers         []string
	Disable         []string
}

// ---------------------------------------------------------------------------
// Edge — compiled directed transition
// ---------------------------------------------------------------------------

// Edge represents a directed transition between two nodes, with optional
// condition, loop reference, and data mappings.
type Edge struct {
	From string // source node ID
	To   string // target node ID

	// Condition (optional). Condition is a field name from the source
	// node's output schema. Negated inverts the check. Mutually exclusive
	// with Expression: the compiler chooses one form per edge.
	Condition string
	Negated   bool

	// Expression (optional). When non-nil, this parsed expression replaces
	// Condition/Negated and is evaluated against the source node's output
	// (exposed as `input`/`outputs.<self>`), the run vars, artifacts, and
	// loop/run namespaces.
	Expression    *expr.AST
	ExpressionSrc string // original source string preserved for unparse/debug

	// IsElse marks the explicit fallback edge (`src -> dst else`): taken
	// only when no conditional sibling matched and no loop or foreach
	// back-edge from the node still has work. Runtime-wise it plays
	// the same role as a bare unconditional edge among conditional
	// siblings — the compiler validates the stricter contract (C015/
	// C039/C040) and IsConditional stays false (else is guardless).
	IsElse bool

	// Loop reference (optional). LoopName references a Loop in Workflow.Loops.
	LoopName string

	// Foreach reference (optional). ForeachName references a Foreach in
	// Workflow.Foreaches: a (back-)edge that iterates its body over a
	// collection, in order. Mutually exclusive with LoopName.
	ForeachName string

	// Data mappings (optional). Each entry maps a target input field
	// to a resolved reference expression.
	With []*DataMapping
}

// DataMapping maps a target input field key to a parsed reference.
type DataMapping struct {
	Key  string // target input field name
	Refs []*Ref // parsed references from the template value
	Raw  string // original template string for debugging
}

// IsConditional reports whether an edge carries any predicate (simple
// boolean field or parsed expression). Used by validators and the runtime
// to distinguish guarded edges from unconditional fallbacks.
func (e *Edge) IsConditional() bool {
	if e == nil {
		return false
	}
	return e.Condition != "" || e.Expression != nil
}

// IsBoundedIteration reports whether an edge is a bounded iteration back-edge —
// either a named loop (max_iterations) or a foreach (collection-bounded). Such
// edges are cycles by design and are not default fall-through edges.
func (e *Edge) IsBoundedIteration() bool {
	return e != nil && (e.LoopName != "" || e.ForeachName != "")
}

// ---------------------------------------------------------------------------
// Ref — normalized reference expression
// ---------------------------------------------------------------------------

// RefKind discriminates the namespace of a reference.
type RefKind int

const (
	RefVars        RefKind = iota // {{vars.x}}
	RefInput                      // {{input.field}}
	RefOutputs                    // {{outputs.node}} or {{outputs.node.field}}
	RefArtifacts                  // {{artifacts.name}}
	RefAttachments                // {{attachments.name[.path|.url|.mime|.size|.sha256]}}
	RefLoop                       // {{loop.<name>.iteration}} / .max / .previous_output[.field]
	RefRun                        // {{run.id}}
	RefSecrets                    // {{secrets.<name>}} — renders the placeholder; materialised at exec
	RefEach                       // {{each.<name>.item|index|count|first|last}} — sequential foreach binding
	RefLiteralOpen                // {{"{{"}} — literal source delimiter; append to preserve prior RefKind values
)

func (rk RefKind) String() string {
	switch rk {
	case RefVars:
		return "vars"
	case RefInput:
		return "input"
	case RefOutputs:
		return "outputs"
	case RefArtifacts:
		return "artifacts"
	case RefAttachments:
		return "attachments"
	case RefLoop:
		return "loop"
	case RefRun:
		return "run"
	case RefSecrets:
		return "secrets"
	case RefEach:
		return "each"
	case RefLiteralOpen:
		return "literal_open"
	default:
		return "unknown"
	}
}

// Ref is a single normalized reference extracted from a template expression.
// Examples:
//
//	{{vars.x}}                → Kind=RefVars, Path=["x"]
//	{{outputs.node}}          → Kind=RefOutputs, Path=["node"]
//	{{outputs.node.field}}    → Kind=RefOutputs, Path=["node","field"]
//	{{input.field}}           → Kind=RefInput, Path=["field"]
//	{{artifacts.name}}        → Kind=RefArtifacts, Path=["name"]
type Ref struct {
	Kind RefKind
	Path []string // dotted path segments after the namespace
	Raw  string   // original template expression, e.g. "{{outputs.node.field}}"
	// Unquoted indicates the author requested raw substitution by writing
	// `{{!input.X}}` (bang prefix). The runtime substitutes the value
	// verbatim into shell tool commands instead of running it through
	// shellEscape — useful when the substituted value is itself a shell
	// snippet that must be re-interpreted (e.g. a command line emitted
	// upstream by a stack-detection agent). Trades shell-injection
	// containment for re-interpretability; only use on trusted inputs.
	Unquoted bool
}

// ---------------------------------------------------------------------------
// Schema — resolved schema definition
// ---------------------------------------------------------------------------

// Schema is a resolved schema with its fields.
type Schema struct {
	Name   string
	Fields []*SchemaField
}

// SchemaField is a single field in a schema.
type SchemaField struct {
	Name       string
	Type       FieldType
	EnumValues []string // non-nil only if enum constraint present
}

// FieldType enumerates the V1 schema field types.
type FieldType = types.FieldType

const (
	FieldTypeString      = types.FieldTypeString
	FieldTypeBool        = types.FieldTypeBool
	FieldTypeInt         = types.FieldTypeInt
	FieldTypeFloat       = types.FieldTypeFloat
	FieldTypeJSON        = types.FieldTypeJSON
	FieldTypeStringArray = types.FieldTypeStringArray
	FieldTypeFile        = types.FieldTypeFile
)

// ---------------------------------------------------------------------------
// Prompt — resolved prompt with parsed template references
// ---------------------------------------------------------------------------

// Prompt is a resolved prompt declaration. TemplateRefs contains all
// references extracted from the prompt body.
type Prompt struct {
	Name         string
	Body         string // raw template text
	TemplateRefs []*Ref // references found in the body
}

// ---------------------------------------------------------------------------
// Var — resolved workflow variable
// ---------------------------------------------------------------------------

// Var is a resolved workflow variable with its type and optional default.
type Var struct {
	Name       string
	Type       VarType
	EnumValues []string // non-nil only if enum constraint present (string vars)
	// Matching is the RE2 source of a `[matching: "<re>"]` constraint
	// (string vars), empty when unconstrained. The pattern is carried as
	// TEXT, not as a compiled *regexp.Regexp: the text is what round-trips
	// through the unparser and the JSON transport, and what a diagnostic
	// quotes back to the author.
	Matching   string
	HasDefault bool
	Default    any // string, int64, float64, or bool
}

// Secret is a resolved workflow secret declaration. Value is the raw
// value expression (typically "${ENV}" / a {{vars.X}} reference),
// resolved to the real plaintext at run start by the runtime; the agent
// only ever sees either a placeholder (As=value) or the mounted file path
// (As=file). Hosts scopes which egress destinations the secret may be
// materialised toward (Layer 2).
type Secret struct {
	Name      string
	Value     string
	As        string
	MountPath string
	Env       string
	Optional  bool // file secret: skip the mount (no error) when unresolved
	Hosts     []string
	// Sinks names the materialization sinks the secret is granted to
	// (pkg/dsl/secretsink); nil grants every sink. The compiler refuses a
	// reference that reaches an ungranted sink, and the guard honours the
	// grants the compiler cannot see (ADR-146).
	Sinks       []string
	Description string
}

func (s *Secret) IsFile() bool {
	return s != nil && s.As == "file"
}

// HasInlineValue reports whether the declaration carries its own `value:`
// expression. Such a secret is resolved by the run from that expression; a
// stored secret, a bot binding or a launch override fills only a declaration
// without one. Both launch resolutions (the cloud publisher's and the local
// store's, runview.StampLocalCredentials), both required-secret gates, the
// sandbox file-secret mount (runtime.addSecretFileMounts) and the secret guard
// choose between the two sources through this predicate. The cloud runner's
// file writer for an unsandboxed pod (runner.materializeFileSecretsNoSandbox)
// reads the resolved credentials alone, so an inline-valued `as: file` secret
// is not written there.
func (s *Secret) HasInlineValue() bool {
	return s != nil && strings.TrimSpace(s.Value) != ""
}

// RequiredSecretNames returns, sorted, the declared secret names that MUST
// resolve to a non-empty value for a run to proceed: non-`optional` and with
// no inline `value:` (an inline value is materialised by the run, never
// resolved from the store). Both launch-time required-secret gates (the cloud
// publisher's and the local executor's) and the bot setup read model read
// this one definition. Nil-safe.
func (w *Workflow) RequiredSecretNames() []string {
	if w == nil || len(w.Secrets) == 0 {
		return nil
	}
	names := make([]string, 0, len(w.Secrets))
	for name, s := range w.Secrets {
		if s == nil || s.Optional || s.HasInlineValue() {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

// OptionalSecretNames is RequiredSecretNames' complement among the declared
// secrets a launch must be given: the `optional: true` ones without an inline
// value, sorted. A run starts without them, but the steps that read one skip
// or degrade, so a setup view names them rather than reading "no secret".
func (w *Workflow) OptionalSecretNames() []string {
	if w == nil || len(w.Secrets) == 0 {
		return nil
	}
	names := make([]string, 0, len(w.Secrets))
	for name, s := range w.Secrets {
		if s == nil || !s.Optional || s.HasInlineValue() {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	return names
}

// Grants reports whether the secret may reach sink: every sink when the
// declaration names none, the named ones otherwise.
func (s *Secret) Grants(sink string) bool {
	return s != nil && secretsink.Grants(s.Sinks, sink)
}

// VarType enumerates variable types.
type VarType int

const (
	VarString VarType = iota
	VarBool
	VarInt
	VarFloat
	VarJSON
	VarStringArray
)

func (vt VarType) String() string {
	switch vt {
	case VarString:
		return "string"
	case VarBool:
		return "bool"
	case VarInt:
		return "int"
	case VarFloat:
		return "float"
	case VarJSON:
		return "json"
	case VarStringArray:
		return "string[]"
	default:
		return "unknown"
	}
}

// AsFieldType maps a VarType to the equivalent schema FieldType. ok is false
// for VarJSON (which is "any" — no single field type) so callers can bail to
// "no opinion" rather than treat it as a concrete type. The two enums are
// parallel; this is the one canonical mapping between them.
func (vt VarType) AsFieldType() (FieldType, bool) {
	switch vt {
	case VarString:
		return FieldTypeString, true
	case VarBool:
		return FieldTypeBool, true
	case VarInt:
		return FieldTypeInt, true
	case VarFloat:
		return FieldTypeFloat, true
	case VarStringArray:
		return FieldTypeStringArray, true
	}
	return FieldTypeJSON, false // VarJSON / unknown → no opinion
}

// ---------------------------------------------------------------------------
// Preset — resolved named bundle of variable values
// ---------------------------------------------------------------------------

// Preset is a resolved named "sous-bot": a launch-time specialization of a
// bot. Values are variable overrides stored with their coerced Go types
// (string, int64, float64, bool) matching the declared Var's type; the
// runtime overlays them onto the default vars before applying any `--var`
// flag. Prompt/Skills/DisplayName/Description are populated only for
// file-based presets (a bundle's `presets/<name>.md`); in-source `presets:`
// blocks leave them empty (var-only). Operators select a preset at run time
// via `--preset <name>` or the studio Launch picker.
type Preset struct {
	Name string
	// Values are variable overrides applied to the run (defaults < preset <
	// --var). Keys not declared by the workflow's `vars:` are dropped by the
	// engine's resolveVars, same as a stray --var.
	Values map[string]any
	// DisplayName is the operator-facing label (e.g. "Improve Quality (SRE)");
	// falls back to Name when empty. File-based presets only.
	DisplayName string
	// Description is a one-line summary surfaced in the studio Launch picker.
	// File-based presets only.
	Description string
	// Prompt is the bias fragment appended to the system prompt of every
	// model task the run builds, under a "## Focus" section at run time (see
	// delegate.Task.PresetFragment; Workflow.RendersPresetPrompt says which
	// node kinds build one).
	// Supports `{{vars.X}}` template refs, resolved per node. File-based only.
	Prompt string
	// Skills lists bundle skill names this preset makes relevant (e.g.
	// "lang-js-fallow"). All bundle skills are mirrored regardless; this list
	// is surfaced as a hint in the "## Focus" section and in the studio.
	// File-based presets only.
	Skills []string
}

// ---------------------------------------------------------------------------
// Attachment — resolved workflow attachment (binary input)
// ---------------------------------------------------------------------------

// Attachment is a resolved attachment declaration. The bytes themselves
// are persisted by the run store; this struct only carries the schema
// (name, type, validation hints) consumed by the parser, runtime and
// studio frontend.
type Attachment struct {
	Name        string
	Type        AttachmentType
	Required    bool
	AcceptMIME  []string // nil = inherit server allowlist
	Description string
}

// AttachmentType enumerates the supported attachment binary types.
type AttachmentType int

const (
	AttachmentFile AttachmentType = iota
	AttachmentImage
)

func (a AttachmentType) String() string {
	switch a {
	case AttachmentFile:
		return "file"
	case AttachmentImage:
		return "image"
	}
	return "unknown"
}

// AttachmentSubFields enumerates the sub-fields that may appear after
// `attachments.<name>.` in a template reference.
//
// Example: `{{attachments.logo.url}}` has SubField "url".
var AttachmentSubFields = map[string]struct{}{
	"path":   {},
	"url":    {},
	"mime":   {},
	"size":   {},
	"sha256": {},
}

// ---------------------------------------------------------------------------
// Loop — named bounded loop definition
// ---------------------------------------------------------------------------

// Loop defines a named bounded loop. Multiple edges can reference
// the same loop; the runtime shares a single counter per loop name.
type Loop struct {
	Name          string
	MaxIterations int
	// MaxIterationsExpr is the authored template or expression source. Literal
	// caps leave it empty. Templates carry Refs; expressions carry an immutable
	// AST. Both are resolved from live state at each attempted crossing.
	MaxIterationsExpr     string
	MaxIterationsExprRefs []*Ref
	MaxIterationsAST      *expr.AST // expression form, evaluated at each crossing
	// capRecords is what reading the cap's expression spent of the bot's
	// read budget: every further edge that carries the loop spends it again
	// (compileEdges), since the validators read the cap once per edge.
	capRecords int
	// Unbounded marks `as <name>(unbounded)`: the loop has no user iteration
	// cap. It still terminates — the runtime bounds it by FuelCap (the
	// effective fuel ceiling) and by a liveness monitor (no-progress halt).
	// The cycle is still *declared*, so C019 stays silent. FuelCap is the
	// resolved per-loop fuel: the clause's own fuel, else budget.max_iterations.
	Unbounded bool
	FuelCap   int
	// Guard is the loop-clause opt-out of the back-edge affordability
	// guard (`as name(3) guard: off`): "on" or "off", empty inherits the
	// chain (--loop-budget-guard → workflow loop_budget_guard: →
	// ITERION_LOOP_BUDGET_GUARD → on). The runtime reads it through
	// loopBudgetGuardEnabledFor; the exit grace refuses itself when ANY
	// loop opts out, because a graced run could take that loop's
	// back-edge and keep looping on a spent budget.
	Guard string
	// SizedByExpr is the authored work-signal source (`as name(3) sized_by
	// "outputs.probe.pending"`), SizedByAST its compiled expression. The
	// runtime evaluates it when the loop's budget mark is taken and when
	// its back-edge is priced, and scales the previous crossing's cost by
	// size_now / size_at_previous_crossing — a loop whose iterations
	// shrink is priced by its real traversal instead of its first,
	// largest pass (#2677). Empty/nil keeps the unscaled pricing.
	SizedByExpr string
	SizedByAST  *expr.AST
	// sizeRecords is what reading the signal's expression spent of the
	// bot's read budget, re-spent for every further edge carrying the
	// loop — the cap's capRecords rule, applied to sized_by.
	sizeRecords int
	// Body is the set of node IDs that participate in the loop's cycle —
	// each node from which the loop's edge target is reachable and which
	// can reach the loop's edge source (i.e. nodes on a path that closes
	// the iteration). Computed at compile time. The runtime resets the
	// loop's counter when a non-loop edge enters a body node from a
	// non-body source, so the budget becomes per-entry rather than
	// global to the whole run (a fix loop nested inside a package loop
	// gets a fresh budget every package).
	Body map[string]bool
	// Entries is the set of node IDs that serve as the loop's entry
	// point — i.e. the targets of the loop-bearing back-edges. Used by
	// the runtime to scope the counter-reset rule precisely to "we are
	// re-entering the loop at its top", instead of "we are entering
	// any body node from outside the body". The looser rule misfires
	// when the body is computed too narrowly (e.g. a nested loop whose
	// non-loop forward+reverse BFS yields only the back-edge endpoints
	// — see recovery_loop in bots/secured-renovacy/main.bot: the body
	// was {alt_review, review_commit_auto}, so the edge
	// fix_X → review_commit_auto reset the counter every cycle and
	// review_commit_auto's iteration_path stuck at recovery_loop=0).
	Entries map[string]bool
}

// Foreach defines a named sequential iteration over a collection. A
// back-edge `... as foreach <name>(item in <collection>)` re-enters its
// body once per element, in order. The runtime advances an index (sharing
// rs.loopCounters under the foreach name) and exposes the current element
// via the `each.<name>` namespace ({{each.<name>.item|index|count|first|last}}).
type Foreach struct {
	Name           string
	Item           string // element binding identifier (informational)
	CollectionRaw  string // collection template source, e.g. "{{outputs.list.items}}"
	CollectionRefs []*Ref // pre-parsed refs resolved to a []any at runtime
	// Body is the set of node IDs on the foreach's cycle — the same shape
	// Loop.Body carries for a loop: each node that executes once per item
	// while the back-edge still has elements to deliver. Computed by
	// computeLoopBodies alongside the loop bodies (the foreach edge is the
	// same back-edge shape, keyed by ForeachName).
	Body map[string]bool
}

// ---------------------------------------------------------------------------
// Budget — execution limits
// ---------------------------------------------------------------------------

// Budget defines execution limits for a workflow.
type Budget struct {
	MaxParallelBranches int
	MaxDuration         string // e.g. "60m"
	MaxCostUSD          float64
	MaxTokens           int
	// WarnTokens is advisory-only: crossing it emits a budget_warning
	// (advisory) but never blocks execution. 0 = disabled.
	WarnTokens    int
	MaxIterations int
	// OnExceeded is what a reached cap does on the run's own flow: "" /
	// "fail" ends the run (checkpoint kept, resume after a raise),
	// "pause" parks it paused_operator at the cap until an operator
	// raises the budget. Any other value compiles to C311 and reads as
	// fail. Branch budget checks keep the fail semantics whatever the
	// policy: a branch cannot park a run its siblings are running. A
	// SUBBOT child running under the pause policy parks for itself and
	// its parent awaits it like any paused child (the human-gate
	// precedent) — the v1 contract: raising the child is the child run's
	// operator's act, and the parent's await has no bound of its own.
	OnExceeded string
	// CapImposed means an external authority sets at least one ceiling,
	// even when the declared budget already fits below it.
	CapImposed bool
	// Ceiling retains the tightest external limits, independently of the
	// declared caps. Exit grace and live raises never exceed these values.
	Ceiling BudgetCeiling
}

// BudgetCeiling holds resolved, absolute limits imposed outside the run.
// Zero means no ceiling on that axis. Duration is frozen at admission;
// a later run variable cannot change the authority's decision.
type BudgetCeiling struct {
	MaxCostUSD          float64
	MaxTokens           int
	MaxIterations       int
	MaxDuration         time.Duration
	MaxParallelBranches int
}

// ClampToCeiling records the tightest external ceiling and clamps the budget
// to it. A positive ceiling marks CapImposed even when no cap changes. Zero
// ceiling fields impose nothing; zero budget fields are unlimited and inherit
// the ceiling. The return value reports changed caps, for admission logging.
// Ceiling duration templates resolve only against the process environment.
func (b *Budget) ClampToCeiling(ceiling *Budget) bool {
	if b == nil || ceiling == nil {
		return false
	}
	before := *b
	c := &b.Ceiling
	c.MaxIterations = clampToCeiling(c.MaxIterations, ceiling.MaxIterations)
	c.MaxTokens = clampToCeiling(c.MaxTokens, ceiling.MaxTokens)
	c.MaxParallelBranches = clampToCeiling(c.MaxParallelBranches, ceiling.MaxParallelBranches)
	c.MaxCostUSD = clampToCeiling(c.MaxCostUSD, ceiling.MaxCostUSD)
	ceilingDuration := ExpandWithDefault(ceiling.MaxDuration, os.Getenv)
	if cd, err := time.ParseDuration(ceilingDuration); err == nil && cd > 0 {
		if c.MaxDuration <= 0 || cd < c.MaxDuration {
			c.MaxDuration = cd
		}
	}
	b.CapImposed = b.CapImposed || *c != (BudgetCeiling{})
	b.MaxIterations = clampToCeiling(b.MaxIterations, c.MaxIterations)
	b.MaxTokens = clampToCeiling(b.MaxTokens, c.MaxTokens)
	b.MaxParallelBranches = clampToCeiling(b.MaxParallelBranches, c.MaxParallelBranches)
	b.MaxCostUSD = clampToCeiling(b.MaxCostUSD, c.MaxCostUSD)
	if c.MaxDuration > 0 {
		expanded := ExpandEnvWithDefault(b.MaxDuration)
		vd, err := time.ParseDuration(expanded)
		if err != nil || vd <= 0 || vd > c.MaxDuration {
			b.MaxDuration = c.MaxDuration.String()
			if cd, err := time.ParseDuration(ceilingDuration); err == nil && cd == c.MaxDuration {
				b.MaxDuration = ceilingDuration
			}
		} else {
			// Freeze even an unchanged cap: a later variable expansion must
			// not escape the ceiling that judged it.
			b.MaxDuration = expanded
			before.MaxDuration = expanded
		}
	}
	before.CapImposed, before.Ceiling = b.CapImposed, b.Ceiling
	return *b != before
}

// clampToCeiling lowers v to max when max is a real ceiling (>0) and v either
// exceeds it or is unlimited (<=0). A zero ceiling means "no platform limit"
// and leaves v untouched. Shared by ClampToCeiling's int and float dimensions.
func clampToCeiling[T int | float64](v, max T) T {
	if max > 0 && (v <= 0 || v > max) {
		return max
	}
	return v
}

// ---------------------------------------------------------------------------
// Compaction — session compaction overrides
// ---------------------------------------------------------------------------

// Compaction overrides the default compaction behavior. Threshold is
// applied as a fraction of the model's context window (0 means inherit).
// PreserveRecent caps the number of recent messages kept verbatim
// (0 means inherit).
type Compaction struct {
	Threshold      float64 // 0 = inherit (env / 0.85 default)
	PreserveRecent int     // 0 = inherit (default 4)
}

// Memory opts a node into the iterion workspace memory tree at
// ~/.iterion/projects/<encoded-workdir>/memory/<Scope>/. The scope
// is a feature-bound subfolder (e.g. "session-continuity",
// "whats-next"). Autoload lists glob patterns relative to the
// scope whose content is mirrored into the system prompt at node
// start; default is the scope's INDEX.md only (keeps the LLM
// index-first, pulling richer files via memory_read on demand).
//
// PreCompactInject re-injects the autoload set before claw's
// heuristic compaction so its content survives summarisation.
type Memory struct {
	Enabled          bool
	Scope            string
	Autoload         []string
	Read             bool
	Write            bool
	PreCompactInject bool
	// ProjectRoot, when true, re-roots the scope under the run's
	// `RepoRoot` (the source-of-truth field stored on the run record)
	// instead of the per-run workDir. Lets a dispatcher-spawned bot
	// running in `<repo>/.iterion/dispatcher/workspaces/<id>` share a
	// scope (e.g. session-continuity memory) with a whats-next run
	// that lives at the repo root.
	ProjectRoot bool
	// Visibility selects the sharing axis (bot | project | cross_project
	// | user | org | global). Empty keeps the legacy per-bot/per-project
	// behaviour; when set, Scope is the space name and the runtime
	// resolves the tenant/user/project identity.
	Visibility string
}

// ---------------------------------------------------------------------------
// Cursors — prompt-engineering dials (IR side)
// ---------------------------------------------------------------------------

// CursorDef is the normalized IR form of a `cursor NAME:` declaration.
// Exactly one of Values / Bands is non-nil (validated by C085).
type CursorDef struct {
	Name        string
	Description string
	Values      []CursorValue // enum form: ordered, numeric invocations snap to position
	Bands       []CursorBandSpec
}

// CursorValue is one ordered entry of an enum cursor.
type CursorValue struct {
	Name   string
	Prompt string
}

// CursorBandSpec is one resolved entry of a numeric cursor: Lo..Hi
// (inclusive on both ends) → Prompt. Parsed from the AST band Range
// string ("0.0..0.33").
type CursorBandSpec struct {
	Lo     float64
	Hi     float64
	Prompt string
}

// CursorInvocation is the IR form of an agent/judge `cursors:` block.
// Settings preserves declaration order; resolution sorts by cursor
// name alphabetically before composing the prompt suffix so identical
// activations produce identical prompts (prompt-cache friendly).
// Fallback is one compiled route of a node's `fallbacks:` block: a
// complete alternative (backend + model + credential hint) the runtime
// tries when the preceding route fails.
//
// Every field may carry ${VAR} refs, resolved at run time.
type Fallback struct {
	Name     string
	Backend  string   // "" = the node's backend
	Model    string   // "" = the node's model
	Provider string   // "" = auto
	On       []string // failure categories that may route here; empty = the runtime default
	Metered  bool     // the author's acknowledgement that this route spends a metered credential
	Action   string   // "" = route; FallbackActionSkip = terminal degrade (zero-value output, loudly marked)
	When     string   // optional expr over vars gating the route ("" = always active), evaluated at dispatch
	// RunStage identifies this route's zero-based position in a launch-time
	// fallback chain. RunStageSet distinguishes stage zero from authored
	// routes; the compiler never sets either field.
	RunStage    int
	RunStageSet bool
	// Policy marks a route the ADAPTIVE-ROUTING policy computed
	// (ADR-121, a run-ladder stage): the usagecap preflight judges its
	// spend surfaces (an operator rescue stage stays excluded — the
	// policy's routes are the run's actual spend plan, not a rescue) and
	// the timeline can say "policy-selected". Runtime-only, like
	// RunStageSet: never authored in a .bot, never validated.
	Policy bool
	// CrossHarness carries the run's resolved cross-harness posture on
	// THIS stage (ADR-121 § Delivery 2): an active mode ("reuse" |
	// "restart") lifts the session-continuity refusal for this stage
	// only, and the dispatch marks the model_fallback event with it when
	// the crossing changes backend. Empty = off. Runtime-only, like
	// Policy.
	CrossHarness string
}

// FallbackActionSkip is the `action: skip` terminal route: instead of
// executing an alternative backend, the node completes with a zero-value
// output stamped `_skipped` / `_fallback_used` so a downstream
// deterministic gate can fail closed on the degraded result. The
// "continue and ignore" half of a peer-node unavailability policy — the
// "pause and retry" half is simply NOT declaring it (the failure stays a
// failure and the run-level usage-window retry parks the run).
const FallbackActionSkip = "skip"

type CursorInvocation struct {
	Enabled  bool
	Settings []CursorSetting
}

// CursorSetting is one `name: value` pair inside a `cursors:` block.
// Value is stored raw (may contain ${VAR}); resolution happens at
// runtime against the workflow's Cursors map.
type CursorSetting struct {
	Key   string
	Value string
}
