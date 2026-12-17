# Tool design: semantic operations and optional prompts

Status: implemented on `more-tools`, 2026-12-14. This decision extends
[ADR 002](adr-002-stateless-exapp.md); it does not replace the authentication,
statelessness or administrator policy model.

## Decision

Expose domain-prefixed tools for distinct user intentions and effects: for example,
draft, send, move and delete are separate operations. Use a typed update object for
coherent state assignments such as message flags or task fields. Do not expose a
generic `nextcloud_execute`, unrestricted HTTP tool or action dispatcher mixing
reads, sends and deletion. Every selectable operation remains a separate admin
choice and advertises meaningful read-only, destructive and idempotent hints.

This is a product/API boundary rather than a rule that every HTTP endpoint needs
one tool. A tool may combine several requests to complete one useful action, such
as reading a message's reply context before saving a reply draft. Its description
and API coverage must disclose the complete effects. Enabling that tool grants its
documented operation; it need not also require every lower-level tool that happens
to share an implementation helper. Each upstream request still checks the original
tool's grant. A composite draft operation cannot invoke a separate send effect.

The [MCP tools specification][mcp-tools] defines tool discovery, typed inputs,
structured outputs and per-tool annotations. [Anthropic's tool-design guidance][anthropic]
recommends useful task-oriented tools and reducing irrelevant context rather than
wrapping every endpoint. These are compatible: combine steps with one intention,
but preserve distinct authorization/effect boundaries.

## Why not one action enum for a whole app?

A generic Mail tool with `action=read|draft|send|delete` would make the admin switch,
annotations, required inputs and retry semantics ambiguous. It also exposes a large
schema with many invalid input combinations. Separate tool names let administrators
enable draft creation while keeping sending unavailable, and let clients distinguish
read-only calls from destructive or externally visible actions.

Enums remain useful within one action: a task status, a recipient type, or a flag
value does not require separate endpoint wrappers. State-setting booleans are
preferable to toggles: `seen=false` has a stable repeated meaning, while “toggle
seen” depends on prior state. ETag preconditions are independent of approval and
idempotence. A deletion can be idempotent in effect without being read-only, and a
new draft can be non-idempotent even though it sends no email.

There is no hard MCP limit of 20 tools. OpenAI's [function-calling guidance][openai-tools]
recommends keeping the initially loaded set small and discusses practical tool
selection. This server exposes the administrator's selected catalog, retains
predictable domain names, and supports pagination through its SDK. Clients may
apply deferred discovery/tool search. A numeric target should not force unrelated
effects under one broad permission. A future client evaluation can measure tool
selection accuracy before introducing additional task-oriented composites.

## Real authorization, not a model approval flag

The previous `human_has_given_approval=true` input was removed from write schemas.
A value produced by the caller/model cannot establish independent human consent.
The server's actual checks are the authenticated client/user, the admin's exact
per-tool setting and Nextcloud's access controls. MCP annotations are
[descriptive hints, not enforcement][annotations]. Clients implement their own
user-facing confirmation/consent policies. No prompt, output text or boolean
argument bypasses server policy.

Tools remain disabled by default; missing/new keys deny access. Existing tool
names and the OAuth client key are retained. Native settings forms group tools by domain; one AppConfig key per operation replaces the old combined list. Upgraders from that list must reselect permissions. Every registered tool is selectable; there is no independent verification gate
that can override an administrator grant. The routes documented in
[api-coverage.md](api-coverage.md) have source and fixture review; this is not a
claim that live writes were performed.

## Optional workflow prompts

MCP [prompts][mcp-prompts] are user-selected templates. They are a convenience
layer: all underlying functionality works with direct tools. `prompts/get` returns
one text message without loading a domain tool session, reading domain data or
executing a tool action. Its authorization checks may refresh administrator
settings through AppAPI. It neither creates nor sends anything. A client/model
may subsequently choose tools under its normal execution policy.

| Prompt | Required enabled tools | Resulting workflow |
|---|---|---|
| `inbox_review` | `mail_list_accounts`, `mail_list_mailboxes`, `mail_list_messages`, `mail_get_message` | Review a bounded inbox set and propose next actions; optional focus argument. |
| `reply_draft` | `mail_get_message`, `mail_reply_draft` | Read a chosen message and prepare a reply draft from user instructions. Sending is separate. |
| `plan_day` | `calendar_list`, `calendar_list_occurrences`, `tasks_list_lists`, `tasks_list` | Combine occurrences and open tasks for a supplied local date/time zone into a proposed plan. |

Discovery includes a prompt only when all referenced tools are enabled.
`prompts/get` rechecks those grants and the current client allowlist, including
when a client cached an old prompt. Arguments are bounded and checked, including
date/time-zone and message-ID structure. The server advertises no list-change
subscription on its stateless transport; refresh prompt/tool lists after settings
changes.

[Claude Code documents MCP prompts as commands][claude-prompts], and the
[OpenAI Agents SDK documents prompt listing/retrieval][agents-prompts]. Arbitrary
Nextcloud MCP prompt discovery and UI exposure in ChatGPT have **not** been
verified. The feature does not depend on a particular ChatGPT prompt interface;
clients without prompt support can call the same tools directly. The SDK's existing
wire protocol support is retained; reading newer draft design guidance does not
silently migrate this server to a draft protocol.

## Verification

Schema resolution and default-off policy are tested across the catalog. Runtime
tests cover stale discovery, disabled tool calls, client removal and revocation
between upstream requests. Prompt tests cover passive generation, arguments,
discovery prerequisites and cached prompt revocation. Module fixtures assert native
HTTP methods/routes, bounded outputs, preconditions and documented error cases.
See [API coverage](api-coverage.md) and [verification notes](verification.md) for the
boundary between fixture evidence and deployment acceptance.

[mcp-tools]: https://modelcontextprotocol.io/specification/draft/server/tools
[mcp-prompts]: https://modelcontextprotocol.io/specification/draft/server/prompts
[anthropic]: https://www.anthropic.com/research/writing-tools-for-agents
[openai-tools]: https://developers.openai.com/api/docs/guides/function-calling#best-practices-for-defining-functions
[annotations]: https://blog.modelcontextprotocol.io/posts/2026-03-16-tool-annotations/
[claude-prompts]: https://code.claude.com/docs/en/mcp#use-mcp-prompts-as-commands
[agents-prompts]: https://openai.github.io/openai-agents-python/mcp/#prompts

### Client-safe tool errors

Tool failures retain their stable error-code prefix in MCP text content (for example, `invalid_argument: A task cannot be its own parent.`). Domain handlers may attach fixed, developer-authored explanations via `nextcloud.WithMessage`; other failures receive a static explanation for their error code. Raw upstream errors, request values and identifiers are not exposed as diagnostics or included in logs.
