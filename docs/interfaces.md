# Agent Runtime Interfaces

This project is an internal, host-neutral agent runtime. Host apps plug in through
small interfaces instead of forking the executor.

Agent ownership labels such as system/custom and workspace tenancy are
host-application concepts. Agent Runtime stores and executes the app-scoped
definition it receives; it does not choose or create product agents. See
[Agent Ownership and Execution Boundary](agent-ownership.md).

## Core Data Model

Package: `internal/agentcore`

- `Agent`: app-scoped reusable executor definition.
- `AgentRun`: durable execution primitive for all runtimes.
- `TargetRef`: generic host target `{ type, id, display?, metadata? }`.
- `AgentRunMessage`: ordered transcript entry.
- `AgentRunArtifact`: ordered run artifact.
- `AgentRunInteraction`: pending/resolved human input or approval request.
- `ToolCall`: persisted tool call audit record.
- `WorkspaceLease`: optional opaque lease for host-prepared execution workspaces.

Every durable record is partitioned by `app_id`.

Optional [long-term memory](memory.md) is provided separately through the public
`memory.Backend` interface. It supports retain, recall, and source-document
forget, with embedded SQLite and an upstream Hindsight reference backend. It
does not replace the run store or native execution checkpoints.

## Store

Package: `internal/agentcore`

```go
type Store interface {
  CreateAgent(ctx context.Context, agent *Agent) error
  GetAgent(ctx context.Context, appID, agentID string) (*Agent, error)
  ListAgents(ctx context.Context, appID string) ([]Agent, error)
  UpdateAgent(ctx context.Context, agent *Agent) error

  CreateRun(ctx context.Context, run *AgentRun) error
  GetRun(ctx context.Context, appID, runID string) (*AgentRun, error)
  ListRuns(ctx context.Context, appID string) ([]AgentRun, error)
  UpdateRun(ctx context.Context, run *AgentRun) error

  AppendMessage(ctx context.Context, message *AgentRunMessage) error
  ListMessages(ctx context.Context, appID, runID string) ([]AgentRunMessage, error)
  AppendArtifact(ctx context.Context, artifact *AgentRunArtifact) error
  ListArtifacts(ctx context.Context, appID, runID string) ([]AgentRunArtifact, error)
  AppendInteraction(ctx context.Context, interaction *AgentRunInteraction) error
  ListInteractions(ctx context.Context, appID, runID string) ([]AgentRunInteraction, error)
  UpdateInteraction(ctx context.Context, interaction *AgentRunInteraction) error
  AppendToolCall(ctx context.Context, call *ToolCall) error
  ListToolCalls(ctx context.Context, appID, runID string) ([]ToolCall, error)
}
```

Implementations:

- `store.NewMemory()` for tests/local dev.
- `store.OpenSQL(...)` for Postgres/sqlite via GORM.

The SQL store includes sanitization for PostgreSQL-hostile null
bytes and invalid JSON.

## Agent Registry API

Apps own agent selection. Agent Runtime stores and executes the selected agent
definition:

- `GET /v1/agents?app_id=...` lists app agents.
- `POST /v1/agents` creates an agent.
- `GET /v1/agents/{agent_id}?app_id=...` reads one agent.
- `PUT /v1/agents/{agent_id}?app_id=...` upserts an agent definition and is
  the preferred bootstrap/sync endpoint for host apps.

`POST /v1/runs` continues to require `agent_id`. Run-level `allowed_tools` can
narrow, but not expand, `Agent.AllowedTools`.

The optional `mcp_servers` field attaches app-selected remote MCP servers only
to that run. Each attachment may carry `skills`; those refs persist with the
attachment and resolve only for that run, so hosts can activate connector
guidance without mutating the saved agent. Required tools are checked against
the saved/run tool policy plus that run's authorized MCP aliases. See
[run-scoped MCP servers](run-scoped-mcp.md) for the wire contract, OAuth
ownership, credential lifecycle, SDK examples, and deployment controls.

Hosts can enforce terminal output contracts through `Agent.ExecutionConfig`:

```json
{"completion":{"required_tools":["publish_task_plan_doc"]}}
```

Before marking a run complete, the engine verifies that every named tool has a
successful recorded call. Paused runs are unaffected, so question and approval
interactions can continue before the terminal check.

## Host App Adapter

Go package: `internal/host`

```go
type AppAdapter interface {
  AppID() string
}

type TargetResolver interface {
  ResolveTarget(ctx context.Context, appID string, target agentcore.TargetRef) (*TargetContext, error)
}

type ToolRegistrar interface {
  RegisterTools(ctx context.Context, registry *tools.Registry) error
}
```

Register adapters through `host.AdapterRegistry`. An adapter can provide target
context, app-specific tools, or both. Unknown apps fall back to the configured
`TargetContextProvider`.

Non-Go apps should use the HTTP target-context adapter instead of importing Go:

```json
{
  "apps": [{
    "app_id": "host_app",
    "context_endpoint": "https://host.internal/agent-runtime/target-context",
    "context_token": "service-token"
  }]
}
```

Set this JSON directly in `AGENT_RUNTIME_APP_CONFIG`, or set
`AGENT_RUNTIME_APP_CONFIG=@/path/to/config.json`.

Target-context request:

```json
{
  "app_id": "host_app",
  "run_id": "run_123",
  "agent_id": "agent_123",
  "target": {"type": "article", "id": "article_123"},
  "trigger": {},
  "metadata": {}
}
```

Target-context response:

```json
{
  "target": {"type": "article", "id": "article_123"},
  "summary": "Current article context for the agent.",
  "data": {}
}
```

## Runtime Adapter

Package: `internal/runtime`

```go
type Adapter interface {
  Kind() string
  Execute(ctx *ExecutionContext) (*Result, error)
}
```

`ExecutionContext` provides the app, agent, run, target context, allowed tools,
optional workspace lease, artifact writer, interaction broker, and event sink.

Implemented adapters:

- `native_sdk`: in-process adapter. Without model configuration it errors
  unless `AGENT_RUNTIME_ALLOW_DETERMINISTIC_FALLBACK=true` is set. With
  `ANTHROPIC_API_KEY` or
  `AGENT_RUNTIME_NATIVE_EINO=true`, it uses the Eino-backed native execution
  loop with registered tools.
- `a2a`: delegates each turn to an external agent over the A2A v1.0 protocol.
  The host supplies the connection in `TargetContext.Data["a2a"]` every turn.
  See [external A2A agents](a2a-external-agents.md).

Native SDK Eino runs currently support Anthropic Claude and OpenAI-compatible
Responses models via Eino:

- `ANTHROPIC_API_KEY` enables the model path.
- `ANTHROPIC_BASE_URL` optionally overrides the Anthropic API base URL.
- `OPENAI_API_KEY` enables `provider: "openai"` agents through the OpenAI
  Responses API.
- `OPENAI_BASE_URL` optionally overrides the OpenAI Responses base URL, which
  defaults to `https://api.openai.com/v1`.
- `OPENROUTER_API_KEY` enables `provider: "openrouter"` or
  `provider: "openrouter_responses"` agents through the Responses-compatible
  path.
- `OPENROUTER_BASE_URL` defaults to `https://openrouter.ai/api/v1`.
- OpenRouter provider routing preferences can be supplied by the host through
  `Agent.ExecutionConfig` as
  `{"openrouter":{"provider":{"quantizations":["fp8","fp16","bf16","fp32"]}}}`.
  The native SDK adapter forwards this as OpenRouter's top-level `provider`
  request field.
- When the OpenRouter provider advertises `openrouter_max_price` in its
  controls, a host can set `metadata.openrouter_max_price` on a native
  OpenRouter run. Supply both `prompt` and `completion` as nonnegative
  numbers in USD per million tokens, for example
  `{"prompt":0.5,"completion":2}`. The runtime sends this as
  `provider.max_price` alongside any quantization preferences. These limits
  persist across resumed turns and delegated subtasks, including when a run
  explicitly clears model controls. Invalid or incomplete limits fail admission.
- `AGENT_RUNTIME_NATIVE_PROVIDER` defaults to `anthropic`.
- `AGENT_RUNTIME_NATIVE_MODEL` defaults by provider: `claude-opus-4-8` for
  Anthropic, `gpt-5.6-terra` for OpenAI, and `openai/gpt-5.6-terra` for
  OpenRouter.

The native execution loop is a host-neutral Eino tool loop:
it builds a system/user prompt from the agent, run, and target context; exposes
allowed `tools.Registry` definitions to the model; executes tool-call rounds up
to `MaxToolSteps`; runs non-mutating tool calls in parallel; emits assistant and
tool-call live events; appends durable `ToolCall` audit records; and aggregates
token usage, tool summaries, and provider continuation metadata into
`Result.OutputSummary`. For safety, OpenAI
Responses `previous_response_id` replay is not enabled by default because full
transcript replay avoids duplicate provider-owned function-call item IDs on
resumed/tool-followup turns.

For native in-process tools, `Definition.Mutating` is enforced before handler
execution. When the agent approval mode requires approval, the adapter creates a
pending `approval_request` interaction, records the attempted durable `ToolCall`
with `approval_required=true`, returns a tool result explaining the pause, and
stops the round with `WaitForApproval`.

Approval modes are additive and backward compatible: `never` starts immediately
and executes mutating tools without approval; `mutating_tools` starts immediately
but gates each mutating tool; `always` preserves the legacy initial run gate and
also gates mutating tools.

Native SDK also owns generic runtime tool contracts so hosts do not have to
re-register them in every tool pack. When present in `allowed_tools`, the model
sees `update_plan`, `request_user_input`, `request_approval`, and
`request_review_checkpoint` definitions. `update_plan` is non-pausing and writes
a `run_plan` inline artifact plus a `plan_updated` runtime event. Interaction
calls validate the v1 payloads, persist pending `AgentRunInteraction` rows,
write `human_input_request` or `human_approval_request` inline artifacts when an
artifact writer is available, append the normal durable `ToolCall` audit record,
and stop the current tool round with `AwaitingInput` or `WaitForApproval`. Legacy
`request_human_input` and `request_human_approval` names are canonicalized to
the newer tool names, and legacy human-input question payloads remain accepted.
Paused native runs persist `native_messages` in `OutputSummary`; on resume, the
native adapter replays that transcript and appends a user-side resume message
containing the human intent, freeform content, structured response payload, and
external actor ID when provided. Resume requests may include `interaction_id`
to resolve a specific pending interaction and a stable `resume_id` to make host
retries idempotent. `Idempotency-Key` and
`X-Agent-Runtime-Interaction-ID` headers are accepted as aliases. Older hosts
may omit both fields; the engine then resolves the latest pending interaction
and generates a resume correlation ID before restarting lightweight or durable
execution. Temporal workflows retain consumed resume IDs so a duplicate signal
cannot advance a later paused turn.

Authenticated hosts can set `message_provenance` to `human` or
`system_notification` on resume requests. Human provenance requires
`external_actor_id`; authentication completion remains a host event.
System notifications require `reply` intent, cannot carry an interaction ID or
response payload, and are rejected while an interaction is pending. Their
transcript message type is `system_notification`; native checkpoints retain
them as `host_event`, excluding them from human anchors during compaction.
Provenance is included in resume retry fingerprints and durable metadata.
Omitted provenance preserves legacy inference: actorless replies remain unknown.

Deploy the Runtime contract before hosts send the new field. Helpin sends
explicit notification provenance for Dock and support child-result delivery;
its temporary HTTP extension preserves the pinned Go SDK's request fields until
the SDK containing `message_provenance` is published and adopted. This contract
covers resuming an existing run; successor-run handoff assembly is separate.

Native model executions also persist normalized transcript rows. Each
execution writes an `assistant_turn` `AgentRunMessage` with normalized
`content_blocks` and `tool_invocations`; if the final assistant round hands off
to a tool such as `request_user_input` or `request_approval`, trailing
`tool_result` messages are persisted separately. Runtime adapters that persist
their own rich messages set `Result.MessagesPersisted` so the generic engine
does not append a duplicate plain assistant message.

Tool outputs remain fully persisted in messages/tool-call audit records, but
the model replay view is compacted before it reaches Eino. Large file/search/
command outputs are reduced to head/tail content with an omission marker, empty
tool outputs become explicit placeholders, bounded compaction exemptions are
honored, and orphaned tool-result messages are dropped during replay so
providers do not reject invalid tool transcripts.

## Skills

Package: `internal/skills`

`Agent.Skills` is active runtime input, not inert metadata. Before executing a
run, the engine merges the agent's skill refs with refs on its persisted
run-scoped MCP attachments, then resolves them through a `skills.Registry`,
canonicalizes the refs back onto the agent, validates runtime/tool
requirements, compiles model instructions, and passes the resolved skill
definitions and aggregate policy through `runtime.ExecutionContext`.

Skill refs can point at built-in packages by `key`, or workspace skills by
`skill_id`/`version_key` through the host-provided workspace lookup. For key-only
refs, built-ins win before active workspace skills. Duplicate resolved skills
are rejected so policy and instructions are deterministic.

The loader supports a package shape based on `SKILL.md` with YAML frontmatter
plus optional `agents/openai.yaml`. Definitions carry instructions,
human-facing interface metadata, required tools, supported runtimes, and policy.
Policy aggregation merges interaction contracts, collects required completion
interaction kinds, and treats `allow_implicit_invocation: false` as the
conservative winner.

Runtime adapters receive skill state in `ExecutionContext`:

- `SkillRefs`: canonical refs suitable for persistence.
- `SkillDefinitions`: resolved package/workspace definitions.
- `SkillInstructions`: concatenated model instructions.
- `SkillPolicy`: merged runtime policy and interaction contracts.

Native SDK appends `SkillInstructions` to the system prompt. Human input,
approvals, and review checkpoints use the native interaction tools.

Hosts may opt into split skill delivery without changing the public agent
schema by setting `runtime_skill_role` in a skill ref's existing `config`
object. `instruction` refs remain policy-active but are assumed to have already
been compiled into the host-provided system prompt. `available` refs are staged
for on-demand access through `find_skills` and `read_skill`. If no ref carries this marker, the
legacy behavior above is unchanged: every resolved skill is compiled and
staged for the runtime adapter.

Hosts that store behavior as a complete version-owned prompt do not need to
send instruction refs at all. They may place the independently versioned
interaction policy in `execution_config.runtime_policy`; Agent Runtime merges
that policy with any legacy skill-derived policy. This is additive—agents
without `runtime_policy` keep their existing behavior.

Agent Runtime embeds default system skill packages under
`internal/skills/system` and loads them through `skills.NewDefaultRegistry()`.
The `cmd/agent-runtime` API server and `cmd/agent-runtime-worker` Temporal
worker both install that default registry at startup, so built-in skill refs
such as `approval_protocol`, `code_builder`, `review_agent`, and
`dependency_auditor` resolve without host-specific registration.

The embedded catalog also carries preset bundles for `epic_planner`,
`task_planner`, `documentation_agent`, `code_builder`, and `review_agent`.
Native SDK execution applies phase-aware activation before tool
validation when `preset_key`/`preset` and `planning_stage`/`execution_stage`
are present in agent execution config, run metadata, or run trigger data. This
keeps inactive phase modules out of the prompt and prevents their required tools
from blocking the current phase.

App config can register a host-backed workspace skill lookup:

```json
{
  "apps": [{
    "app_id": "host_app",
    "skill_provider": {
      "transport": "http",
      "base_url": "https://host.internal/agent-runtime/skills",
      "package_base_url": "https://host.internal/agent-runtime/skill-packages",
      "token": "service-token"
    }
  }]
}
```

Host adapter tools are scoped by `app_id`. Runtime-owned tools remain global,
while provider tools registered by one app are not visible to another app and
cannot overwrite another app's handler. `GET /capabilities?app_id=...`
returns the effective tool catalog for that app.

The runtime calls:

- `POST {base_url}/by-id`
- `POST {base_url}/active-by-key`

Request body:

```json
{
  "app_id": "host_app",
  "agent_id": "agent_123",
  "run_id": "run_123",
  "target": {"type": "task", "id": "task_123"},
  "trigger": {},
  "metadata": {"workspace_id": "workspace_123"},
  "skill_id": "skill_123",
  "key": "workspace_skill"
}
```

`/by-id` requires `skill_id`; `/active-by-key` requires `key`. Hosts may return
`404`/`204` for no match, a direct `WorkspaceSkill` JSON object, or
`{"skill": {...}}`. The skill object mirrors workspace skill fields:
`id`, `key`, `version_key`, `title`, `description`, `source_kind`,
`instructions`, `required_tools`, `supported_runtimes`, `interface`, `policy`,
`package_object_key`, `package_file_name`, `package_checksum`, `package_size`,
and `is_archived`.

If `package_base_url` is configured, workspace/imported skill archives are
loaded with:

- `GET {package_base_url}/objects/{url_path_escaped_package_object_key}`

When a run has a workspace lease, Agent Runtime stages resolved skills under
`{workspace_lease.root_path}/.agent-runtime/skills`. Built-ins are copied from
the embedded package tree, workspace/imported skills are extracted from their
stored zip archive, Markdown tool aliases are rewritten to runtime MCP tool
names, and a `runtime_skill_manifest` artifact records the staged root and
canonical skill refs. Runtime adapters receive the path as
`ExecutionContext.StagedSkillRoot`. With split delivery, only available skills
are staged for on-demand reads; behavior instructions stay in the system prompt.

Durable tool-call history is available at:

- `GET /v1/runs/{run_id}/tool-calls?app_id=...`

## Model-facing tool schemas

The Native Eino adapter passes JSON Schema through its full-schema interface.
Nested `anyOf`/`oneOf` alternatives, required fields, bounds, and
`additionalProperties` must survive this boundary. Do not rebuild schemas with
Eino's simplified `ParameterInfo`, which cannot express these constraints.
Provider request tests cover nested operation contracts on Anthropic, OpenAI,
and OpenRouter.

Deploy this runtime change before hosts publish operation unions such as
Helpin's `edit_document.operations.items`. Older Native adapters discard those
alternatives. Host validation remains authoritative for mutations; tool schemas
guide model calls but do not replace server-side validation.

## Explicit turn answers

For runs using `completion_mode: "explicit"`, `finish_turn.summary` is the
canonical user-facing answer. Native publishes it as a separate
ordinary assistant message with `message_type: "assistant_final"`, even when the provider also emits a preamble.
The tool schema remains `outcome`, `summary`, and optional `blocker`; models
should write the answer once in `summary`.

The runtime persists the answer and emits `assistant_message_completed` with
its stable `message_id` before the engine emits `run.paused` or `run.completed`.
The completed event also carries `message_type: "assistant_final"`. Hosts use
this explicit type to keep replayed progress or trailing tool metadata from
replacing the answer. The message content and text blocks contain the same full answer. Replay uses
the same ID; a new user turn receives a distinct ID. Hosts render the ordinary
assistant message and may continue hiding the runtime control tool itself.
Storage failure prevents successful turn settlement. Hosts recover missed live
events through the existing message-list reconciliation path.

Every event for an explicit turn carries `turn_id`, `completion_mode: "explicit"`,
`turn_started_at`, `turn_protocol_version: 1`, and `runtime_revision` (or
`"unknown"` for builds without VCS metadata). The turn ID is stable across worker
retries and changes for each accepted resume, including structured interaction
replies. Ordinary provider output is `assistant_progress`; message completion
alone never means turn completion. The canonical final event also carries
`answer_completed_at`, taken from its stored row.

Host snapshots retain additive `turn_state` fields: `turn_id`, `phase`,
`started_at`, optional `completed_at`, and `answer_message_id`. Phases are
`working`, `answered`, `waiting`, `missing_answer`, `failed`, and `cancelled`.
`answered` is monotonic within a turn; cleanup and late progress cannot undo it.
An older turn's events cannot change a newer turn's presentation or lifecycle.
A final answer must be present in the live transcript or durable history before
visible work ends. Metadata alone triggers message recovery. A settled explicit
turn without an answer shows a delivery error, never a successful preamble.

Answer delivery and run cleanup are separate: hosts show the final answer and
freeze work duration immediately, while Stop/Send controls continue to follow
the actual run status. New turns use their persisted start time, including after
reload or an interaction reply, rather than the original run creation time.
Runtime and host logs correlate turn/message IDs, answer byte counts and hashes,
event sequences, and build revision without logging answer contents.

Roll out runtime first, then the host projector and frontend. The fields are
additive and require no database migration. Legacy history may infer a final
row only in settled intervals without explicit progress/final markers.


Completion validation checks the explicit tool contract, not words or
punctuation in the answer. Semantic correctness remains the model's
responsibility; there is no additional model-based answer reviewer.

## Live Event Streaming

Runtime adapters emit host-neutral live events through `engine.EventSink`.
Without additional configuration the runtime uses `SlogEventSink`, so live
events are logged and durable state remains available through the HTTP list
endpoints for messages, artifacts, interactions, and tool calls.

For backend-facing streaming, enable the NATS JetStream sink:

```bash
AGENT_RUNTIME_EVENT_SINK=nats
AGENT_RUNTIME_NATS_URL=nats://localhost:4222
```

The NATS sink publishes a generic runtime event envelope:

```json
{
  "event_id": "uuid",
  "sent_at": "2026-06-23T00:00:00Z",
  "sequence_no": 1,
  "app_id": "host_app",
  "run_id": "run_123",
  "host_run_id": "helpin_run_123",
  "type": "assistant_message_delta",
  "data": {"text": "hello"}
}
```

API and Temporal worker processes also persist non-delta event envelopes in
`agent_run_events`. `GET /runs/{run_id}/events/history` returns that ordered
timeline. The SSE endpoint replays persisted history, polls the shared store for
worker events, and uses a live NATS bridge for token/reasoning deltas when NATS
is configured. High-volume `*_delta` events are not stored permanently.

Hosts can pass `host_run_id` in `StartRunRequest` when they need to preserve an
application-owned run identifier. The runtime keeps its own `run_id` as the
primary identifier and echoes `host_run_id` on stored runs, NATS events, SSE
events, and event `data` payloads. `POST /v1/runs/{run_id}/cancel` accepts
either identifier so a host can still cancel a run if it did not persist the
runtime-owned ID after a successful start.

Runs emit `usage.checkpoint` when token usage is available before terminal
state. Usage payloads are cumulative per-run gauges, not deltas; consumers
should compare the latest value against the last observed value if they need
incremental metering. Checkpoint and terminal payloads include
`usage_semantic: "cumulative"` when usage is present. Terminal `run.completed`,
`run.failed`, and `run.cancelled` events also include a `usage` object when
`OutputSummary` contains token usage. Hosts that enforce budgets should
subscribe to checkpoints and call cancel when the cumulative total crosses the
host credit line.

Default stream and subject configuration:

- stream: `AGENT_RUNTIME_EVENTS`
- stream subjects: `agent-runtime.events.>`
- publish subject:
  `agent-runtime.events.{app_id}.{run_id}.{event_type}`

Override with:

```bash
AGENT_RUNTIME_NATS_STREAM=AGENT_RUNTIME_EVENTS
AGENT_RUNTIME_NATS_STREAM_SUBJECTS=agent-runtime.events.>
AGENT_RUNTIME_NATS_SUBJECT_TEMPLATE=agent-runtime.events.{app_id}.{run_id}.{event_type}
AGENT_RUNTIME_NATS_CLIENT_NAME=agent-runtime
AGENT_RUNTIME_NATS_ENSURE_STREAM=true
```

`AGENT_RUNTIME_EVENT_SINK=log,nats` emits both logs and NATS events.
`AGENT_RUNTIME_EVENT_SINK=none` disables the global event sinks; explicitly
configured per-app callbacks remain active. NATS is intended for
agent-runtime-to-app-backend streaming; app backends should enforce user and
workspace authorization before forwarding events to browsers over their own
WebSocket/SSE/polling layer.

Host applications can also request filtered HTTP delivery in
`AGENT_RUNTIME_APP_CONFIG`:

```yaml
apps:
  - app_id: usermaven
    event_callbacks:
      - url: http://usermaven-server-svc.default.svc.cluster.local/agent-runtime/events
        token_env: USERMAVEN_INTERNAL_API_SECRET
        event_types: [run.completed, run.failed, run.cancelled, run.paused]
  - app_id: helpin
```

The runtime selects callbacks by the event envelope's `app_id`; the `helpin`
entry above receives no HTTP callbacks. An empty or omitted `event_types` list
matches all event types for that app. App callbacks operate alongside global
log/NATS sinks and use separate credentials per destination. Delivery is at
least once, so receivers must be idempotent.

The older `AGENT_RUNTIME_EVENT_SINK=...,callback` configuration remains a
single global destination and receives events from every app. It is retained
for single-app deployment compatibility; shared deployments should use the
per-app configuration instead.

## Repository Workspaces

Package: `internal/workspace`

Writable repository execution is opt-in. Ordinary targets continue to use target
context and MCP tools only.

Agents opt in with execution config:

```json
{
  "workspace": {
    "mode": "host_prepared"
  }
}
```

Use `mode: "host_prepared"` only when the prepared directory is readable by the
runtime worker. In Kubernetes deployments without a shared volume, use
`mode: "repository"` and let the runtime clone locally from a host-supplied
repository spec.

App config registers a workspace provider. `transport: "http"` keeps workspace
preparation in the host:

```json
{
  "apps": [{
    "app_id": "host_app",
    "context_endpoint": "https://host.internal/agent-runtime/target-context",
    "context_token": "service-token",
    "workspace_provider": {
      "transport": "http",
      "base_url": "https://host.internal/agent-runtime/workspaces",
      "token": "service-token"
    }
  }]
}
```

The runtime calls:

- `POST {base_url}/prepare`
- `POST {base_url}/finalize`
- `POST {base_url}/cleanup`

Prepare returns:

```json
{
  "id": "lease_123",
  "provider": "host",
  "root_path": "/var/lib/agent-runtime-workspaces/run_123/repo",
  "cleanup_policy": "on_terminal",
  "metadata": {}
}
```

Cleanup policies are `always`, `on_terminal`, and `manual`. Leases must not
contain secrets.

Use `transport: "repository"` when the host should only return a repository
spec and Agent Runtime should own clone/checkout/Git identity/finalize:

```json
{
  "apps": [{
    "app_id": "host_app",
    "workspace_provider": {
      "transport": "repository",
      "base_url": "https://host.internal/agent-runtime/workspaces",
      "token": "service-token",
      "root_dir": "/var/lib/agent-runtime-workspaces"
    }
  }]
}
```

In that mode the host implements `POST {base_url}/repository-spec` and returns
`clone_url`, optional auth, `base_branch`, `work_branch`, commit identity,
finalize policy, and metadata. Agent Runtime stores only a redacted copy of the
spec on the lease. Supported repository finalization policies are `none`,
`local_commit`, and `push_branch`. Pull request creation remains host-owned:
use `push_branch`, then create or reconcile the PR from the host terminal-event
finalizer.

## Durable Execution

Package: `internal/engine`

```go
type DurableExecutor interface {
  StartRun(ctx context.Context, run *agentcore.AgentRun) error
  CancelRun(ctx context.Context, run *agentcore.AgentRun) error
  ResumeRun(ctx context.Context, run *agentcore.AgentRun, payload ResumePayload) error
}
```

Package `internal/durable` implements this with Temporal:

- `AgentRunWorkflow`
- `AgentRunActivities`
- `RegisterAgentRunWorker`
- `RunEngine`

The API process reconciles durable runs every 30 seconds. Queued rows older
than 30 seconds are idempotently started by workflow ID, repairing the window
where the database commit succeeded but `ExecuteWorkflow` failed. Stale
`running` or `paused` rows are compared with Temporal; if the workflow is
missing or already closed, the database run is failed with an explicit
consistency error. Failure-state persistence is itself retried by Temporal.

Native records every transcript/checkpoint regardless of whether automatic
context compaction is enabled. Ambiguous interrupted mutation outcomes stop for
review; they are never blindly replayed. `execution_config.reasoning_effort`
configures OpenAI/OpenRouter Responses requests; `service_tier` applies to OpenAI
(`fast` maps to `priority`, `standard` to `default`).

Effective shell or workspace-write permission routes a durable run to
`agent-native-coding`. Only workers explicitly started with `--coding` poll that
queue. Support workers also enforce the tool-policy boundary during execution.
The default image cannot enable coding. Admission rejects coding runs when
Temporal reports no coding poller. See [cutover](native-cutover.md).

Use `execution_mode=lightweight` for in-process execution and
`execution_mode=durable` for Temporal-backed runs.

`GET /runs/{run_id}/execution` returns sanitized Temporal workflow ID, run ID,
task queue, state, timestamps, history length/size, and transition count for
operator drill-down. `GET /runs/search` provides app-scoped status/search
filtering with bounded limit/offset pagination.

## Tools And MCP

Package: `internal/tools`

```go
type Handler func(ctx context.Context, callCtx CallContext, input json.RawMessage) (json.RawMessage, error)
```

Tools are registered with `tools.Registry`. Agents whitelist tools through
`Agent.AllowedTools`; individual runs can further narrow that set with
`StartRunRequest.AllowedTools`.

`tools.NewRegistry()` includes host-neutral workspace tools backed by the run's
`WorkspaceLease.RootPath`: `read_files`, `repository_search`, `read_symbol`,
`trace_symbol`, `list_directory`, `list_symbols`,
`write_file`, `edit_file`, `apply_patch`, `run_command`, `list_commits`,
`create_branch`, and `commit_and_push`. Mutating file tools preserve
read-before-write and stale-file checks; `apply_patch` uses a structured
`*** Begin Patch` grammar and unique-context matching. `run_command`
rejects shell operators, runs only allowlisted programs in the workspace root,
caps output, and uses a bounded timeout. Local git tools preserve
bounded `git log` output and stale `index.lock` recovery; provider-specific PR
creation remains a host integration. `write_file`, `edit_file`, `apply_patch`,
`run_command`, `create_branch`, and `commit_and_push` are marked
`Definition.Mutating` so native and MCP paths route through the same approval
gate when the agent approval mode requires it.

`repository_search` accepts up to five context lines on each side of a match.
Larger requests return results with `requested_context_lines` and
`applied_context_lines`. Use `max_results` or its alias `limit` to cap the result
count. Conflicting limits return an error. Use `file_type: "vue"` to restrict
searches to Vue files, including on hosts with older ripgrep versions.
For a missing search or directory path, the runtime reports the nearest existing
directory and up to three nearby entries in the selected checkout. An unknown
repository selector returns the available checkout names.

Set `read_files.repository` to read every file from one checkout. For a batch
spanning checkouts, omit the shared selector and set `files[].repository` on
each entry. Conflicting shared and per-file checkouts return an error.

Workspace file reads stream regular files and return numbered, 1-indexed lines
under line, total-output, and per-line ceilings. A `read_files` call shares an
approximately 2,100-character content budget across its one to four requested
files; a single-file call therefore retains the full read capacity. Partial
results provide exact `next_start_line` and `continuation_reason` fields, and
the rendered note uses the canonical `start_line` continuation. Empty files
and starts beyond EOF return explicit recovery-oriented notes. Workspace reads
use traversal-resistant root handles: links that remain inside the workspace may be read, while links that
escape it and non-regular files are refused before content is consumed. Full
replacement and deletion require either a stable raw scan from line 1 or
accumulated coverage of every line, plus a current matching content
fingerprint. Later partial reads do not erase stronger observations. Targeted
`edit_file`/`apply_patch` operations may follow a partial read because their
exact unique context is applied to the current on-disk content. Read ledger
updates are committed only after a complete tool result succeeds, are scoped to
`app_id/run_id`, and are removed when a run terminates.

`list_symbols` and `read_symbol` resolve declarations with a CGO-free
tree-sitter runtime, so a symbol carries an exact start and end line rather than
just the line it begins on. `read_symbol` takes a declaration name, resolves its
range, and returns it through the same bounded-window reader as a single-file
`read_files` request: identical line, output, and per-line ceilings, the same
`start_line` continuation when a declaration exceeds the per-call cap, and the same read
ledger entry, so a later `edit_file` or `apply_patch` is accepted. By default it
also returns the comment block immediately above the declaration; set
`include_docstring` to `false` to omit it. Supported extensions are `.go`,
`.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`, `.cjs`, `.py`, `.pyi`, `.rs`, and `.java`;
grammars are selected by the `GRAMMAR_TAGS` build argument in the Dockerfile.
For other text formats, `list_symbols` uses its line-oriented outline where
available or returns a numbered excerpt of up to 20 lines. With an explicit
path, `read_symbol` searches text files up to the 2 MiB symbol-read limit and
returns up to ten numbered lines containing the literal name. The result labels
these as text matches. Use `read_files` to inspect a matching range. Declarations local to a function body are excluded from the
outline, matching the previous behaviour of the column-anchored scan.

`read_symbol` and `trace_symbol` answer cross-file questions
without an index. Each runs two ripgrep passes — a literal word search, then a
declaration- or call-shaped pattern over only the files that survived — and
parses just the remaining candidates, concurrently. Narrowing rather than
indexing is deliberate: workspace leases are ephemeral, so a whole-repository
parse would run on the first symbol call of every run, and it measured ~15s and
~1GB of heap on a 3000-file repository against ~250-600ms for the narrowed path.
Candidate files, parsed files, and reported results are each capped, and any cap
that binds is stated in the output rather than silently truncating.

Call-graph resolution is lexical, not type-aware: `trace_symbol` reports call
sites that share a name, including JSX element usage for React components, and
says so in its output. Callee tracing lists what a single declaration calls,
collapsing repeated calls to the same name with a count.

When `execution_config.workspace.access` is `read_only`, `run_command` is
further restricted to inspection-only programs and Git subcommands; arbitrary
interpreters, file operations, mutating Git commands, and diff output files are
rejected.

The default registry also includes host-neutral web tools. `fetch_url` and
`crawl_url` are registered by default with public HTTP(S) host validation and
private/local IP rejection. `web_search` is registered when `TINYFISH_API_KEY`,
`EXA_API_KEY`, or `BRAVE_SEARCH_API_KEY`/`BRAVE_API_KEY` is configured. Agents
still must include this name in `AllowedTools`, and each run can further narrow
exposure with run-level `allowed_tools`. The allowlist is permission policy, not
credential storage: a durable native-SDK run needs the selected provider key in
the worker process.

Provider selection is deterministic. TinyFish is preferred for compatible fast
searches and supports location, included/excluded domains, freshness, and
calendar publication-date bounds (`YYYY-MM-DD`). Filters do not require deep
mode. Explicit publication-date bounds take precedence over relative freshness;
if both are supplied, the runtime ignores freshness after validating the input.
Exa is the first
fallback and is selected directly for deep mode, precise publication timestamps,
crawl-date filters, categories, extraction, and synthesized output. These features
require an Exa key; the tool description states when Exa is unavailable. Brave
remains the final fallback for compatible fast searches. Provider failures never downgrade to a
provider that cannot preserve the requested semantics. TinyFish rate limits
honor `Retry-After` with a bounded process-local cooldown before Exa fallback;
removing `TINYFISH_API_KEY` and restarting API and worker processes restores the
previous Exa-to-Brave path.


Host product tools use the same app-scoped registry but are discovered and
executed exclusively through configured MCP providers. The host owns command
resolution and authorization behind its provider `/call` endpoint; Agent
Runtime owns model projection, allowlist enforcement, and approval gating.

Direct `start_agent_run` calls and every direct `start_agent_plan` step require
an explicit target object. Entity targets such as tasks and repositories require
their durable ID; `type: "workspace"` derives the workspace ID from trusted run
context. The legacy approval-only form remains valid because the host resolves
its already-approved launch action by `approval_interaction_id`.

Package: `internal/mcp`

```go
type ToolProvider interface {
  ListTools(ctx context.Context) ([]Tool, error)
  CallTool(ctx context.Context, name string, input json.RawMessage, meta tools.CommandExecutionContext) (*CallResult, error)
}
```

Use `mcp.RegisterProviderTools` to expose external MCP tools inside the runtime.
Use `mcp.Gateway` or `cmd/agent-runtime-mcp-bridge` to expose runtime tools to
MCP clients.

For simple HTTP providers, agent-runtime sends `POST {url}/call` with trusted
run metadata:

```json
{
  "tool_name": "search_articles",
  "input": {"query": "pricing"},
  "meta": {
    "app_id": "host_app",
    "run_id": "run_123",
    "agent_id": "agent_123",
    "external_actor_id": "user_123",
    "workspace_id": "workspace_123",
    "target_type": "workspace",
    "target_id": "workspace_123"
  }
}
```

This simple HTTP provider contract is for trusted backend adapters registered in
agent-runtime app config. It is not the public authorization shape for an
external MCP server. Public HTTP MCP servers should follow the MCP authorization
specification: validate `Authorization: Bearer <access-token>` on every request,
bind tokens to the MCP server resource/audience, use scopes for client
capability, apply application RBAC server-side, and avoid token passthrough.

References:

- <https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization>
- <https://modelcontextprotocol.io/docs/tutorials/security/security_best_practices>

Configured backend MCP providers:

```json
{
  "apps": [{
    "app_id": "host_app",
    "mcp_providers": [{
      "name": "content",
      "transport": "http",
      "url": "https://host.internal/agent-runtime/mcp/content",
      "token": "service-token",
      "tool_prefix": "content",
	  "tool_namespace": "provider",
	  "refresh_interval": "30s",
	  "startup_policy": "required",
      "allowed_tools": ["search_articles", "read_article"]
    }]
  }]
}
```

Supported transports are `http` for SDK/FastAPI providers, `streamable_http`
for JSON-RPC MCP servers, and `stdio` for command-backed MCP servers. If
`transport` is omitted, `http` is used.

`GET /healthz` reports process liveness only. `GET /readyz` reports whether
configured providers have a valid catalog. Temporal workers expose the same
endpoints on port `8091` (or
`AGENT_RUNTIME_WORKER_HEALTH_ADDR`), stay unready while required discovery is
recovering, and do not poll queues until ready. Provider degradation must never
affect `/healthz`.

## HTTP API

Base command: `cmd/agent-runtime`

Primary versioned routes are documented in `docs/openapi.yaml`.

Use `/v1/...` for new clients. `/internal/...` remains as the legacy alias for
the current service and is protected by the same service-token middleware.

`AGENT_RUNTIME_SERVICE_TOKEN` is required for bearer auth on `/v1` routes,
legacy `/internal` aliases, and internal tool gateway endpoints. The API fails
closed at startup when the token is absent unless
`AGENT_RUNTIME_ALLOW_ANONYMOUS=true` is explicitly set for isolated local
development.

## Python SDK

Repository: `github.com/helpin-ai/agent-runtime-python`

```python
from agent_runtime import AgentRuntimeClient

client = AgentRuntimeClient(
    base_url="https://agent-runtime.internal",
    app_id="host_app",
    service_token="service-token",
)

runs = client.list_runs()
```

The Python SDK also exposes `get_agent`, `update_agent`, and `upsert_agent` for
app-owned agent registry bootstrap. Current observability helpers include
`get_capabilities`, `get_app_health`, `search_runs`, `list_run_events`,
`get_run_execution`, and the live `iter_run_events` SSE iterator. Resume
requests accept `resume_id` and `interaction_id` for retry-safe interaction
resolution.

For FastAPI target-context adapters:

```python
from agent_runtime import create_fastapi_target_context_router

app.include_router(create_fastapi_target_context_router(resolve_context, token="service-token"))
```

Python hosts can receive per-app callbacks with
`create_fastapi_event_callback_router`. NATS/JetStream consumers can install
the optional `agent-runtime[nats]` extra and use `NATSConsumer` with the same
stream, subject, acknowledgement, and retry conventions as the Go SDK.

## React Package

Package: `packages/react`

Exports:

- `createAgentRuntimeClient`
- `useAgentRun`
- `AgentRunPanel`
- `AgentRunView`
- status helpers for run display logic

Host apps should proxy agent-runtime requests through their own backend for user
auth, or inject a service token only in trusted internal UI surfaces.
