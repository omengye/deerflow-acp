import assert from 'node:assert/strict';
import test from 'node:test';
import { changedPaths, plan } from './plan.mjs';

const none = { go: 'none', portable: false, desktop: false, buzz: false, team: false };
const full = { go: 'full', portable: true, desktop: true, buzz: true, team: true };
const daily = { ...full, go: 'daily' };
const pr = (...paths) => plan('pull_request', paths);

test('docs only, desktop, Team and Buzz are independent', () => {
  assert.deepEqual(pr('README.md', 'docs/notes.md', 'go-harness/README.md'), none);
  assert.deepEqual(pr('desktop-app/src/app/schedules.rs'), { ...none, desktop: true });
  assert.deepEqual(pr('integrations/agent-team/go.mod'), { ...none, team: true });
  assert.deepEqual(pr('integrations/buzz/internal/adapter/integration_test.go'), { ...none, buzz: true });
});

test('packaged documentation keeps its build checks, including a rename into ordinary docs', () => {
  assert.deepEqual(pr('docs/go-native-tools.md'), { ...none, desktop: true });
  assert.deepEqual(pr('docs/external-acp.md'), { ...none, desktop: true });
  assert.deepEqual(pr('docs/channel-plugins.md', 'docs/renamed.md'), { ...none, portable: true, desktop: true });
});

test('#10 selects the learning packages and their consumers on a PR', () => {
  const changes = [
    'go-harness/internal/learning/consolidation.go',
    'go-harness/internal/learning/extraction.go',
    'go-harness/internal/learning/matching.go',
    'go-harness/internal/runtime/skill_matching_reassessment_test.go',
    'go-harness/internal/skillmaintenance/complete_tx_test.go',
    'go-harness/internal/skillmaintenance/store.go',
  ];
  assert.deepEqual(pr(...changes), { ...none, go: 'skills' });
  assert.deepEqual(plan('push', changes), { ...none, go: 'skills', portable: true });
});

test('channel or scheduler changes cover Buzz and desktop, shared dispatch expands #8 and #9', () => {
  const paths = ['go-harness/automation.go', 'go-harness/internal/automation/scheduler.go',
    'go-harness/schedule_tools_test.go', 'go-harness/internal/channels/outbox.go'];
  assert.deepEqual(pr(...paths), { ...none, go: 'schedules', buzz: true, desktop: true });
  const pr8 = [...paths, 'go-harness/management.go', 'integrations/buzz/internal/adapter/integration_test.go'];
  assert.deepEqual(pr(...pr8), daily);
  assert.deepEqual(pr(...pr8, 'desktop-app/src/app/schedules.rs', 'go-harness/skill_learning_test.go'), daily);
  const pr9 = [...paths, 'go-harness/internal/runtime/session_delete_channel.go', 'desktop-app/src/app/schedules.rs'];
  assert.deepEqual(pr(...pr9), daily);
  assert.deepEqual(plan('push', pr9), daily);
});

test('mixing areas expands coverage and OS-specific files are included', () => {
  const memory = 'go-harness/internal/memory/store_windows.go';
  assert.equal(pr(memory).go, 'memory');
  assert.deepEqual(pr(memory, 'go-harness/internal/learning/store.go'), daily);
  assert.deepEqual(pr('bridge/src/main.rs'), { ...full, go: 'none' });
  assert.deepEqual(pr('scripts/build-go-acp-portable.sh'), { ...none, portable: true, desktop: true });
});

test('core, new packages and CI changes cannot be treated as narrow changes', () => {
  for (const path of ['go-harness/go.mod', 'go-harness/internal/runtime/config.go',
    'go-harness/internal/new/x.go', 'go-harness/internal/engine/googleadk/engine.go',
    'go-harness/internal/engine/host/admission.go', 'go-harness/tests/adkp0/verify.ps1',
    'go-harness/testdata/behavior-evals/direct-answer.json', 'scripts/ci/check-adk-cutover.ps1',
    'scripts/test-go-harness.ps1', 'scripts/ci/plan.mjs', '.github/actions/buzz/action.yml',
    '.github/workflows/checks.yml']) {
    assert.deepEqual(pr(path), daily, path);
    assert.deepEqual(plan('push', [path]), daily, path);
  }
  assert.deepEqual(plan('push', ['go-harness/go.sum']), daily);
});

test('manual, published release and incomplete comparisons always run full checks', () => {
  for (const event of ['workflow_dispatch', 'release']) {
    assert.deepEqual(plan(event, ['README.md']), full);
  }
  assert.deepEqual(pr(), full);
  for (const base of [undefined, '', '0'.repeat(40), '--help']) {
    assert.deepEqual(plan('push', changedPaths(base, 'a'.repeat(40))), full);
  }
});
