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
# go test accepts a filter even when a whole family has disappeared.
run_families() {
    families=$1
    shift
    pattern="^Test($families)"
    inventory=$(go test -mod=readonly -list "$pattern" "$@")
    for prefix in $(printf '%s' "$families" | tr '|' ' '); do
        if ! printf '%s\n' "$inventory" | grep -q "^Test$prefix"; then
            echo "Missing ADK test family Test$prefix in $*" >&2
            exit 1
        fi
    done
    go test -mod=readonly -count=1 -timeout=15m -run "$pattern" "$@"
}

go test -mod=readonly -count=1 ./cmd/deerflow-engine-inspect ./cmd/deerflow-engine-migrate ./internal/toolargs
run_families 'EngineBindings|CheckADKUpgrade|ActivateADKOnly|ADKParent|ADKConversation|InspectEngineMigration|ConversationFork|RunFinishRefreshesInactiveRetentionClock' ./internal/runtime
go test -mod=readonly -count=1 ./internal/engine/googleadk/... ./tests/adkp0
run_families 'ADK|SkillBehavior|SkillTrigger' ./internal/background ./internal/engine/host
# The default SDK route now exercises the same engine as explicit ADK.
sdk='BuiltinEngine|SDKADK|SDKOpenADKUpgrade|SDKExecutionCheckpoint|BehaviorEval|SkillBehaviorSDK'
sdk="$sdk|SDKBackground|SDKNestedBackground|SDKNativeBackground|SDKForegroundAndBackground|SDKRoleCannotUseRoot|SDKTaskSend|SDKGoal"
sdk="$sdk|SDKMCP|MCPFreeCheckpoint|MCPBoundCheckpoint|PersonalHomeChildReuse|ACPRealBackground|ACPForegroundSteering"
sdk="$sdk|BotChannelDurableApproval|ChannelModesNativeTools|ScheduleAutoHighRisk|MemoryExtractionWithoutProvider"
run_families "$sdk" .
