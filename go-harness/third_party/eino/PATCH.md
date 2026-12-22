# Eino 0.10 and the local BatchTools patch

## Source

DeerFlow pins [CloudWeGo Eino at 221b8559](https://github.com/cloudwego/eino/tree/221b8559e1e0cb33ec789801f18462083d15fd80)
from `alpha/10`. The application uses a local module replacement in
[go.mod](../../go.mod). The branch name is informational. Builds use the
checked-in source.

| Item | Value |
| --- | --- |
| Git commit | `221b8559e1e0cb33ec789801f18462083d15fd80` |
| Upstream tree | `979f7d0b512827c2e5e44347a7512987a94b1e29` |
| Go pseudo-version | `v0.10.0-alpha.29.0.20261208112232-221b8559e1e0` |
| Upstream module sum | `h1:DOx9rAeY+99GLycGwq71qP3O77UyJdrOz6ObMrOSnvw=` |
| License | [Apache-2.0](LICENSE) |

Go derives the pseudo-version from the reachable tag in this commit's
ancestry. The commit and tree identify the source even though the previous
dependency had the higher tag number `alpha.35`. The module sum describes the
unmodified upstream module. The source import omits `.github/`, `.trae/`
and `llms.txt`. Local additions are this file and
[compose/batch_tools_test.go](compose/batch_tools_test.go).

## Runtime changes

Only two source files differ from that commit. Together they implement one
optional MCP discovery hook.

| File | Upstream SHA-256 with LF line endings | Change |
| --- | --- | --- |
| [compose/tool_node.go](compose/tool_node.go) | `f645382666c645cbc17d885e18d6999b611c81b72ec1d474ec8db8ee9642d735` | Add `ToolsNodeConfig.BatchTools` and the per-message resolver. |
| [adk/chatmodel.go](adk/chatmodel.go) | `ac939ac44f3e6e1a5199a0f6172779751b4c2db95c1d55bcd1db768c6f2a132f` | Keep the ReAct graph when only dynamically bound tools exist. |

Both Invoke and Stream restore the saved assistant message and the ordinary
and enhanced result maps first. The resolver receives only pending call IDs
along with the saved message that carries the MCP source pins. Dispatch uses
the resulting context, standard Eino tool tuple, aliases, unknown-tool path
and permission middleware. Completed results keep their original positions.

[Upstream #1232](https://github.com/cloudwego/eino/pull/1232) supplies checkpoint
deduplication and reference validation in the pinned source. Keep
`adk/interrupt.go` identical to upstream. The application test exercises
three nested Runner boundaries with a 1 MiB payload and requires growth below
64 KiB. Tests use fresh data and validate restart with the same revision.
Cross-version checkpoint and database migration are outside this upgrade.

## Verification

Run the following from this directory. The nested module is separate from
the application's `go test ./...` inventory.

```sh
go test -mod=readonly -count=1 -run '^(TestRunnerCheckpointDoesNotDuplicateChatModelState|TestAttack_RunnerCheckpointCompactionKeepsNonCanonicalData|TestAttack_RunnerCheckpointRejectsBrokenCompactedReference|TestBatchToolsResumePendingOnly)$' ./adk ./compose
```

Run these application checks from `go-harness/`.

```sh
go test -mod=readonly -count=1 -run '^(TestEinoNestedCheckpointSizeDoesNotMultiply|TestBatchOnlyAgentDispatchesAndMatchesStreamEvents|TestMCPModelDefinitionsAndOriginalNameDispatch|TestMCPParallelBatchReopen|TestNativeResumeRejectsReplacedHistoryBeforeToolDispatch|TestResumeRunningWriteFailurePreservesPendingApprovals)$' ./internal/engine/eino
go test -mod=readonly -count=1 ./internal/storage/sqlite
```

### Windows test fixtures

At this revision, the upstream `adk/middlewares/agentsmd` and
`adk/middlewares/automemory` tests use POSIX fixture paths. Windows path
cleaning and absolute paths differ from the strings used by their in-memory
backends and assertions. On Windows amd64 the unmodified source and this
replacement produced identical results for all 100 top-level tests in these
packages, with 46 and 25 failures respectively. All 100 passed on Linux.
Neither package is in the Harness dependency graph (`go list -deps ./...`
from `go-harness`). Recheck Windows path semantics before adopting either
middleware. No local runtime patch or test exclusion is applied to them.

For future updates compare every imported file to the pinned tree before
reapplying the two changes. Refresh the SQLite conformance tests from
`adk/session/conformance_test.go` and `adk/backgroundtask/store_conformance_test.go`.
Retire the replacement once upstream can bind pending calls to their pinned
tools on both execution paths, including agents with no static tools.
