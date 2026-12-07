# GABS

GABS is a generic Game Agent Bridge Server. It starts configured local games,
tracks their lifecycle, connects to GABP-compatible game-side bridges, and
exposes a stable MCP surface for AI clients.

## What we never compromise on

### 1. Generic by default

GABS serves any game. Keep a specific game, bridge package, local setup, store
app ID, process name, or tool namespace out of runtime behavior, docs,
examples, tests, and skills. The one exception is a test that proves GABS
accepts arbitrary user-provided names. Use neutral examples: `factory`,
`adventure`, `ExampleGameBridge`, `GameName.exe`, `123456`.

In public surfaces, say `game-side bridge`, `GABP bridge`, `game integration`,
or `bridge integration`, whichever fits. Legacy game-package-extension wording
stays out.

### 2. Protocol signals over special cases

When a local bridge needs special treatment, ask what generic protocol signal
GABS should consume. Add metadata, tags, config, or a protocol capability, then
document the generic contract and add a regression test with neutral names.

### 3. A stable MCP surface

Public MCP tool names are strict-safe by default; dotted names are accepted as
compatibility aliases. Mirrored game tools go through `games_tool_names`,
`games_tool_detail`, and `games_call_tool`, so the public `tools/list` stays
steady.

## Terminology

GABS plays two roles:

- **MCP layer:** GABS is the MCP server for AI clients.
- **GABP layer:** the game-side bridge is the GABP server; GABS is the GABP
  client.

## Bridge runtime contract

The game-side bridge reads its connection data from environment variables
first:

- `GABP_SERVER_PORT`
- `GABP_TOKEN`
- `GABS_GAME_ID`
- `GABS_BRIDGE_PATH`, endpoint-cache/debug metadata only

`runtime.json` belongs to GABS ownership coordination. Game-side bridge code
ignores it.

## Attention gate

GABP v1.1 bridges may expose `attention/current` and `attention/ack`. While a
blocking attention item is open, GABS blocks normal game-bound calls until the
agent reviews and acknowledges it.

Bridges mark observation tools with generic tags in `tools/list`; GABS uses
those tags to let a tool bypass the gate. Bridge-specific diagnostic tool names
stay out of GABS. Recognized bypass tags: `attention-bypass`, `diagnostic`,
`diagnostics`, `health`, `lifecycle`, `observation`, `read-only`, `status`,
`telemetry`.

The name-based fallback is deliberately broad and generic: it looks only for
diagnostic/lifecycle tokens such as `status`, `logs`, `operation`, `health`,
`ping`, `ready`, and `idle`.

## Launch profiles work

`design/` is the binding, implementation-final spec for launch profiles
(issue #66): named launch contexts, declared launch inputs, lifecycle hooks,
hot config reload, and the runtime/liveness model behind them.

- Start at [design/README.md](design/README.md) and track state in
  [design/PROGRESS.md](design/PROGRESS.md). Its test-driven protocol (spec →
  failing tests → implementation → same-commit progress update) is mandatory.
- Rejected alternatives live in [design/12-rationale.md](design/12-rationale.md).
  Leave them rejected.
- Until a design section ships, `docs/` describes current released behavior.
  Update it alongside the code, not ahead of it.

## Verifying

- After Go changes, run `make verify`. It builds, runs the Go tests, and scans
  public docs for setup-specific names. Full logs go to `.logs/`.
- If startup or reconnect behavior changes, check `games_status` structured
  diagnostics and `nextActions`.
- If public docs or skills change, scan `README.md`, `docs/*`,
  `skills/gabs-mcp/SKILL.md`, `example-config.json`, and `AGENTS.md` for
  setup-specific names.

## Releases

Run `make verify` first. Publish GitHub releases with the **Release GABS
Binaries** workflow after **Tests** passes.

## Where code lives

- `cmd/gabs` - CLI entry point and game lifecycle commands.
- `cmd/mcptest` - manual MCP test client.
- `internal/mcp` - MCP server (stdio and HTTP), tool names, attention gate,
  GABP connector.
- `internal/gabp` - GABP client and attention protocol.
- `internal/mirror` - mirrors game-side tools onto the MCP surface.
- `internal/lifecycle` - start/stop/status state machine.
- `internal/process` - launching, liveness, runtime state, hooks, recovery.
- `internal/config` - game config, profiles, bridge config, locks, paths.
- `internal/launch` - launch resolution and static checks.
- `internal/steam` - Steam launch and readiness.
- `docs/` - user-facing docs for released behavior.
- `skills/gabs-mcp` - the agent skill shipped with GABS.
- `scripts/genericity-scan.sh` - the public-surface name scan behind
  `make verify`.
