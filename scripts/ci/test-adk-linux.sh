#!/usr/bin/env sh
# Run from any directory on Linux. All storage fixtures use temporary databases.
set -eu
cd "$(dirname "$0")/../../go-harness"
export CGO_ENABLED=0 GOWORK=off
if [ "$(go env GOOS)" != linux ] || [ "$(go env GOHOSTOS)" != linux ]; then
    echo 'Run the ADK Linux tests on a Linux host.' >&2
    exit 1
fi
unset ADK_P0_NATIVE_ONLY
go test -mod=readonly -count=1 ./cmd/deerflow-engine-inspect ./cmd/deerflow-engine-migrate ./internal/toolargs
go test -mod=readonly -count=1 -run '^Test(EngineBindings|RollbackConversationImport|ADKParent|ADKConversation|MigrateConversationToADK|InspectEngineMigration|ConversationFork|RunFinishRefreshesInactiveRetentionClock)' ./internal/runtime
go test -mod=readonly -count=1 ./internal/engine/googleadk/... ./tests/adkp0
go test -mod=readonly -count=1 -timeout=15m -run '^Test(ADK|Goal|SkillBehavior|SkillTrigger)' ./internal/background ./internal/engine/host
go test -mod=readonly -count=1 -timeout=15m -run '^Test(BuiltinEngine|SDKADK|SDKExecutionCheckpoint|BehaviorEval|SkillBehaviorSDK)' .
